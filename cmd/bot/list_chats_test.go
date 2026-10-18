package main

import (
	"bytes"
	"strings"
	"testing"

	"assistantbot/internal/deltachat"
)

func TestPrintChatsTable(t *testing.T) {
	var out bytes.Buffer
	err := printChats(&out, []deltachat.ChatInfo{
		{ID: 12, Type: "group", Name: "Home"},
		{ID: 7, Type: "direct", Name: "Anton", Archived: true},
	}, "table")
	if err != nil {
		t.Fatal(err)
	}
	want := "ID  TYPE    NAME\n12  group   Home\n7   direct  Anton (archived)\n"
	if out.String() != want {
		t.Fatalf("got:\n%s\nwant:\n%s", out.String(), want)
	}
}

func TestPrintChatsJSON(t *testing.T) {
	var out bytes.Buffer
	if err := printChats(&out, nil, "json"); err != nil {
		t.Fatal(err)
	}
	if strings.TrimSpace(out.String()) != "[]" {
		t.Fatalf("got %q", out.String())
	}
	out.Reset()
	if err := printChats(&out, []deltachat.ChatInfo{{ID: 12, Type: "group", Name: "Home"}}, "json"); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out.String(), `"id": 12`) || !strings.Contains(out.String(), `"type": "group"`) {
		t.Fatalf("got %s", out.String())
	}
}
