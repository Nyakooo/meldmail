package api

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"io"
	"mime"
	"net/http"
	"path"
	"strings"
	"time"

	"github.com/nyakooo/meldmail/internal/mail"
	"github.com/nyakooo/meldmail/internal/mail/imapclient"
	"github.com/nyakooo/meldmail/internal/storage"
)

func (s *Server) readEmail(w http.ResponseWriter, r *http.Request) {
	id, err := accountID(r)
	if err != nil || id < 1 {
		http.Error(w, "invalid email ID", 400)
		return
	}
	controller := http.NewResponseController(w)
	if err := controller.SetWriteDeadline(time.Now().Add(90 * time.Second)); err != nil && !errors.Is(err, http.ErrNotSupported) {
		http.Error(w, "response deadline unavailable", 500)
		return
	}
	canceled := make(chan struct{})
	stop := context.AfterFunc(r.Context(), func() {
		defer close(canceled)
		if err := controller.SetWriteDeadline(time.Now()); err != nil {
			return
		}
	})
	defer func() {
		if !stop() {
			<-canceled
		}
		if err := controller.SetWriteDeadline(time.Time{}); err != nil {
			return
		}
	}()
	started := false
	err = s.mail.ReadTo(r.Context(), id, func(content mail.EmailContent) error {
		started = true
		w.Header().Set("Content-Type", "application/json")
		encoder := json.NewEncoder(w)
		encoder.SetEscapeHTML(false)
		return encoder.Encode(content)
	})
	if err != nil {
		if started {
			panic(http.ErrAbortHandler)
		}
		messageError(w, err)
	}
}
func messageError(w http.ResponseWriter, err error) {
	switch {
	case errors.Is(err, imapclient.ErrBodyTooLarge):
		http.Error(w, "message body exceeds 5MiB", 413)
	case errors.Is(err, imapclient.ErrMessageGone):
		http.Error(w, "message is no longer available; synchronize the mailbox", 404)
	case errors.Is(err, mail.ErrInvalidMessage):
		http.Error(w, "invalid outgoing message", 400)
	case errors.Is(err, sql.ErrNoRows):
		http.Error(w, "not found", 404)
	case errors.Is(err, context.DeadlineExceeded):
		http.Error(w, "message read timed out; check network or proxy", 504)
	case strings.Contains(err.Error(), "storage "), strings.Contains(err.Error(), "mail read local body"), strings.Contains(err.Error(), "mail load "), strings.Contains(err.Error(), "mail decode cached"):
		http.Error(w, "storage operation failed", 500)
	default:
		http.Error(w, "failed to read message; check network, proxy, or mailbox connection", 502)
	}
}
func (s *Server) downloadAttachment(w http.ResponseWriter, r *http.Request) {
	id, err := accountID(r)
	if err != nil || id < 1 {
		http.Error(w, "invalid email ID", 400)
		return
	}
	started := false
	err = s.mail.Download(r.Context(), id, r.PathValue("part_id"), func(part imapclient.Part, reader io.Reader) error {
		filename := path.Base(strings.ReplaceAll(part.Filename, "\\", "/"))
		if filename == "." || filename == "/" || filename == "" {
			filename = "attachment"
		}
		w.Header().Set("Content-Type", "application/octet-stream")
		w.Header().Set("Content-Disposition", mime.FormatMediaType("attachment", map[string]string{"filename": filename}))
		w.Header().Set("Content-Security-Policy", "default-src 'none'; sandbox")
		started = true
		_, err := io.Copy(w, reader)
		return err
	})
	if err != nil {
		if !started {
			messageError(w, err)
			return
		}
		panic(http.ErrAbortHandler)
	}
}
func (s *Server) sendEmail(w http.ResponseWriter, r *http.Request) {
	var input mail.SendInput
	decoder := json.NewDecoder(http.MaxBytesReader(w, r.Body, 8*1024*1024))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&input); err != nil {
		http.Error(w, "invalid outgoing message", 400)
		return
	}
	if err := s.mail.Send(r.Context(), input); err != nil {
		if errors.Is(err, imapclient.ErrBodyTooLarge) {
			http.Error(w, "转发正文超过 5 MiB，请缩短附言或另行发送", http.StatusRequestEntityTooLarge)
		} else if errors.Is(err, mail.ErrInvalidMessage) {
			messageError(w, err)
		} else {
			http.Error(w, "SMTP delivery failed; check connection and credentials", 502)
		}
		return
	}
	writeJSON(w, map[string]string{"status": "sent"})
}

func (s *Server) changeFlags(w http.ResponseWriter, r *http.Request) {
	id, err := accountID(r)
	if err != nil || id < 1 {
		http.Error(w, "invalid email ID", 400)
		return
	}
	var change storage.FlagChange
	if !decode(w, r, &change) {
		return
	}
	if !change.Valid() {
		http.Error(w, "invalid flag change", 400)
		return
	}
	email, err := s.mail.ChangeFlags(r.Context(), id, change)
	if err != nil {
		flagActionError(w, err)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(202)
	writeJSON(w, map[string]interface{}{"status": "pending", "email": email})
}

func (s *Server) changeFlagsBatch(w http.ResponseWriter, r *http.Request) {
	var body struct {
		IDs       []int64 `json:"ids"`
		IsRead    *bool   `json:"is_read,omitempty"`
		IsStarred *bool   `json:"is_starred,omitempty"`
		Archive   bool    `json:"archive,omitempty"`
		Delete    bool    `json:"delete,omitempty"`
		Restore   bool    `json:"restore,omitempty"`
	}
	if !decode(w, r, &body) {
		return
	}
	change := storage.FlagChange{
		IsRead:    body.IsRead,
		IsStarred: body.IsStarred,
		Archive:   body.Archive,
		Delete:    body.Delete,
		Restore:   body.Restore,
	}
	if !change.Valid() {
		http.Error(w, "invalid flag change", 400)
		return
	}
	unique, ok := storage.UniquePositiveIDs(body.IDs, 100)
	if !ok {
		http.Error(w, "invalid email IDs", 400)
		return
	}
	emails, err := s.mail.ChangeFlagsBatch(r.Context(), unique, change)
	if err != nil {
		flagActionError(w, err)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(202)
	writeJSON(w, map[string]interface{}{"status": "pending", "emails": emails, "count": len(emails), "skipped": len(unique) - len(emails)})
}

func flagActionError(w http.ResponseWriter, err error) {
	switch {
	case errors.Is(err, storage.ErrActionPending):
		http.Error(w, "a change is still pending for this email", 409)
	case errors.Is(err, storage.ErrInvalidQuery):
		http.Error(w, "invalid action for this folder", 400)
	default:
		storageError(w, err)
	}
}
