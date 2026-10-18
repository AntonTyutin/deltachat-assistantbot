package runner

import (
	"io"
	"log/slog"
	"net"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"assistantbot/internal/config"
)

func TestListenPortsBindsEnabledServers(t *testing.T) {
	ports, err := listenPorts(config.Config{NotifyAddr: "127.0.0.1:0", AdminAddr: "127.0.0.1:0"})
	if err != nil {
		t.Fatal(err)
	}
	defer ports.close()
	if ports.metrics != nil {
		t.Fatal("metrics must stay disabled")
	}
	if ports.notify == nil || ports.admin == nil {
		t.Fatalf("expected notify and admin listeners, got %+v", ports)
	}
}

func TestListenPortsBusyPortFails(t *testing.T) {
	busy, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer busy.Close()

	_, err = listenPorts(config.Config{NotifyAddr: "127.0.0.1:0", AdminAddr: busy.Addr().String()})
	if err == nil || !strings.Contains(err.Error(), "ASSISTANT_BOT_ADMIN_ADDR") {
		t.Fatalf("err = %v", err)
	}
}

func TestRemoveStaleUploads(t *testing.T) {
	dir := t.TempDir()
	for _, name := range []string{"notify-1.jpg", "notify-2.ogg", "keep.txt"} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte("x"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	removeStaleUploads(dir, slog.New(slog.NewTextHandler(io.Discard, nil)))
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 1 || entries[0].Name() != "keep.txt" {
		t.Fatalf("entries = %v", entries)
	}
}
