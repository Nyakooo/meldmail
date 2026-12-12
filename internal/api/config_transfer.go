package api

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"time"

	"github.com/nyakooo/meldmail/internal/mail"
)

// A transfer performs 600,000 PBKDF2 rounds under the container CPU quota.
const configTransferTimeout = 45 * time.Second

func configTransferError(w http.ResponseWriter, err error) {
	var input mail.ConfigInputError
	switch {
	case errors.Is(err, context.DeadlineExceeded):
		http.Error(w, "配置操作超时，请稍后重试", http.StatusServiceUnavailable)
	case errors.As(err, &input):
		http.Error(w, input.Error(), http.StatusBadRequest)
	default:
		http.Error(w, "配置操作失败，请稍后重试", http.StatusInternalServerError)
	}
}

func (s *Server) configTransferSlot(w http.ResponseWriter) bool {
	select {
	case s.configRequests <- struct{}{}:
		return true
	default:
		http.Error(w, "配置操作正在进行，请稍后重试", http.StatusTooManyRequests)
		return false
	}
}
func configRequest(w http.ResponseWriter, r *http.Request, target any) bool {
	decoder := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1024*1024))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(target); err != nil {
		http.Error(w, "配置文件或请求格式无效", 400)
		return false
	}
	if err := decoder.Decode(&struct{}{}); err != io.EOF {
		http.Error(w, "配置文件或请求格式无效", 400)
		return false
	}
	return true
}
func (s *Server) exportConfig(w http.ResponseWriter, r *http.Request) {
	if !s.configTransferSlot(w) {
		return
	}
	defer func() { <-s.configRequests }()
	var input struct {
		Password string `json:"password"`
	}
	if !configRequest(w, r, &input) {
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), configTransferTimeout)
	defer cancel()
	bundle, err := s.mail.ExportConfig(ctx, input.Password)
	if err != nil {
		configTransferError(w, err)
		return
	}
	w.Header().Set("Content-Disposition", `attachment; filename="meldmail-config.json"`)
	writeJSON(w, bundle)
}
func (s *Server) importConfig(w http.ResponseWriter, r *http.Request) {
	if !s.configTransferSlot(w) {
		return
	}
	defer func() { <-s.configRequests }()
	var input struct {
		Password string            `json:"password"`
		Bundle   mail.ConfigBundle `json:"bundle"`
	}
	if !configRequest(w, r, &input) {
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), configTransferTimeout)
	defer cancel()
	result, err := s.mail.ImportConfig(ctx, input.Password, input.Bundle)
	if err != nil {
		configTransferError(w, err)
		return
	}
	writeJSON(w, result)
}
