package mail

import (
	"context"
	"errors"
	"log/slog"
	"os"
	"runtime"
	"strconv"
	"strings"
	"time"

	"github.com/nyakooo/meldmail/internal/logging"
	"github.com/nyakooo/meldmail/internal/mail/imapclient"
	"github.com/nyakooo/meldmail/internal/mail/syncer"
	"github.com/nyakooo/meldmail/internal/storage"
)

const (
	prefetchBatchSize        = 16
	prefetchMaxBatches       = 128
	prefetchConnectTimeout   = 30 * time.Second
	prefetchItemTimeout      = 60 * time.Second
	prefetchBatchTimeout     = 5 * time.Minute
	prefetchIdleYield        = 250 * time.Millisecond
	prefetchRetryCooldown    = 5 * time.Minute
	prefetchAccountCooldown  = 2 * time.Minute
	prefetchSkipCooldown     = 6 * time.Hour
	prefetchCooldownCapacity = 2048
)

func (s *Service) wakePrefetch() {
	select {
	case s.prefetchWake <- struct{}{}:
	default:
	}
}

func (s *Service) pausePrefetch(ctx context.Context) (func(), error) {
	s.prefetchMu.Lock()
	s.activeReaders++
	if s.cancelPrefetch != nil {
		s.prefetchPreempted = true
		s.cancelPrefetch()
	}
	done := s.prefetchDone
	s.prefetchMu.Unlock()
	if done != nil {
		wait := time.NewTimer(2 * time.Second)
		defer wait.Stop()
		select {
		case <-done:
		case <-wait.C:
		case <-ctx.Done():
			s.prefetchMu.Lock()
			s.activeReaders--
			wake := s.activeReaders == 0 && s.prefetchPreempted
			if wake {
				s.prefetchPreempted = false
			}
			s.prefetchMu.Unlock()
			if wake {
				s.wakePrefetch()
			}
			return nil, ctx.Err()
		}
	}
	return func() {
		s.prefetchMu.Lock()
		s.activeReaders--
		wake := s.activeReaders == 0 && s.prefetchPreempted
		if wake {
			s.prefetchPreempted = false
		}
		s.prefetchMu.Unlock()
		if wake {
			s.wakePrefetch()
		}
	}, nil
}

func (s *Service) isIdleForPrefetch() bool {
	s.prefetchMu.Lock()
	idle := s.activeReaders == 0
	s.prefetchMu.Unlock()
	return idle
}

func (s *Service) runBodyPrefetch(ctx context.Context) {
	ticker := time.NewTicker(time.Minute)
	defer ticker.Stop()
	emailCooldown := make(map[int64]time.Time)
	accountCooldown := make(map[int64]time.Time)
	for ctx.Err() == nil {
		s.prefetchBodies(ctx, emailCooldown, accountCooldown)
		select {
		case <-ctx.Done():
			return
		case <-s.prefetchWake:
		case <-ticker.C:
		}
	}
}

func (s *Service) prefetchBodies(ctx context.Context, emailCooldown, accountCooldown map[int64]time.Time) {
	for batchNum := 0; batchNum < prefetchMaxBatches; batchNum++ {
		if ctx.Err() != nil || !s.isIdleForPrefetch() || !s.prefetchMemoryAvailable() {
			return
		}
		targets, err := s.Store.BodyPrefetchTargets(ctx)
		if err != nil {
			if ctx.Err() == nil {
				slog.Default().LogAttrs(ctx, slog.LevelWarn, "mail prefetch candidates failed", logging.Failure(err)...)
			}
			return
		}
		batch := selectPrefetchBatch(targets, time.Now(), emailCooldown, accountCooldown)
		if len(batch) == 0 {
			return
		}
		if !s.prefetchBatch(ctx, batch, emailCooldown, accountCooldown) {
			return
		}
		timer := time.NewTimer(prefetchIdleYield)
		select {
		case <-ctx.Done():
			timer.Stop()
			return
		case <-timer.C:
		}
	}
}

func selectPrefetchBatch(targets []storage.BodyPrefetchCandidate, now time.Time, emailCooldown, accountCooldown map[int64]time.Time) []storage.BodyPrefetchCandidate {
	pruneCooldowns(emailCooldown, now)
	pruneCooldowns(accountCooldown, now)
	var batch []storage.BodyPrefetchCandidate
	var accountID, folderID int64
	for _, target := range targets {
		if until, ok := accountCooldown[target.AccountID]; ok && now.Before(until) {
			continue
		}
		if until, ok := emailCooldown[target.EmailID]; ok && now.Before(until) {
			continue
		}
		if len(batch) == 0 {
			accountID = target.AccountID
			folderID = target.FolderID
		} else if target.AccountID != accountID || target.FolderID != folderID {
			continue
		}
		batch = append(batch, target)
		if len(batch) >= prefetchBatchSize {
			break
		}
	}
	return batch
}

func pruneCooldowns(entries map[int64]time.Time, now time.Time) {
	if entries == nil {
		return
	}
	for id, until := range entries {
		if !now.Before(until) {
			delete(entries, id)
		}
	}
	if len(entries) > prefetchCooldownCapacity {
		clear(entries)
	}
}

func recordCooldown(entries map[int64]time.Time, id int64, d time.Duration) {
	if entries == nil {
		return
	}
	entries[id] = time.Now().Add(d)
}

func (s *Service) prefetchBody(ctx context.Context, id int64) bool {
	e, account, folder, err := s.emailSource(ctx, id)
	if err != nil {
		return ctx.Err() == nil
	}
	if account.Status != "active" || folder.Role == "trash" {
		return true
	}
	return s.prefetchBatch(ctx, []storage.BodyPrefetchCandidate{{EmailID: e.ID, AccountID: account.ID, FolderID: folder.ID}}, nil, nil)
}

func (s *Service) prefetchBatch(ctx context.Context, batch []storage.BodyPrefetchCandidate, emailCooldown, accountCooldown map[int64]time.Time) bool {
	if len(batch) == 0 || !s.prefetchMemoryAvailable() {
		return false
	}
	accountID := batch[0].AccountID
	s.prefetchMu.Lock()
	if s.activeReaders > 0 {
		s.prefetchMu.Unlock()
		return false
	}
	batchCtx, cancel := context.WithTimeout(ctx, prefetchBatchTimeout)
	done := make(chan struct{})
	s.cancelPrefetch = cancel
	s.prefetchDone = done
	s.prefetchMu.Unlock()
	defer func() {
		cancel()
		s.prefetchMu.Lock()
		s.cancelPrefetch = nil
		s.prefetchDone = nil
		close(done)
		s.prefetchMu.Unlock()
	}()

	releaseLimiter, err := s.Limiter.Acquire(batchCtx, accountID)
	if err != nil {
		if errors.Is(err, syncer.ErrBusy) {
			return true
		}
		return false
	}
	defer releaseLimiter()

	releaseInteractive, err := s.acquireInteractive(batchCtx)
	if err != nil {
		return false
	}
	defer releaseInteractive()

	account, err := s.Store.Account(batchCtx, accountID)
	if err != nil {
		if ctx.Err() != nil || !s.isIdleForPrefetch() {
			return false
		}
		recordCooldown(accountCooldown, accountID, prefetchAccountCooldown)
		return true
	}
	if account.Status != "active" {
		return true
	}

	openTimer := time.AfterFunc(prefetchConnectTimeout, cancel)
	client, err := s.openAccountIMAP(batchCtx, account)
	openTimer.Stop()
	if err != nil {
		if ctx.Err() != nil || !s.isIdleForPrefetch() {
			return false
		}
		slog.Default().LogAttrs(ctx, slog.LevelWarn, "mail body prefetch connect failed", append([]slog.Attr{slog.Int64("account_id", accountID)}, logging.Failure(err)...)...)
		recordCooldown(accountCooldown, accountID, prefetchAccountCooldown)
		return true
	}
	defer func() {
		if closeErr := client.Close(); closeErr != nil {
			slog.Default().LogAttrs(ctx, slog.LevelDebug, "mail body prefetch close failed", append([]slog.Attr{slog.Int64("account_id", accountID)}, logging.Failure(closeErr)...)...)
		}
	}()

	selectedFolderID := int64(0)
	var selectedValidity uint32
	for _, target := range batch {
		if batchCtx.Err() != nil || !s.isIdleForPrefetch() || !s.prefetchMemoryAvailable() {
			return ctx.Err() == nil && s.isIdleForPrefetch() && s.prefetchMemoryAvailable()
		}
		continueBatch, continuePass := s.prefetchBatchItem(ctx, batchCtx, client, target.EmailID, &selectedFolderID, &selectedValidity, emailCooldown)
		if !continuePass {
			return false
		}
		if !continueBatch {
			return true
		}
	}
	return true
}

func (s *Service) prefetchBatchItem(ctx, batchCtx context.Context, client *imapclient.Client, id int64, selectedFolderID *int64, selectedValidity *uint32, emailCooldown map[int64]time.Time) (continueBatch, continuePass bool) {
	e, account, folder, err := s.emailSource(batchCtx, id)
	if err != nil {
		if ctx.Err() != nil || !s.isIdleForPrefetch() {
			return false, false
		}
		recordCooldown(emailCooldown, id, prefetchRetryCooldown)
		return true, true
	}
	if account.Status != "active" || folder.Role == "trash" {
		return true, true
	}
	// Earlier items in this batch may have consumed the remaining capacity.
	available, unreadOnly, err := s.Store.BodyPrefetchCapacity(batchCtx)
	if err != nil {
		if batchCtx.Err() == nil {
			slog.Default().LogAttrs(ctx, slog.LevelWarn, "mail prefetch capacity check failed", logging.Failure(err)...)
		}
		return false, false
	}
	if !available {
		return false, false
	}
	if unreadOnly && (folder.Role != "inbox" || e.IsRead) {
		return true, true
	}
	source, err := bodySource(e, account, folder)
	if err != nil {
		recordCooldown(emailCooldown, id, prefetchSkipCooldown)
		return true, true
	}
	if _, found, err := s.Store.Body(batchCtx, id, source); err == nil && found {
		return true, true
	}

	select {
	case s.bodyMemory <- struct{}{}:
	case <-batchCtx.Done():
		return false, ctx.Err() == nil && s.isIdleForPrefetch()
	}
	defer func() { <-s.bodyMemory }()

	if !s.isIdleForPrefetch() {
		return false, false
	}
	s.updateBackgroundActivity(func(activity *BackgroundActivity) {
		activity.Prefetch = &BodyPrefetch{AccountID: account.ID, Subject: e.Subject}
	})
	defer s.updateBackgroundActivity(func(activity *BackgroundActivity) { activity.Prefetch = nil })

	itemCtx, cancelItem := context.WithTimeout(batchCtx, prefetchItemTimeout)
	stopAbort := context.AfterFunc(itemCtx, client.Abort)
	alreadySelected := folder.ID > 0 && *selectedFolderID == folder.ID && *selectedValidity == folder.UIDValidity
	content, err := s.fetchSanitizeAndCache(itemCtx, client, e, account, folder, alreadySelected)
	aborted := !stopAbort()
	cancelItem()
	if err == nil && folder.ID > 0 {
		*selectedFolderID = folder.ID
		*selectedValidity = folder.UIDValidity
	}

	if ctx.Err() != nil || !s.isIdleForPrefetch() {
		return false, false
	}
	if err != nil || content.CacheWarning != "" {
		if err != nil && !errors.Is(err, imapclient.ErrBodyTooLarge) && !errors.Is(err, imapclient.ErrMessageGone) {
			slog.Default().LogAttrs(ctx, slog.LevelWarn, "mail body prefetch failed", append([]slog.Attr{slog.Int64("account_id", account.ID)}, logging.Failure(err)...)...)
		} else {
			slog.Default().LogAttrs(ctx, slog.LevelDebug, "mail body prefetch skipped", append([]slog.Attr{slog.Int64("account_id", account.ID)}, logging.Failure(err)...)...)
		}
		cooldown := prefetchRetryCooldown
		if errors.Is(err, imapclient.ErrBodyTooLarge) || errors.Is(err, imapclient.ErrMessageGone) {
			cooldown = prefetchSkipCooldown
		}
		recordCooldown(emailCooldown, id, cooldown)
		// Do not reuse a connection that experienced a fetch error or abort.
		return !aborted && err == nil, true
	}
	if content.Cached && !content.Local {
		slog.DebugContext(ctx, "mail body prefetched")
	}
	return true, true
}

func (s *Service) prefetchMemoryAvailable() bool {
	if s.memoryAvailable != nil {
		return s.memoryAvailable()
	}
	if bodyPrefetchMemoryAvailable() {
		return true
	}
	s.gcMu.Lock()
	defer s.gcMu.Unlock()
	if time.Since(s.lastPrefetchGC) >= 10*time.Second {
		runtime.GC()
		s.lastPrefetchGC = time.Now()
		return bodyPrefetchMemoryAvailable()
	}
	return false
}

func bodyPrefetchMemoryAvailable() bool {
	const budget = 256 << 20
	for _, files := range [][3]string{
		{"/sys/fs/cgroup/memory.max", "/sys/fs/cgroup/memory.current", "/sys/fs/cgroup/memory.stat"},
		{"/sys/fs/cgroup/memory/memory.limit_in_bytes", "/sys/fs/cgroup/memory/memory.usage_in_bytes", "/sys/fs/cgroup/memory/memory.stat"},
	} {
		limit, ok := readMemoryBytes(files[0])
		if ok && limit > 0 && limit < 1<<60 {
			used, ok := cgroupWorkingSet(files[1], files[2])
			return ok && used < min(limit, budget)/2
		}
	}
	// Standalone installs may have no finite cgroup limit. Use process RSS on Linux.
	if stat, err := os.ReadFile("/proc/self/statm"); err == nil {
		fields := strings.Fields(string(stat))
		if len(fields) >= 2 {
			if pages, err := strconv.ParseUint(fields[1], 10, 64); err == nil {
				return pages < budget/2/uint64(os.Getpagesize())
			}
		}
	}
	var stats runtime.MemStats
	runtime.ReadMemStats(&stats)
	return stats.Sys-stats.HeapReleased < budget/2
}

func cgroupWorkingSet(usedPath, statPath string) (uint64, bool) {
	used, ok := readMemoryBytes(usedPath)
	if !ok {
		return 0, false
	}
	raw, err := os.ReadFile(statPath)
	if err != nil {
		return used, true
	}
	var inactiveFile uint64
	for _, line := range strings.Split(string(raw), "\n") {
		fields := strings.Fields(line)
		if len(fields) != 2 {
			continue
		}
		if fields[0] == "inactive_file" || fields[0] == "total_inactive_file" {
			value, err := strconv.ParseUint(fields[1], 10, 64)
			if err == nil && value > inactiveFile {
				inactiveFile = value
			}
		}
	}
	if inactiveFile >= used {
		return 0, true
	}
	return used - inactiveFile, true
}

func readMemoryBytes(path string) (uint64, bool) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return 0, false
	}
	value, err := strconv.ParseUint(strings.TrimSpace(string(raw)), 10, 64)
	return value, err == nil
}
