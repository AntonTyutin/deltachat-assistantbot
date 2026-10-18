// Package adminapi is the bot's internal HTTP API. It listens on loopback only and has no
// authentication: only processes inside the bot container can reach it, and they already run
// as the bot user with access to its data, so a token would not protect anything.
package adminapi

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"strconv"
	"strings"
	"time"

	"assistantbot/internal/deltachat"
)

const DefaultAddr = "127.0.0.1:8092"

type ChatLister interface {
	ListChats(ctx context.Context) ([]deltachat.ChatInfo, error)
}

// ValidateAddr accepts only a loopback host, so the API is never exposed by mistake.
func ValidateAddr(addr string) error {
	host, port, err := net.SplitHostPort(addr)
	if err != nil {
		return fmt.Errorf("admin API address %q: %w", addr, err)
	}
	if n, err := strconv.ParseUint(port, 10, 16); err != nil || n == 0 {
		return fmt.Errorf("admin API address %q: invalid port %q", addr, port)
	}
	if host == "localhost" {
		return nil
	}
	if ip := net.ParseIP(host); ip != nil && ip.IsLoopback() {
		return nil
	}
	return fmt.Errorf("admin API address %q: host must be loopback (127.0.0.1, ::1 or localhost)", addr)
}

func NewHandler(chats ChatLister, logger *slog.Logger) http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /api/chats", func(w http.ResponseWriter, r *http.Request) {
		list, err := chats.ListChats(r.Context())
		if err != nil {
			logger.ErrorContext(r.Context(), "admin list chats failed", "error", err)
			http.Error(w, err.Error(), http.StatusServiceUnavailable)
			return
		}
		if list == nil {
			list = []deltachat.ChatInfo{}
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(list)
	})
	return mux
}

// Client calls the admin API of a running bot.
type Client struct {
	Addr string
	HTTP *http.Client
}

func NewClient(addr string) *Client {
	return &Client{Addr: addr, HTTP: &http.Client{Timeout: 30 * time.Second}}
}

func (c *Client) ListChats(ctx context.Context) ([]deltachat.ChatInfo, error) {
	var chats []deltachat.ChatInfo
	if err := c.get(ctx, "/api/chats", &chats); err != nil {
		return nil, err
	}
	return chats, nil
}

func (c *Client) get(ctx context.Context, path string, out any) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, "http://"+c.Addr+path, nil)
	if err != nil {
		return err
	}
	resp, err := c.HTTP.Do(req)
	if err != nil {
		var opErr *net.OpError
		if errors.As(err, &opErr) && opErr.Op == "dial" {
			return fmt.Errorf("bot is not running or admin API is not reachable at %s: %w", c.Addr, err)
		}
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		body, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
		return fmt.Errorf("admin API %s: %s: %s", path, resp.Status, strings.TrimSpace(string(body)))
	}
	return json.NewDecoder(resp.Body).Decode(out)
}
