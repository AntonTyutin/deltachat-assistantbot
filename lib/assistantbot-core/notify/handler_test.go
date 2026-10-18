package notify

import (
	"bytes"
	"context"
	"errors"
	"io"
	"log/slog"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"strings"
	"sync"
	"testing"

	"github.com/AntonTyutin/assistantbot-core/app"
	"github.com/AntonTyutin/assistantbot-core/transport"
)

const testToken = "secret-token"

var (
	pngHead  = []byte("\x89PNG\r\n\x1a\n\x00\x00\x00\rIHDR")
	opusHead = append([]byte("OggS\x00\x02"), append(make([]byte, 22), []byte("OpusHead\x01\x02")...)...)
)

// fakeSender records notifications and reads the attachment, then removes it as the real sender does.
type fakeSender struct {
	mu    sync.Mutex
	sent  []app.Notification
	files [][]byte
	err   error
}

func (s *fakeSender) SendNotification(_ context.Context, n app.Notification) (string, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.sent = append(s.sent, n)
	if n.Attachment != nil {
		data, _ := os.ReadFile(n.Attachment.Path)
		s.files = append(s.files, data)
		_ = os.Remove(n.Attachment.Path)
	}
	if s.err != nil {
		return "", s.err
	}
	return "42", nil
}

func newTestHandler(t *testing.T, sender Sender, mutate func(*Config)) (*Handler, string) {
	t.Helper()
	tmp := t.TempDir()
	cfg := Config{
		Token:   testToken,
		Targets: map[string]string{"home": "12", "anton": "7"},
		TmpDir:  tmp,
		Prefix:  "🏠",
	}
	if mutate != nil {
		mutate(&cfg)
	}
	return NewHandler(cfg, sender, slog.New(slog.NewTextHandler(io.Discard, nil))), tmp
}

func formRequest(values url.Values, token string) *http.Request {
	req := httptest.NewRequest(http.MethodPost, "/api/notify", strings.NewReader(values.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	return req
}

func multipartRequest(t *testing.T, fields map[string]string, fileName string, file []byte) *http.Request {
	t.Helper()
	var body bytes.Buffer
	w := multipart.NewWriter(&body)
	for k, v := range fields {
		if err := w.WriteField(k, v); err != nil {
			t.Fatal(err)
		}
	}
	if file != nil {
		part, err := w.CreateFormFile("file", fileName)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := part.Write(file); err != nil {
			t.Fatal(err)
		}
	}
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
	req := httptest.NewRequest(http.MethodPost, "/api/notify", &body)
	req.Header.Set("Content-Type", w.FormDataContentType())
	req.Header.Set("Authorization", "Bearer "+testToken)
	return req
}

func serve(h http.Handler, req *http.Request) *httptest.ResponseRecorder {
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	return rec
}

func requireEmptyDir(t *testing.T, dir string) {
	t.Helper()
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 0 {
		t.Fatalf("expected empty tmp dir, found %d entries", len(entries))
	}
}

func TestNotifyTextURLEncoded(t *testing.T) {
	sender := &fakeSender{}
	h, _ := newTestHandler(t, sender, nil)

	rec := serve(h, formRequest(url.Values{"target": {"home"}, "text": {"Door open"}}, testToken))

	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, body = %s", rec.Code, rec.Body)
	}
	if !strings.Contains(rec.Body.String(), `"message_id":"42"`) {
		t.Fatalf("body = %s", rec.Body)
	}
	if len(sender.sent) != 1 {
		t.Fatalf("sent = %d", len(sender.sent))
	}
	got := sender.sent[0]
	if got.ChatID != "12" || got.Text != "🏠 Door open" || got.Attachment != nil {
		t.Fatalf("unexpected notification: %+v", got)
	}
}

func TestNotifyAuth(t *testing.T) {
	for name, token := range map[string]string{"missing": "", "wrong": "other-token"} {
		t.Run(name, func(t *testing.T) {
			sender := &fakeSender{}
			h, _ := newTestHandler(t, sender, nil)
			rec := serve(h, formRequest(url.Values{"target": {"home"}, "text": {"x"}}, token))
			if rec.Code != http.StatusUnauthorized {
				t.Fatalf("status = %d", rec.Code)
			}
			if len(sender.sent) != 0 {
				t.Fatal("nothing must be sent")
			}
		})
	}
}

func TestNotifyRejectsBadRequests(t *testing.T) {
	long := strings.Repeat("я", DefaultMaxTextRunes+1)
	for _, tc := range []struct {
		name   string
		req    func() *http.Request
		status int
	}{
		{"unknown target", func() *http.Request {
			return formRequest(url.Values{"target": {"garage"}, "text": {"x"}}, testToken)
		}, http.StatusBadRequest},
		{"bad alias", func() *http.Request {
			return formRequest(url.Values{"target": {"Home!"}, "text": {"x"}}, testToken)
		}, http.StatusBadRequest},
		{"text too long", func() *http.Request {
			return formRequest(url.Values{"target": {"home"}, "text": {long}}, testToken)
		}, http.StatusBadRequest},
		{"empty", func() *http.Request {
			return formRequest(url.Values{"target": {"home"}, "text": {"  "}}, testToken)
		}, http.StatusBadRequest},
		{"json body", func() *http.Request {
			req := httptest.NewRequest(http.MethodPost, "/api/notify", strings.NewReader(`{"target":"home"}`))
			req.Header.Set("Content-Type", "application/json")
			req.Header.Set("Authorization", "Bearer "+testToken)
			return req
		}, http.StatusUnsupportedMediaType},
		{"get", func() *http.Request {
			req := httptest.NewRequest(http.MethodGet, "/api/notify", nil)
			req.Header.Set("Authorization", "Bearer "+testToken)
			return req
		}, http.StatusMethodNotAllowed},
	} {
		t.Run(tc.name, func(t *testing.T) {
			sender := &fakeSender{}
			h, _ := newTestHandler(t, sender, nil)
			rec := serve(h, tc.req())
			if rec.Code != tc.status {
				t.Fatalf("status = %d, want %d, body = %s", rec.Code, tc.status, rec.Body)
			}
			if len(sender.sent) != 0 {
				t.Fatal("nothing must be sent")
			}
		})
	}
}

func TestNotifyTextAtLimitAccepted(t *testing.T) {
	sender := &fakeSender{}
	h, _ := newTestHandler(t, sender, nil)
	text := strings.Repeat("я", DefaultMaxTextRunes)
	rec := serve(h, formRequest(url.Values{"target": {"home"}, "text": {text}}, testToken))
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d", rec.Code)
	}
}

func TestNotifyRateLimitPerTarget(t *testing.T) {
	sender := &fakeSender{}
	h, _ := newTestHandler(t, sender, func(c *Config) { c.RatePerMinute = 2 })
	for i := 0; i < 2; i++ {
		if rec := serve(h, formRequest(url.Values{"target": {"home"}, "text": {"x"}}, testToken)); rec.Code != http.StatusOK {
			t.Fatalf("request %d: status = %d", i, rec.Code)
		}
	}
	if rec := serve(h, formRequest(url.Values{"target": {"home"}, "text": {"x"}}, testToken)); rec.Code != http.StatusTooManyRequests {
		t.Fatalf("status = %d, want 429", rec.Code)
	}
	if rec := serve(h, formRequest(url.Values{"target": {"anton"}, "text": {"x"}}, testToken)); rec.Code != http.StatusOK {
		t.Fatalf("other target: status = %d", rec.Code)
	}
}

func TestNotifyImageUpload(t *testing.T) {
	sender := &fakeSender{}
	h, tmp := newTestHandler(t, sender, nil)
	file := append(append([]byte{}, pngHead...), bytes.Repeat([]byte{1}, 2000)...)

	rec := serve(h, multipartRequest(t, map[string]string{"target": "anton", "text": "Motion"}, "../../entrance.jpeg", file))

	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, body = %s", rec.Code, rec.Body)
	}
	got := sender.sent[0]
	if got.ChatID != "7" || got.Text != "🏠 Motion" || got.Attachment == nil {
		t.Fatalf("unexpected notification: %+v", got)
	}
	a := got.Attachment
	if a.Kind != transport.AttachmentImage || a.MimeType != "image/png" || a.FileName != "entrance.png" || a.Size != int64(len(file)) {
		t.Fatalf("unexpected attachment: %+v", a)
	}
	if !strings.HasPrefix(a.Path, tmp+string(os.PathSeparator)) {
		t.Fatalf("temp file %s is not in %s", a.Path, tmp)
	}
	if !bytes.Equal(sender.files[0], file) {
		t.Fatal("uploaded content changed")
	}
}

func TestNotifyTempFileMode(t *testing.T) {
	var mode os.FileMode
	sender := senderFunc(func(n app.Notification) {
		info, err := os.Stat(n.Attachment.Path)
		if err == nil {
			mode = info.Mode().Perm()
		}
		_ = os.Remove(n.Attachment.Path)
	})
	h, _ := newTestHandler(t, sender, nil)
	rec := serve(h, multipartRequest(t, map[string]string{"target": "home"}, "a.png", pngHead))
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d", rec.Code)
	}
	if mode != 0o600 {
		t.Fatalf("temp file mode = %v", mode)
	}
}

type senderFunc func(app.Notification)

func (f senderFunc) SendNotification(_ context.Context, n app.Notification) (string, error) {
	f(n)
	return "1", nil
}

func TestNotifyVoiceUploadWithoutText(t *testing.T) {
	sender := &fakeSender{}
	h, _ := newTestHandler(t, sender, nil)

	rec := serve(h, multipartRequest(t, map[string]string{"target": "home", "voice": "1"}, "doorbell", opusHead))

	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, body = %s", rec.Code, rec.Body)
	}
	got := sender.sent[0]
	if !got.Voice || got.Text != "🏠" {
		t.Fatalf("unexpected notification: %+v", got)
	}
	if got.Attachment.Kind != transport.AttachmentAudio || got.Attachment.MimeType != "audio/ogg" || got.Attachment.FileName != "doorbell.ogg" {
		t.Fatalf("unexpected attachment: %+v", got.Attachment)
	}
}

func TestNotifyUnsupportedFileType(t *testing.T) {
	sender := &fakeSender{}
	h, tmp := newTestHandler(t, sender, nil)
	rec := serve(h, multipartRequest(t, map[string]string{"target": "home", "text": "x"}, "doc.pdf", []byte("%PDF-1.7 ...")))
	if rec.Code != http.StatusUnsupportedMediaType {
		t.Fatalf("status = %d", rec.Code)
	}
	if len(sender.sent) != 0 {
		t.Fatal("nothing must be sent")
	}
	requireEmptyDir(t, tmp)
}

func TestNotifyFileTooLarge(t *testing.T) {
	sender := &fakeSender{}
	h, tmp := newTestHandler(t, sender, func(c *Config) { c.MaxBytes = 1024 })
	file := append(append([]byte{}, pngHead...), bytes.Repeat([]byte{1}, 2048)...)
	// Over MaxBytes but within the form overhead: rejected by the file size check.
	rec := serve(h, multipartRequest(t, map[string]string{"target": "home"}, "a.png", file))
	if rec.Code != http.StatusRequestEntityTooLarge {
		t.Fatalf("status = %d", rec.Code)
	}
	if len(sender.sent) != 0 {
		t.Fatal("nothing must be sent")
	}
	requireEmptyDir(t, tmp)
}

func TestNotifyBodyOverLimit(t *testing.T) {
	sender := &fakeSender{}
	h, tmp := newTestHandler(t, sender, func(c *Config) { c.MaxBytes = 1024 })
	file := append(append([]byte{}, pngHead...), bytes.Repeat([]byte{1}, int(formOverheadBytes)+2048)...)
	rec := serve(h, multipartRequest(t, map[string]string{"target": "home"}, "a.png", file))
	if rec.Code != http.StatusRequestEntityTooLarge {
		t.Fatalf("status = %d", rec.Code)
	}
	requireEmptyDir(t, tmp)
}

func TestNotifyTooManyFiles(t *testing.T) {
	var body bytes.Buffer
	w := multipart.NewWriter(&body)
	_ = w.WriteField("target", "home")
	for _, name := range []string{"a.png", "b.png"} {
		part, _ := w.CreateFormFile("file", name)
		_, _ = part.Write(pngHead)
	}
	_ = w.Close()
	req := httptest.NewRequest(http.MethodPost, "/api/notify", &body)
	req.Header.Set("Content-Type", w.FormDataContentType())
	req.Header.Set("Authorization", "Bearer "+testToken)

	sender := &fakeSender{}
	h, tmp := newTestHandler(t, sender, nil)
	if rec := serve(h, req); rec.Code != http.StatusBadRequest {
		t.Fatalf("status = %d", rec.Code)
	}
	requireEmptyDir(t, tmp)
}

func TestNotifyFileAtLimitAccepted(t *testing.T) {
	sender := &fakeSender{}
	h, _ := newTestHandler(t, sender, func(c *Config) { c.MaxBytes = 1024 })
	file := append(append([]byte{}, pngHead...), bytes.Repeat([]byte{1}, 1024-len(pngHead))...)
	rec := serve(h, multipartRequest(t, map[string]string{"target": "home", "text": "x"}, "a.png", file))
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, body = %s", rec.Code, rec.Body)
	}
}

func TestNotifyRejectedRequestsDoNotCountAgainstRateLimit(t *testing.T) {
	sender := &fakeSender{}
	h, tmp := newTestHandler(t, sender, func(c *Config) { c.RatePerMinute = 1 })
	rec := serve(h, multipartRequest(t, map[string]string{"target": "home"}, "doc.pdf", []byte("%PDF-1.7")))
	if rec.Code != http.StatusUnsupportedMediaType {
		t.Fatalf("status = %d", rec.Code)
	}
	if rec := serve(h, multipartRequest(t, map[string]string{"target": "home"}, "a.png", pngHead)); rec.Code != http.StatusOK {
		t.Fatalf("first valid request: status = %d", rec.Code)
	}
	if rec := serve(h, multipartRequest(t, map[string]string{"target": "home"}, "a.png", pngHead)); rec.Code != http.StatusTooManyRequests {
		t.Fatalf("over limit: status = %d", rec.Code)
	}
	requireEmptyDir(t, tmp)
}

func TestNotifySendFailure(t *testing.T) {
	sender := &fakeSender{err: errors.New("dc down")}
	h, _ := newTestHandler(t, sender, nil)
	rec := serve(h, formRequest(url.Values{"target": {"home"}, "text": {"x"}}, testToken))
	if rec.Code != http.StatusBadGateway {
		t.Fatalf("status = %d", rec.Code)
	}
}

func TestDetectMedia(t *testing.T) {
	m4a := []byte("\x00\x00\x00\x20ftypM4A \x00\x00\x00\x00M4A mp42isom\x00\x00\x00\x00")
	mp4Video := []byte("\x00\x00\x00\x18ftypmp42\x00\x00\x00\x00mp42isom")
	for _, tc := range []struct {
		name string
		head []byte
		ok   bool
		kind transport.AttachmentKind
		mime string
	}{
		{"jpeg", []byte("\xFF\xD8\xFF\xE0\x00\x10JFIF"), true, transport.AttachmentImage, "image/jpeg"},
		{"png", pngHead, true, transport.AttachmentImage, "image/png"},
		{"gif", []byte("GIF89a\x01\x00"), true, transport.AttachmentImage, "image/gif"},
		{"webp", []byte("RIFF\x00\x00\x00\x00WEBPVP8 "), true, transport.AttachmentImage, "image/webp"},
		{"mp3 id3", []byte("ID3\x04\x00\x00"), true, transport.AttachmentAudio, "audio/mpeg"},
		{"mp3 frame", []byte("\xFF\xFB\x90\x64"), true, transport.AttachmentAudio, "audio/mpeg"},
		{"aac adts", []byte("\xFF\xF1\x50\x80"), true, transport.AttachmentAudio, "audio/aac"},
		{"ogg opus", opusHead, true, transport.AttachmentAudio, "audio/ogg"},
		{"ogg vorbis", append([]byte("OggS\x00\x02"), append(make([]byte, 22), []byte("\x01vorbis")...)...), true, transport.AttachmentAudio, "audio/ogg"},
		{"ogg theora", append([]byte("OggS\x00\x02"), append(make([]byte, 22), []byte("\x80theora")...)...), false, "", ""},
		{"wav", []byte("RIFF\x00\x00\x00\x00WAVEfmt "), true, transport.AttachmentAudio, "audio/wav"},
		{"m4a", m4a, true, transport.AttachmentAudio, "audio/mp4"},
		{"mp4 video", mp4Video, false, "", ""},
		{"pdf", []byte("%PDF-1.7"), false, "", ""},
		{"text", []byte("hello"), false, "", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, ok := detectMedia(tc.head)
			if ok != tc.ok {
				t.Fatalf("ok = %v, want %v (%+v)", ok, tc.ok, got)
			}
			if ok && (got.Kind != tc.kind || got.MimeType != tc.mime) {
				t.Fatalf("got %+v, want %s %s", got, tc.kind, tc.mime)
			}
		})
	}
}

func TestUploadFileName(t *testing.T) {
	for name, want := range map[string]string{
		"snap.jpeg":          "snap.png",
		"../../etc/passwd":   "passwd.png",
		`C:\Users\a\pic.jpg`: "pic.png",
		"":                   "notification.png",
		"/":                  "notification.png",
	} {
		if got := uploadFileName(name, ".png"); got != want {
			t.Errorf("uploadFileName(%q) = %q, want %q", name, got, want)
		}
	}
}
