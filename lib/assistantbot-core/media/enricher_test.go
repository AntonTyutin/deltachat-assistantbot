package media

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/AntonTyutin/assistantbot-core/llm"
	"github.com/AntonTyutin/assistantbot-core/transport"
)

type recordingClient struct {
	response json.RawMessage
	parts    []llm.MediaPart
	task     string
}

func (c *recordingClient) CompleteJSONWithMedia(_ context.Context, task string, _ any, _ string, parts []llm.MediaPart) (json.RawMessage, error) {
	c.task = task
	c.parts = parts
	return c.response, nil
}

func tempFile(t *testing.T, name string, size int) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), name)
	if err := os.WriteFile(path, make([]byte, size), 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

func TestAnalyzeImageKeepsTextOnlyForTextClasses(t *testing.T) {
	client := &recordingClient{response: json.RawMessage(`{"class":"Meme","description":"a cat","text":"meme caption"}`)}
	e := NewEnricher(client, 0)
	attachment := transport.Attachment{Kind: transport.AttachmentImage, Path: tempFile(t, "a.webp", 3), MimeType: "image/webp"}

	info, err := e.Analyze(context.Background(), transport.Message{Text: " look "}, attachment)
	if err != nil {
		t.Fatal(err)
	}
	if client.task != llm.TaskClassifyImage || len(client.parts) != 1 || client.parts[0].MimeType != "image/webp" {
		t.Fatalf("unexpected request: task=%q parts=%+v", client.task, client.parts)
	}
	if info.Image == nil || info.Image.Class != transport.ImageClassMeme || info.Image.Text != "" {
		t.Fatalf("unexpected analysis: %+v", info.Image)
	}
	if info.Caption != "look" {
		t.Fatalf("unexpected caption %q", info.Caption)
	}
}

func TestAnalyzeAudioSendsFormat(t *testing.T) {
	client := &recordingClient{response: json.RawMessage(`{"transcript":" hello "}`)}
	e := NewEnricher(client, 0)
	attachment := transport.Attachment{Kind: transport.AttachmentAudio, Path: tempFile(t, "v.ogg", 3), MimeType: "audio/ogg"}

	info, err := e.Analyze(context.Background(), transport.Message{}, attachment)
	if err != nil {
		t.Fatal(err)
	}
	if info.Transcript != "hello" || client.parts[0].Format != "ogg" {
		t.Fatalf("unexpected result: info=%+v parts=%+v", info, client.parts)
	}
}

func TestAnalyzeRejectsLargeFiles(t *testing.T) {
	e := NewEnricher(&recordingClient{}, 2)
	attachment := transport.Attachment{Kind: transport.AttachmentAudio, Path: tempFile(t, "v.ogg", 3)}

	info, err := e.Analyze(context.Background(), transport.Message{}, attachment)
	if !errors.Is(err, ErrTooLarge) || !info.Failed {
		t.Fatalf("expected too large failure, got info=%+v err=%v", info, err)
	}
}

func TestAudioFormat(t *testing.T) {
	cases := map[string]transport.Attachment{
		"ogg": {MimeType: "audio/ogg; codecs=opus"},
		"mp3": {MimeType: "audio/mpeg"},
		"m4a": {MimeType: "audio/mp4"},
		"wav": {FileName: "x.wav"},
	}
	for want, attachment := range cases {
		if got := AudioFormat(attachment); got != want {
			t.Errorf("AudioFormat(%+v) = %q, want %q", attachment, got, want)
		}
	}
}

func TestComposeText(t *testing.T) {
	cases := []struct {
		info transport.MediaInfo
		want string
	}{
		{transport.MediaInfo{Kind: transport.AttachmentAudio, Transcript: "hello"}, "[voice] hello"},
		{transport.MediaInfo{Kind: transport.AttachmentAudio, Caption: "c", Failed: true}, "c\n[voice]"},
		{transport.MediaInfo{Kind: transport.AttachmentImage, Caption: "c", Skipped: true}, "c\n[image]"},
		{transport.MediaInfo{Kind: transport.AttachmentImage, Image: &transport.ImageAnalysis{Class: "announcement", Description: "a flyer", Text: "Garage for sale"}}, "[image: announcement] a flyer\nGarage for sale"},
	}
	for _, tc := range cases {
		if got := ComposeText(tc.info); got != tc.want {
			t.Errorf("ComposeText(%+v) = %q, want %q", tc.info, got, tc.want)
		}
	}
}
