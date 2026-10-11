package app

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/AntonTyutin/assistantbot-core/llm"
	"github.com/AntonTyutin/assistantbot-core/llm/prompts"
	"github.com/AntonTyutin/assistantbot-core/media"
	"github.com/AntonTyutin/assistantbot-core/memory"
	"github.com/AntonTyutin/assistantbot-core/reply"
	"github.com/AntonTyutin/assistantbot-core/storage"
	"github.com/AntonTyutin/assistantbot-core/transport"
)

// countingMediaClient returns static responses and counts media calls per task.
type countingMediaClient struct {
	llm.StaticClient
	failTask string

	mu    sync.Mutex
	calls map[string]int
}

func (c *countingMediaClient) CompleteJSONWithMedia(ctx context.Context, task string, input any, schema string, parts []llm.MediaPart) (json.RawMessage, error) {
	c.mu.Lock()
	if c.calls == nil {
		c.calls = map[string]int{}
	}
	c.calls[task]++
	c.mu.Unlock()
	if task == c.failTask {
		return nil, errors.New("media model failed")
	}
	return c.StaticClient.CompleteJSONWithMedia(ctx, task, input, schema, parts)
}

func (c *countingMediaClient) count(task string) int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.calls[task]
}

// seqMessenger gives every sent message its own id, so the transcript and the reply
// are stored as two messages.
type seqMessenger struct {
	someMessengerClient
	next int
}

func (c *seqMessenger) SendText(ctx context.Context, message transport.OutboundMessage) (string, error) {
	c.mu.Lock()
	c.next++
	id := strconv.Itoa(100 + c.next)
	c.mu.Unlock()
	if _, err := c.someMessengerClient.SendText(ctx, message); err != nil {
		return "", err
	}
	return id, nil
}

func buildMediaTestApp(t *testing.T, messenger transport.Messenger, store *storage.Store, client *countingMediaClient) *App {
	t.Helper()
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	embedder := llm.StaticEmbedder{Vector: []float32{0.1, 0.2, 0.3}}
	pipeline := memory.NewPipeline(store, client, embedder, nil, prompts.FixedTestRegistry(), memory.Config{})
	replyService := reply.NewService(pipeline, client, prompts.FixedTestRegistry(), []string{"bot"}, nil, logger, nil, 20)
	return New(messenger, pipeline, replyService, logger, nil, WithMedia(media.NewEnricher(client, 0), ""))
}

func mediaTestClient(failTask string) *countingMediaClient {
	return &countingMediaClient{
		StaticClient: llm.StaticClient{Responses: map[string]json.RawMessage{
			llm.TaskClassifyMessageTopic: json.RawMessage(`{"is_new_topic":true,"title":"topic","summary":"summary"}`),
			llm.TaskUpdateTopic:          json.RawMessage(`{"title":"topic","summary":"summary","active_participants":["user-1"]}`),
			llm.TaskUpdateProfile:        json.RawMessage(`{"names":{"chat":"Anton"}}`),
			llm.TaskGenerateChatReply:    json.RawMessage(`{"reply":"answer"}`),
			llm.TaskTranscribeAudio:      json.RawMessage(`{"transcript":"bot, buy some milk"}`),
			llm.TaskClassifyImage:        json.RawMessage(`{"class":"text_page","description":"a book page","text":"short summary"}`),
		}},
		failTask: failTask,
	}
}

func writeTestFile(t *testing.T, name string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), name)
	if err := os.WriteFile(path, []byte("data"), 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

func voiceMessage(t *testing.T, isGroup bool) transport.Message {
	return transport.Message{
		ID:          "24",
		ChatID:      "10",
		SenderID:    "user-1",
		Sender:      "Anton",
		IsGroup:     isGroup,
		SentAt:      time.Date(2026, 10, 11, 12, 0, 0, 0, time.UTC),
		Attachments: []transport.Attachment{{Kind: transport.AttachmentAudio, Path: writeTestFile(t, "voice.ogg"), MimeType: "audio/ogg", Size: 4}},
	}
}

func imageMessage(t *testing.T, isGroup bool, caption string) transport.Message {
	return transport.Message{
		ID:          "24",
		ChatID:      "10",
		SenderID:    "user-1",
		Sender:      "Anton",
		Text:        caption,
		IsGroup:     isGroup,
		SentAt:      time.Date(2026, 10, 11, 12, 0, 0, 0, time.UTC),
		Attachments: []transport.Attachment{{Kind: transport.AttachmentImage, Path: writeTestFile(t, "photo.jpg"), MimeType: "image/jpeg", Size: 4}},
	}
}

func TestVoiceMessageSendsTranscriptThenReply(t *testing.T) {
	ctx := context.Background()
	store := openTestStore(t)
	defer store.Close()
	client := mediaTestClient("")
	messenger := &seqMessenger{}
	app := buildMediaTestApp(t, messenger, store, client)

	if err := app.HandleMessage(ctx, voiceMessage(t, false)); err != nil {
		t.Fatal(err)
	}
	sent := messenger.messages()
	if len(sent) != 2 {
		t.Fatalf("expected transcript and reply, got %d: %+v", len(sent), sent)
	}
	if sent[0].Text != "Voice message transcript:\nbot, buy some milk" || sent[0].ReplyToID != "24" {
		t.Fatalf("unexpected transcript message: %+v", sent[0])
	}
	if sent[1].Text != "answer" {
		t.Fatalf("unexpected reply: %+v", sent[1])
	}

	stored, ok, err := store.GetMessage(ctx, "10", "24")
	if err != nil || !ok {
		t.Fatalf("voice message not stored: ok=%v err=%v", ok, err)
	}
	if stored.Text != "[voice] bot, buy some milk" {
		t.Fatalf("unexpected stored voice text: %q", stored.Text)
	}
	for _, id := range []string{"101", "102"} {
		out, ok, err := store.GetMessage(ctx, "10", id)
		if err != nil || !ok || !out.IsFromSelf {
			t.Fatalf("bot message %s not stored as self: ok=%v err=%v", id, ok, err)
		}
	}
	if n := client.count(llm.TaskTranscribeAudio); n != 1 {
		t.Fatalf("expected one transcription call, got %d", n)
	}
}

func TestGroupVoiceNotAddressedSendsOnlyTranscript(t *testing.T) {
	ctx := context.Background()
	store := openTestStore(t)
	defer store.Close()
	client := mediaTestClient("")
	client.Responses[llm.TaskTranscribeAudio] = json.RawMessage(`{"transcript":"hello everyone"}`)
	messenger := &seqMessenger{}
	app := buildMediaTestApp(t, messenger, store, client)

	if err := app.HandleMessage(ctx, voiceMessage(t, true)); err != nil {
		t.Fatal(err)
	}
	sent := messenger.messages()
	if len(sent) != 1 || !strings.HasPrefix(sent[0].Text, "Voice message transcript:") {
		t.Fatalf("expected only the transcript, got %+v", sent)
	}
}

func TestGroupVoiceAddressedBySpeechReplies(t *testing.T) {
	ctx := context.Background()
	store := openTestStore(t)
	defer store.Close()
	client := mediaTestClient("")
	messenger := &seqMessenger{}
	app := buildMediaTestApp(t, messenger, store, client)

	if err := app.HandleMessage(ctx, voiceMessage(t, true)); err != nil {
		t.Fatal(err)
	}
	sent := messenger.messages()
	if len(sent) != 2 || sent[1].Text != "answer" || sent[1].ReplyToID != "24" {
		t.Fatalf("expected transcript and reply, got %+v", sent)
	}
}

func TestVoiceTranscriptionFailureInPrivateSendsFailureReply(t *testing.T) {
	ctx := context.Background()
	store := openTestStore(t)
	defer store.Close()
	client := mediaTestClient(llm.TaskTranscribeAudio)
	messenger := &seqMessenger{}
	app := buildMediaTestApp(t, messenger, store, client)

	if err := app.HandleMessage(ctx, voiceMessage(t, false)); err != nil {
		t.Fatal(err)
	}
	sent := messenger.messages()
	if len(sent) != 1 || sent[0].Text != "😵" {
		t.Fatalf("expected failure reply only, got %+v", sent)
	}
}

func TestGroupImageNotAddressedSkipsVision(t *testing.T) {
	ctx := context.Background()
	store := openTestStore(t)
	defer store.Close()
	client := mediaTestClient("")
	messenger := &seqMessenger{}
	app := buildMediaTestApp(t, messenger, store, client)

	if err := app.HandleMessage(ctx, imageMessage(t, true, "look")); err != nil {
		t.Fatal(err)
	}
	if n := client.count(llm.TaskClassifyImage); n != 0 {
		t.Fatalf("expected no vision call, got %d", n)
	}
	if sent := messenger.messages(); len(sent) != 0 {
		t.Fatalf("expected no messages, got %+v", sent)
	}
	stored, ok, err := store.GetMessage(ctx, "10", "24")
	if err != nil || !ok {
		t.Fatalf("image message not stored: ok=%v err=%v", ok, err)
	}
	if stored.Text != "look\n[image]" {
		t.Fatalf("unexpected stored image text: %q", stored.Text)
	}
}

func TestPrivateImageIsClassifiedAndStoredWithText(t *testing.T) {
	ctx := context.Background()
	store := openTestStore(t)
	defer store.Close()
	client := mediaTestClient("")
	messenger := &seqMessenger{}
	app := buildMediaTestApp(t, messenger, store, client)

	if err := app.HandleMessage(ctx, imageMessage(t, false, "")); err != nil {
		t.Fatal(err)
	}
	if n := client.count(llm.TaskClassifyImage); n != 1 {
		t.Fatalf("expected one vision call, got %d", n)
	}
	sent := messenger.messages()
	if len(sent) != 1 || sent[0].Text != "answer" {
		t.Fatalf("expected one reply, got %+v", sent)
	}
	stored, ok, err := store.GetMessage(ctx, "10", "24")
	if err != nil || !ok {
		t.Fatalf("image message not stored: ok=%v err=%v", ok, err)
	}
	if stored.Text != "[image: text_page] a book page\nshort summary" {
		t.Fatalf("unexpected stored image text: %q", stored.Text)
	}
}

func TestCaptionEditAfterProcessingDoesNotResendTranscript(t *testing.T) {
	ctx := context.Background()
	store := openTestStore(t)
	defer store.Close()
	client := mediaTestClient("")
	messenger := &seqMessenger{}
	app := buildMediaTestApp(t, messenger, store, client)

	message := voiceMessage(t, true)
	if err := app.HandleMessage(ctx, message); err != nil {
		t.Fatal(err)
	}
	before := len(messenger.messages())

	edited := message
	edited.Text = "caption"
	if err := app.handleMessageUpdated(ctx, edited); err != nil {
		t.Fatal(err)
	}
	time.Sleep(100 * time.Millisecond)
	if after := len(messenger.messages()); after != before {
		t.Fatalf("expected no new messages after edit, got %d -> %d", before, after)
	}
	if n := client.count(llm.TaskTranscribeAudio); n != 1 {
		t.Fatalf("expected one transcription call, got %d", n)
	}
}

func TestLateDownloadStartsProcessing(t *testing.T) {
	ctx := context.Background()
	store := openTestStore(t)
	defer store.Close()
	client := mediaTestClient("")
	messenger := &seqMessenger{}
	app := buildMediaTestApp(t, messenger, store, client)

	downloaded := voiceMessage(t, true)
	pending := downloaded
	pending.Attachments = nil
	if err := app.HandleMessage(ctx, pending); err != nil {
		t.Fatal(err)
	}
	if sent := messenger.messages(); len(sent) != 0 {
		t.Fatalf("expected nothing before download, got %+v", sent)
	}

	if err := app.handleMessageUpdated(ctx, downloaded); err != nil {
		t.Fatal(err)
	}
	deadline := time.Now().Add(5 * time.Second)
	for len(messenger.messages()) < 2 && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	sent := messenger.messages()
	if len(sent) != 2 || !strings.HasPrefix(sent[0].Text, "Voice message transcript:") {
		t.Fatalf("expected transcript and reply after download, got %+v", sent)
	}

	// A second update for the same file does not start processing again.
	if err := app.handleMessageUpdated(ctx, downloaded); err != nil {
		t.Fatal(err)
	}
	time.Sleep(100 * time.Millisecond)
	if n := client.count(llm.TaskTranscribeAudio); n != 1 {
		t.Fatalf("expected one transcription call, got %d", n)
	}
}
