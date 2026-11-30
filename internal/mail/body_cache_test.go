package mail

import (
	"bufio"
	"context"
	"crypto/tls"
	"encoding/json"
	"errors"
	"fmt"
	"github.com/emersion/go-imap/v2"
	"github.com/nyakooo/meldmail/internal/mail/imapclient"
	"github.com/nyakooo/meldmail/internal/storage"
	"github.com/nyakooo/meldmail/internal/testmail"
	"io"
	"net"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func TestBodySavedAndReadLocallyAfterReopen(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	fixture := testmail.IMAP(t, "cache@example.com", "fixture")
	raw := "From: sender@example.com\r\nSubject: cache fixture\r\nContent-Type: text/html; charset=utf-8\r\n\r\n<p>Local after first view</p><script>neverCacheThisScript()</script>"
	if _, err := fixture.User.Append("INBOX", strings.NewReader(raw), &imap.AppendOptions{}); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(t.TempDir(), "cache.db")
	store, err := storage.Open(ctx, path)
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		if err := store.DB.Close(); err != nil {
			t.Error(err)
		}
	}()
	service, err := New(store, make([]byte, 32))
	if err != nil {
		t.Fatal(err)
	}
	service.TLSConfig = fixture.ClientTLS
	a, err := service.Prepare(ctx, AccountInput{Account: storage.Account{Email: "cache@example.com", Provider: "custom", IMAPHost: "127.0.0.1", IMAPPort: fixture.Port, IMAPTLS: "implicit", SMTPHost: "127.0.0.1", SMTPPort: 465, SMTPTLS: "implicit", ProxyMode: "direct"}, Password: "fixture"}, nil)
	if err != nil {
		t.Fatal(err)
	}
	a, err = store.SaveAccount(ctx, a)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := service.Sync(ctx, a.ID); err != nil {
		t.Fatal(err)
	}
	page, err := store.ListEmails(ctx, storage.EmailQuery{})
	if err != nil || len(page.Emails) != 1 {
		t.Fatal("missing metadata", err)
	}
	id := page.Emails[0].ID
	var rows int
	if err := store.DB.QueryRowContext(ctx, "SELECT count(*) FROM email_bodies").Scan(&rows); err != nil || rows != 0 {
		t.Fatal("background sync cached complete bodies", err)
	}
	first, err := service.Read(ctx, id)
	if err != nil || !first.Cached || first.Local || first.CacheWarning != "" {
		t.Fatalf("first read did not save: %v %s", err, first.CacheWarning)
	}
	var persisted string
	if err := store.DB.QueryRowContext(ctx, "SELECT html FROM email_bodies WHERE email_id=?", id).Scan(&persisted); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(persisted, "Local after first view") || strings.Contains(persisted, "neverCacheThisScript") {
		t.Fatal("stored body was not sanitized")
	}
	prefetchRaw := strings.Replace(raw, "cache fixture", "prefetch fixture", 1)
	if _, err := fixture.User.Append("INBOX", strings.NewReader(prefetchRaw), &imap.AppendOptions{}); err != nil {
		t.Fatal(err)
	}
	if _, err := service.Sync(ctx, a.ID); err != nil {
		t.Fatal(err)
	}
	candidates, err := store.BodyPrefetchCandidates(ctx)
	if err != nil || len(candidates) != 1 || candidates[0] == id {
		t.Fatalf("expected one uncached prefetch candidate: %v %v", candidates, err)
	}
	events, unsubscribe, err := service.Events.Subscribe()
	if err != nil {
		t.Fatal(err)
	}
	defer unsubscribe()
	if !service.prefetchBody(ctx, candidates[0]) {
		t.Fatal("prefetch yielded without a foreground reader")
	}
	for _, active := range []bool{true, false} {
		select {
		case event := <-events:
			var activity BackgroundActivity
			if err := json.Unmarshal(event.Data, &activity); err != nil {
				t.Fatal(err)
			}
			if event.Type != "background_activity" || (activity.Prefetch != nil) != active {
				t.Fatal("unexpected prefetch activity state", event.Type)
			}
			if active && (activity.Prefetch.AccountID != a.ID || activity.Prefetch.Subject != "prefetch fixture") {
				t.Fatal("incorrect prefetch activity metadata")
			}
		default:
			t.Fatal("missing prefetch activity event")
		}
	}
	prefetchedID := candidates[0]
	candidates, err = store.BodyPrefetchCandidates(ctx)
	if err != nil || len(candidates) != 0 {
		t.Fatalf("prefetched message was not removed from candidates: %v %v", candidates, err)
	}

	if err := store.DB.Close(); err != nil {
		t.Fatal(err)
	}
	store, err = storage.Open(ctx, path)
	if err != nil {
		t.Fatal(err)
	}
	service, err = New(store, make([]byte, 32))
	if err != nil {
		t.Fatal(err)
	}
	var network atomic.Int64
	service.TLSConfig = fixture.ClientTLS.Clone()
	service.TLSConfig.VerifyConnection = func(tls.ConnectionState) error {
		network.Add(1)
		return errors.New("network unavailable for cache acceptance")
	}
	// Even occupied network slots cannot block a local cached read.
	for i := 0; i < 3; i++ {
		service.interactive <- struct{}{}
	}
	second, err := service.Read(ctx, id)
	for i := 0; i < 3; i++ {
		<-service.interactive
	}
	if err != nil || !second.Local || second.HTML != first.HTML || network.Load() != 0 {
		t.Fatalf("reopened service accessed network or lost body: %v", err)
	}
	prefetched, err := service.Read(ctx, prefetchedID)
	if err != nil || !prefetched.Local || prefetched.IsRead || prefetched.HTML != first.HTML || network.Load() != 0 {
		t.Fatalf("prefetched body was not available locally, sanitized and still unread: %v", err)
	}
	started, release, done := make(chan struct{}), make(chan struct{}), make(chan error, 1)
	go func() {
		done <- service.ReadTo(ctx, id, func(EmailContent) error { close(started); <-release; return nil })
	}()
	<-started
	short, stop := context.WithTimeout(ctx, 20*time.Millisecond)
	_, blocked := service.Read(short, id)
	stop()
	close(release)
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	if !errors.Is(blocked, context.DeadlineExceeded) {
		t.Fatal("body slot was released before response consumption")
	}
	if _, err := store.DB.ExecContext(ctx, `CREATE TRIGGER fail_touch BEFORE UPDATE OF last_access ON email_bodies BEGIN SELECT RAISE(FAIL,'fixture readonly cache'); END`); err != nil {
		t.Fatal(err)
	}
	maintenance, err := service.Read(ctx, id)
	if err != nil || !maintenance.Local || !maintenance.Cached || maintenance.CacheWarning == "" || network.Load() != 0 {
		t.Fatal("cache maintenance failure prevented local reading", err)
	}
	if _, err := store.DB.ExecContext(ctx, "DROP TRIGGER fail_touch"); err != nil {
		t.Fatal(err)
	}
	if _, err := store.DB.ExecContext(ctx, "DELETE FROM email_bodies WHERE email_id=?", id); err != nil {
		t.Fatal(err)
	}
	if _, err := store.DB.ExecContext(ctx, `CREATE TRIGGER fail_cache BEFORE INSERT ON email_bodies BEGIN SELECT RAISE(FAIL,'fixture cache unavailable'); END`); err != nil {
		t.Fatal(err)
	}
	service.TLSConfig = fixture.ClientTLS
	warning, err := service.Read(ctx, id)
	if err != nil || warning.Cached || warning.CacheWarning == "" || warning.HTML != first.HTML {
		t.Fatal("cache write failure prevented reading or was hidden", err)
	}
}

func TestIdleBackgroundPrefetchReusesConnectionAndCachesAll(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	fixture := testmail.IMAP(t, "batch@example.com", "fixture")
	const total = 18
	for i := 1; i <= total; i++ {
		flags := []imap.Flag(nil)
		if i%2 == 0 {
			flags = []imap.Flag{imap.FlagSeen}
		}
		raw := "From: sender@example.com\r\nSubject: batch item\r\nContent-Type: text/plain; charset=utf-8\r\n\r\nhello cached body"
		if _, err := fixture.User.Append("INBOX", strings.NewReader(raw), &imap.AppendOptions{Flags: flags}); err != nil {
			t.Fatal(err)
		}
	}
	// Include one oversized message that must cool down without blocking the rest.
	oversizedRaw := "From: sender@example.com\r\nSubject: too big\r\nContent-Type: text/plain\r\n\r\n" + strings.Repeat("x", int(imapclient.MaxBodyBytes)+1)
	if _, err := fixture.User.Append("INBOX", strings.NewReader(oversizedRaw), &imap.AppendOptions{}); err != nil {
		t.Fatal(err)
	}

	store, err := storage.Open(ctx, filepath.Join(t.TempDir(), "batch.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		if err := store.DB.Close(); err != nil {
			t.Error(err)
		}
	}()
	service, err := New(store, make([]byte, 32))
	if err != nil {
		t.Fatal(err)
	}
	service.memoryAvailable = func() bool { return true }
	var connections atomic.Int64
	tlsCfg := fixture.ClientTLS.Clone()
	tlsCfg.VerifyConnection = func(tls.ConnectionState) error {
		connections.Add(1)
		return nil
	}
	service.TLSConfig = tlsCfg
	a, err := service.Prepare(ctx, AccountInput{Account: storage.Account{Email: "batch@example.com", Provider: "custom", IMAPHost: "127.0.0.1", IMAPPort: fixture.Port, IMAPTLS: "implicit", SMTPHost: "127.0.0.1", SMTPPort: 465, SMTPTLS: "implicit", ProxyMode: "direct"}, Password: "fixture"}, nil)
	if err != nil {
		t.Fatal(err)
	}
	a, err = store.SaveAccount(ctx, a)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := service.Sync(ctx, a.ID); err != nil {
		t.Fatal(err)
	}
	connections.Store(0)

	emailCooldown := make(map[int64]time.Time)
	accountCooldown := make(map[int64]time.Time)
	service.prefetchBodies(ctx, emailCooldown, accountCooldown)

	var cached int
	if err := store.DB.QueryRowContext(ctx, "SELECT COUNT(*) FROM email_bodies").Scan(&cached); err != nil {
		t.Fatal(err)
	}
	if cached != total {
		t.Fatalf("expected %d cached bodies (read + unread > 16), got %d", total, cached)
	}
	if got := connections.Load(); got > 3 {
		t.Fatalf("expected connection reuse across batch, opened %d connections for %d emails", got, total)
	}
	if len(emailCooldown) != 1 {
		t.Fatalf("expected oversized email in cooldown, got %d", len(emailCooldown))
	}

	// All 18 cached emails must now be readable locally with zero network access.
	offlineTLS := fixture.ClientTLS.Clone()
	offlineTLS.VerifyConnection = func(tls.ConnectionState) error {
		return errors.New("network must not be accessed for prefetched emails")
	}
	service.TLSConfig = offlineTLS
	page, err := store.ListEmails(ctx, storage.EmailQuery{Limit: 50})
	if err != nil {
		t.Fatal(err)
	}
	readLocally := 0
	for _, item := range page.Emails {
		if item.Subject == "too big" {
			continue
		}
		content, err := service.Read(ctx, item.ID)
		if err != nil || !content.Local {
			t.Fatalf("email %d (%s) not served locally: %v", item.ID, item.Subject, err)
		}
		readLocally++
	}
	if readLocally != total {
		t.Fatalf("expected %d locally readable emails, got %d", total, readLocally)
	}
}

func TestCgroupWorkingSetExcludesInactiveFileCache(t *testing.T) {
	dir := t.TempDir()
	usedPath := filepath.Join(dir, "memory.current")
	statPath := filepath.Join(dir, "memory.stat")
	if err := os.WriteFile(usedPath, []byte("160000000\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(statPath, []byte("anon 50000000\ninactive_file 90000000\nactive_file 10000000\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	got, ok := cgroupWorkingSet(usedPath, statPath)
	if !ok || got != 70000000 {
		t.Fatalf("unexpected cgroup working set: ok=%v got=%d", ok, got)
	}
}

func TestPrefetchPreemptedPromptlyOnStalledIMAP(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	fixture := testmail.IMAP(t, "preempt@example.com", "fixture")
	if _, err := fixture.User.Append("INBOX", strings.NewReader("From: s@example.com\r\nSubject: stall\r\nContent-Type: text/plain\r\n\r\nhi"), &imap.AppendOptions{}); err != nil {
		t.Fatal(err)
	}
	// Proxy listener fronts fixture: first connection (prefetch) stalls mid-FETCH; subsequent ones forward cleanly.
	proxyListener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = proxyListener.Close() }()
	stalled := make(chan struct{})
	var connCount atomic.Int64
	go func() {
		for {
			c, err := proxyListener.Accept()
			if err != nil {
				return
			}
			n := connCount.Add(1)
			go func(client net.Conn, num int64) {
				defer func() { _ = client.Close() }()
				if num == 1 {
					// TLS server that answers LOGIN/SELECT and stalls on BODYSTRUCTURE.
					tlsConn := tls.Server(client, fixture.ServerTLS)
					if err := tlsConn.Handshake(); err != nil {
						return
					}
					defer func() { _ = tlsConn.Close() }()
					if _, err := fmt.Fprint(tlsConn, "* OK [CAPABILITY IMAP4rev1] fixture\r\n"); err != nil {
						return
					}
					reader := bufio.NewReader(tlsConn)
					for {
						line, err := reader.ReadString('\n')
						if err != nil {
							return
						}
						fields := strings.Fields(line)
						if len(fields) == 0 {
							continue
						}
						tag := fields[0]
						switch {
						case strings.Contains(line, " LOGIN "):
							_, _ = fmt.Fprint(tlsConn, tag+" OK [CAPABILITY IMAP4rev1] ok\r\n")
						case strings.Contains(line, " SELECT "):
							_, _ = fmt.Fprint(tlsConn, "* 1 EXISTS\r\n* OK [UIDVALIDITY 1] ok\r\n"+tag+" OK ok\r\n")
						case strings.Contains(line, "BODYSTRUCTURE"):
							close(stalled)
							// Hold connection open without replying until client closes.
							_, _ = io.Copy(io.Discard, tlsConn)
							return
						default:
							_, _ = fmt.Fprint(tlsConn, tag+" OK ok\r\n")
						}
					}
				}
				up, err := net.Dial("tcp", fmt.Sprintf("127.0.0.1:%d", fixture.Port))
				if err != nil {
					return
				}
				defer func() { _ = up.Close() }()
				go func() { _, _ = io.Copy(up, client); _ = up.Close() }()
				_, _ = io.Copy(client, up)
			}(c, n)
		}
	}()

	store, err := storage.Open(ctx, filepath.Join(t.TempDir(), "preempt.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		if err := store.DB.Close(); err != nil {
			t.Error(err)
		}
	}()
	service, err := New(store, make([]byte, 32))
	if err != nil {
		t.Fatal(err)
	}
	service.memoryAvailable = func() bool { return true }
	service.TLSConfig = fixture.ClientTLS
	port := proxyListener.Addr().(*net.TCPAddr).Port
	a, err := service.Prepare(ctx, AccountInput{Account: storage.Account{Email: "preempt@example.com", Provider: "custom", IMAPHost: "127.0.0.1", IMAPPort: port, IMAPTLS: "implicit", SMTPHost: "127.0.0.1", SMTPPort: 465, SMTPTLS: "implicit", ProxyMode: "direct"}, Password: "fixture"}, nil)
	if err != nil {
		t.Fatal(err)
	}
	a, err = store.SaveAccount(ctx, a)
	if err != nil {
		t.Fatal(err)
	}
	folder, err := store.PrepareFolder(ctx, a.ID, "INBOX", "inbox", 1)
	if err != nil {
		t.Fatal(err)
	}
	e, err := store.SaveMetadata(ctx, folder, storage.Email{UID: 1, Subject: "stall", ToAddrs: "[]", CCAddrs: "[]", Date: 1})
	if err != nil {
		t.Fatal(err)
	}
	bgCtx, stopBG := context.WithCancel(ctx)
	bgDone := make(chan struct{})
	go func() {
		defer close(bgDone)
		service.runBodyPrefetch(bgCtx)
	}()
	defer func() {
		stopBG()
		<-bgDone
	}()
	<-stalled
	started := time.Now()
	if _, err := service.Sync(ctx, a.ID); err != nil {
		t.Fatalf("sync failed after preemption: %v", err)
	}
	if _, err := service.Read(ctx, e.ID); err != nil {
		t.Fatalf("read failed after preemption: %v", err)
	}
	if time.Since(started) > 2*time.Second {
		t.Fatalf("preemption took too long: %v", time.Since(started))
	}
}
