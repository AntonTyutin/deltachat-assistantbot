package adminapi

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"assistantbot/internal/deltachat"
)

type fakeLister struct {
	chats []deltachat.ChatInfo
	err   error
}

func (f fakeLister) ListChats(context.Context) ([]deltachat.ChatInfo, error) {
	return f.chats, f.err
}

func TestValidateAddr(t *testing.T) {
	for addr, ok := range map[string]bool{
		"127.0.0.1:8092": true,
		"[::1]:8092":     true,
		"localhost:8092": true,
		":8092":          false,
		"0.0.0.0:8092":   false,
		"10.0.0.5:8092":  false,
		"example.com:80": false,
		"127.0.0.1":      false,
		"127.0.0.1:0":    false,
		"127.0.0.1:x":    false,
		"127.0.0.1:":     false,
	} {
		if err := ValidateAddr(addr); (err == nil) != ok {
			t.Errorf("ValidateAddr(%q) err = %v, want ok=%v", addr, err, ok)
		}
	}
}

func newTestServer(t *testing.T, lister ChatLister) *Client {
	t.Helper()
	srv := httptest.NewServer(NewHandler(lister, slog.New(slog.NewTextHandler(io.Discard, nil))))
	t.Cleanup(srv.Close)
	return NewClient(strings.TrimPrefix(srv.URL, "http://"))
}

func TestClientListChats(t *testing.T) {
	want := []deltachat.ChatInfo{{ID: 12, Type: "group", Name: "Home"}, {ID: 7, Type: "direct", Name: "Anton", Archived: true}}
	client := newTestServer(t, fakeLister{chats: want})

	got, err := client.ListChats(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 2 || got[0] != want[0] || got[1] != want[1] {
		t.Fatalf("got %+v", got)
	}
}

func TestClientListChatsServerError(t *testing.T) {
	client := newTestServer(t, fakeLister{err: errors.New("deltachat client is not running")})
	_, err := client.ListChats(context.Background())
	if err == nil || !strings.Contains(err.Error(), "503") || !strings.Contains(err.Error(), "not running") {
		t.Fatalf("err = %v", err)
	}
}

func TestClientBotNotRunning(t *testing.T) {
	srv := httptest.NewServer(http.NotFoundHandler())
	addr := strings.TrimPrefix(srv.URL, "http://")
	srv.Close()

	_, err := NewClient(addr).ListChats(context.Background())
	if err == nil || !strings.Contains(err.Error(), "bot is not running") {
		t.Fatalf("err = %v", err)
	}
}

func TestHandlerOnlyGet(t *testing.T) {
	h := NewHandler(fakeLister{}, slog.New(slog.NewTextHandler(io.Discard, nil)))
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/api/chats", nil))
	if rec.Code != http.StatusMethodNotAllowed {
		t.Fatalf("status = %d", rec.Code)
	}
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/chats", nil))
	if rec.Code != http.StatusOK || strings.TrimSpace(rec.Body.String()) != "[]" {
		t.Fatalf("status = %d body = %s", rec.Code, rec.Body)
	}
}
