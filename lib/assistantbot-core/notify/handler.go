// Package notify serves the HTTP API that external systems (e.g. Home Assistant) use to send
// notifications into preconfigured chats.
package notify

import (
	"bytes"
	"context"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"mime"
	"mime/multipart"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/AntonTyutin/assistantbot-core/app"
	"github.com/AntonTyutin/assistantbot-core/transport"
)

const (
	DefaultMaxTextRunes        = 2000
	DefaultMaxBytes      int64 = 20 << 20
	DefaultRatePerMinute       = 30
)

// TempFilePattern matches upload temp files in TmpDir, e.g. for a cleanup at startup.
const TempFilePattern = "notify-*"

// formOverheadBytes is the allowance for form fields and multipart framing on top of the file.
const formOverheadBytes int64 = 1 << 20

var aliasPattern = regexp.MustCompile(`^[a-z0-9_-]+$`)

// ValidAlias reports whether a target alias has the allowed format.
func ValidAlias(alias string) bool {
	return aliasPattern.MatchString(alias)
}

// Sender delivers a notification. It owns the attachment file once called.
type Sender interface {
	SendNotification(ctx context.Context, n app.Notification) (string, error)
}

type Config struct {
	Token string
	// Targets maps an alias to a chat id.
	Targets map[string]string
	// TmpDir holds uploads until they are sent. It must not be the messenger's blob dir.
	TmpDir        string
	Prefix        string
	MaxTextRunes  int
	MaxBytes      int64
	RatePerMinute int
}

type Handler struct {
	cfg     Config
	sender  Sender
	logger  *slog.Logger
	limiter *rateLimiter
}

func NewHandler(cfg Config, sender Sender, logger *slog.Logger) *Handler {
	if cfg.MaxTextRunes <= 0 {
		cfg.MaxTextRunes = DefaultMaxTextRunes
	}
	if cfg.MaxBytes <= 0 {
		cfg.MaxBytes = DefaultMaxBytes
	}
	if cfg.RatePerMinute <= 0 {
		cfg.RatePerMinute = DefaultRatePerMinute
	}
	return &Handler{
		cfg:     cfg,
		sender:  sender,
		logger:  logger,
		limiter: newRateLimiter(cfg.RatePerMinute, time.Minute),
	}
}

// requestError is a client-visible failure with its HTTP status.
type requestError struct {
	status  int
	outcome string
	msg     string
}

func (e *requestError) Error() string { return e.msg }

func fail(status int, outcome, format string, args ...any) *requestError {
	return &requestError{status: status, outcome: outcome, msg: fmt.Sprintf(format, args...)}
}

// requestLog collects the fields of the one log line written per request. It never holds message text.
type requestLog struct {
	target    string
	kind      transport.AttachmentKind
	mimeType  string
	size      int64
	messageID string
}

func (h *Handler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	start := time.Now()
	var entry requestLog
	id, err := h.serve(w, r, &entry)

	status, outcome := http.StatusOK, "sent"
	var reqErr *requestError
	switch {
	case errors.As(err, &reqErr):
		status, outcome = reqErr.status, reqErr.outcome
		if status == http.StatusUnauthorized {
			w.Header().Set("WWW-Authenticate", "Bearer")
		}
		http.Error(w, reqErr.msg, status)
	case err != nil:
		status, outcome = http.StatusBadGateway, "send_failed"
		http.Error(w, "send failed", status)
	default:
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]string{"status": "sent", "message_id": id})
	}

	attrs := []any{"target", entry.target, "outcome", outcome, "status", status, "duration", time.Since(start)}
	if entry.kind != "" {
		attrs = append(attrs, "attachment_kind", entry.kind, "attachment_mime", entry.mimeType, "attachment_size", entry.size)
	}
	if id != "" {
		attrs = append(attrs, "message_id", id)
	}
	if err != nil && reqErr == nil {
		attrs = append(attrs, "error", err)
		h.logger.ErrorContext(r.Context(), "notify request", attrs...)
		return
	}
	h.logger.InfoContext(r.Context(), "notify request", attrs...)
}

func (h *Handler) serve(w http.ResponseWriter, r *http.Request, entry *requestLog) (string, error) {
	if r.Method != http.MethodPost {
		w.Header().Set("Allow", http.MethodPost)
		return "", fail(http.StatusMethodNotAllowed, "bad_method", "method not allowed")
	}
	if !h.authorized(r) {
		return "", fail(http.StatusUnauthorized, "unauthorized", "unauthorized")
	}
	mediaType, _, err := mime.ParseMediaType(r.Header.Get("Content-Type"))
	if err != nil || (mediaType != "multipart/form-data" && mediaType != "application/x-www-form-urlencoded") {
		return "", fail(http.StatusUnsupportedMediaType, "bad_content_type", "use multipart/form-data or application/x-www-form-urlencoded")
	}

	// The body may exceed MaxBytes by the form fields and multipart framing; the file
	// itself is checked against MaxBytes below.
	bodyLimit := h.cfg.MaxBytes + formOverheadBytes
	r.Body = http.MaxBytesReader(w, r.Body, bodyLimit)
	// Parses the urlencoded body too and then reports ErrNotMultipart. The body is already
	// limited, so with maxMemory = bodyLimit uploads stay in memory.
	if err := r.ParseMultipartForm(bodyLimit); err != nil && !errors.Is(err, http.ErrNotMultipart) {
		var tooLarge *http.MaxBytesError
		if errors.As(err, &tooLarge) {
			return "", fail(http.StatusRequestEntityTooLarge, "too_large", "request body over %d bytes", bodyLimit)
		}
		return "", fail(http.StatusBadRequest, "bad_form", "invalid form body")
	}
	if r.MultipartForm != nil {
		defer r.MultipartForm.RemoveAll()
	}

	entry.target = r.FormValue("target")
	if !ValidAlias(entry.target) {
		entry.target = ""
		return "", fail(http.StatusBadRequest, "bad_target", "invalid target")
	}
	chatID, ok := h.cfg.Targets[entry.target]
	if !ok {
		return "", fail(http.StatusBadRequest, "unknown_target", "unknown target")
	}

	text := strings.TrimSpace(r.FormValue("text"))
	if utf8.RuneCountInString(text) > h.cfg.MaxTextRunes {
		return "", fail(http.StatusBadRequest, "text_too_long", "text over %d characters", h.cfg.MaxTextRunes)
	}
	var file *multipart.FileHeader
	if r.MultipartForm != nil {
		files := r.MultipartForm.File["file"]
		if len(files) > 1 {
			return "", fail(http.StatusBadRequest, "too_many_files", "only one file is allowed")
		}
		if len(files) == 1 {
			file = files[0]
		}
	}
	if text == "" && file == nil {
		return "", fail(http.StatusBadRequest, "empty", "text or file is required")
	}
	if file != nil && file.Size > h.cfg.MaxBytes {
		return "", fail(http.StatusRequestEntityTooLarge, "too_large", "file over %d bytes", h.cfg.MaxBytes)
	}

	n := app.Notification{ChatID: chatID, Text: h.withPrefix(text), Voice: isTrue(r.FormValue("voice"))}
	if file != nil {
		attachment, err := h.saveUpload(file)
		if err != nil {
			return "", err
		}
		entry.kind, entry.mimeType, entry.size = attachment.Kind, attachment.MimeType, attachment.Size
		n.Attachment = &attachment
	}
	// Only requests that passed every check count against the limit.
	if !h.limiter.allow(entry.target) {
		if n.Attachment != nil {
			_ = os.Remove(n.Attachment.Path)
		}
		return "", fail(http.StatusTooManyRequests, "rate_limited", "too many notifications for this target")
	}
	id, err := h.sender.SendNotification(r.Context(), n)
	return id, err
}

func (h *Handler) authorized(r *http.Request) bool {
	token, ok := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer ")
	if !ok || h.cfg.Token == "" {
		return false
	}
	return subtle.ConstantTimeCompare([]byte(strings.TrimSpace(token)), []byte(h.cfg.Token)) == 1
}

func (h *Handler) withPrefix(text string) string {
	prefix := strings.TrimSpace(h.cfg.Prefix)
	switch {
	case prefix == "":
		return text
	case text == "":
		return prefix
	default:
		return prefix + " " + text
	}
}

// saveUpload checks the file type and copies the upload to a temp file in TmpDir.
func (h *Handler) saveUpload(header *multipart.FileHeader) (transport.Attachment, error) {
	src, err := header.Open()
	if err != nil {
		return transport.Attachment{}, fmt.Errorf("open upload: %w", err)
	}
	defer src.Close()

	head := make([]byte, sniffLen)
	n, err := io.ReadFull(src, head)
	if err != nil && !errors.Is(err, io.ErrUnexpectedEOF) && !errors.Is(err, io.EOF) {
		return transport.Attachment{}, fmt.Errorf("read upload: %w", err)
	}
	head = head[:n]
	detected, ok := detectMedia(head)
	if !ok {
		return transport.Attachment{}, fail(http.StatusUnsupportedMediaType, "bad_file_type", "unsupported file type")
	}

	dst, err := os.CreateTemp(h.cfg.TmpDir, TempFilePattern+detected.Ext)
	if err != nil {
		return transport.Attachment{}, fmt.Errorf("create temp file: %w", err)
	}
	size, err := io.Copy(dst, io.MultiReader(bytes.NewReader(head), src))
	if closeErr := dst.Close(); err == nil {
		err = closeErr
	}
	if err != nil {
		_ = os.Remove(dst.Name())
		return transport.Attachment{}, fmt.Errorf("write temp file: %w", err)
	}
	return transport.Attachment{
		Kind:     detected.Kind,
		Path:     dst.Name(),
		MimeType: detected.MimeType,
		FileName: uploadFileName(header.Filename, detected.Ext),
		Size:     size,
	}, nil
}

// uploadFileName keeps the client's base name for display but uses the detected extension.
func uploadFileName(name, ext string) string {
	base := filepath.Base(strings.ReplaceAll(name, "\\", "/"))
	base = strings.TrimSuffix(base, filepath.Ext(base))
	if base == "" || base == "." || base == "/" {
		base = "notification"
	}
	return base + ext
}

func isTrue(value string) bool {
	switch strings.ToLower(strings.TrimSpace(value)) {
	case "1", "true", "yes", "on":
		return true
	default:
		return false
	}
}
