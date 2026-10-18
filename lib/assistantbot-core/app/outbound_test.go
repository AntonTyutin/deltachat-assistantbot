package app

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"os"
	"sync"
	"testing"
	"time"

	"github.com/AntonTyutin/assistantbot-core/llm"
	"github.com/AntonTyutin/assistantbot-core/llm/prompts"
	"github.com/AntonTyutin/assistantbot-core/memory"
	"github.com/AntonTyutin/assistantbot-core/reply"
	"github.com/AntonTyutin/assistantbot-core/storage"
	"github.com/AntonTyutin/assistantbot-core/transport"
)

// mediaMessenger records sent media and checks the file exists at send time.
type mediaMessenger struct {
	seqMessenger
	mediaErr error

	mediaMu   sync.Mutex
	media     []transport.MediaMessage
	fileFound bool
}

func (c *mediaMessenger) SendMedia(_ context.Context, message transport.MediaMessage) (string, error) {
	c.mediaMu.Lock()
	defer c.mediaMu.Unlock()
	c.media = append(c.media, message)
	_, err := os.Stat(message.MediaPath)
	c.fileFound = err == nil
	if c.mediaErr != nil {
		return "", c.mediaErr
	}
	return "300", nil
}

func (c *mediaMessenger) sentMedia() []transport.MediaMessage {
	c.mediaMu.Lock()
	defer c.mediaMu.Unlock()
	return append([]transport.MediaMessage(nil), c.media...)
}

func buildNoMediaTestApp(messenger transport.Messenger, store *storage.Store, client llm.Client) *App {
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	embedder := llm.StaticEmbedder{Vector: []float32{0.1, 0.2, 0.3}}
	pipeline := memory.NewPipeline(store, client, embedder, nil, prompts.FixedTestRegistry(), memory.Config{})
	replyService := reply.NewService(pipeline, client, prompts.FixedTestRegistry(), []string{"bot"}, nil, logger, nil, 20)
	return New(messenger, pipeline, replyService, logger, nil)
}

func requireStoredSelf(t *testing.T, store *storage.Store, chatID, messageID, text string) storage.Message {
	t.Helper()
	stored, ok, err := store.GetMessage(context.Background(), chatID, messageID)
	if err != nil {
		t.Fatal(err)
	}
	if !ok {
		t.Fatalf("message %s/%s not stored", chatID, messageID)
	}
	if !stored.IsFromSelf || stored.SenderID != "self" {
		t.Fatalf("expected self message, got %+v", stored)
	}
	if stored.Text != text {
		t.Fatalf("stored text = %q, want %q", stored.Text, text)
	}
	return stored
}

func requireRemoved(t *testing.T, path string) {
	t.Helper()
	if _, err := os.Stat(path); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("expected %s to be removed, stat err = %v", path, err)
	}
}

func TestSendNotificationTextStoredInMemory(t *testing.T) {
	ctx := context.Background()
	store := openTestStore(t)
	if err := store.UpsertChat(ctx, storage.Chat{ID: "10", IsGroup: true, UpdatedAt: time.Now()}); err != nil {
		t.Fatal(err)
	}
	messenger := &mediaMessenger{}
	app := buildMediaTestApp(t, messenger, store, mediaTestClient(""))

	id, err := app.SendNotification(ctx, Notification{ChatID: "10", Text: "🏠 Door open"})
	if err != nil {
		t.Fatal(err)
	}
	app.pending.Wait()

	if id != "101" {
		t.Fatalf("id = %q", id)
	}
	sent := messenger.messages()
	if len(sent) != 1 || sent[0].ChatID != "10" || sent[0].Text != "🏠 Door open" {
		t.Fatalf("unexpected sent messages: %+v", sent)
	}
	stored := requireStoredSelf(t, store, "10", "101", "🏠 Door open")
	if !stored.IsGroup {
		t.Fatal("expected is_group from the stored chat")
	}
}

func TestSendNotificationImageStoredWithAnalysis(t *testing.T) {
	ctx := context.Background()
	store := openTestStore(t)
	messenger := &mediaMessenger{}
	client := mediaTestClient("")
	app := buildMediaTestApp(t, messenger, store, client)
	path := writeTestFile(t, "snap.jpg")

	_, err := app.SendNotification(ctx, Notification{
		ChatID:     "10",
		Text:       "🏠 Motion",
		Attachment: &transport.Attachment{Kind: transport.AttachmentImage, Path: path, MimeType: "image/jpeg", FileName: "snap.jpg", Size: 4},
	})
	if err != nil {
		t.Fatal(err)
	}
	app.pending.Wait()

	media := messenger.sentMedia()
	if len(media) != 1 {
		t.Fatalf("expected one media message, got %d", len(media))
	}
	if media[0].MediaType != transport.MediaTypeImage || media[0].Caption != "🏠 Motion" || media[0].FileName != "snap.jpg" {
		t.Fatalf("unexpected media message: %+v", media[0])
	}
	if !messenger.fileFound {
		t.Fatal("file must exist at send time")
	}
	requireStoredSelf(t, store, "10", "300", "🏠 Motion\n[image: text_page] a book page\nshort summary")
	requireRemoved(t, path)
	if client.count(llm.TaskClassifyImage) != 1 {
		t.Fatalf("classify_image calls = %d", client.count(llm.TaskClassifyImage))
	}
}

func TestSendNotificationVoiceStoredWithTranscriptNotPosted(t *testing.T) {
	ctx := context.Background()
	store := openTestStore(t)
	messenger := &mediaMessenger{}
	app := buildMediaTestApp(t, messenger, store, mediaTestClient(""))
	path := writeTestFile(t, "voice.ogg")

	_, err := app.SendNotification(ctx, Notification{
		ChatID:     "10",
		Text:       "🏠",
		Voice:      true,
		Attachment: &transport.Attachment{Kind: transport.AttachmentAudio, Path: path, MimeType: "audio/ogg", FileName: "voice.ogg", Size: 4},
	})
	if err != nil {
		t.Fatal(err)
	}
	app.pending.Wait()

	if got := messenger.sentMedia()[0].MediaType; got != transport.MediaTypeVoice {
		t.Fatalf("media type = %q", got)
	}
	if sent := messenger.messages(); len(sent) != 0 {
		t.Fatalf("transcript must not be posted, sent: %+v", sent)
	}
	requireStoredSelf(t, store, "10", "300", "🏠\n[voice] bot, buy some milk")
	requireRemoved(t, path)
}

func TestSendNotificationMediaTypes(t *testing.T) {
	for _, tc := range []struct {
		kind  transport.AttachmentKind
		mime  string
		voice bool
		want  string
	}{
		{transport.AttachmentImage, "image/png", false, transport.MediaTypeImage},
		{transport.AttachmentImage, "image/gif", false, transport.MediaTypeGif},
		{transport.AttachmentImage, "image/png", true, transport.MediaTypeImage},
		{transport.AttachmentAudio, "audio/mpeg", false, transport.MediaTypeAudio},
		{transport.AttachmentAudio, "audio/ogg", true, transport.MediaTypeVoice},
	} {
		got := notificationMediaType(transport.Attachment{Kind: tc.kind, MimeType: tc.mime}, tc.voice)
		if got != tc.want {
			t.Errorf("%s %s voice=%v: got %q, want %q", tc.kind, tc.mime, tc.voice, got, tc.want)
		}
	}
}

func TestSendNotificationAnalysisFailureStoresMarker(t *testing.T) {
	ctx := context.Background()
	store := openTestStore(t)
	messenger := &mediaMessenger{}
	app := buildMediaTestApp(t, messenger, store, mediaTestClient(llm.TaskClassifyImage))
	path := writeTestFile(t, "snap.jpg")

	_, err := app.SendNotification(ctx, Notification{
		ChatID:     "10",
		Text:       "🏠 Motion",
		Attachment: &transport.Attachment{Kind: transport.AttachmentImage, Path: path, MimeType: "image/jpeg", Size: 4},
	})
	if err != nil {
		t.Fatal(err)
	}
	app.pending.Wait()

	requireStoredSelf(t, store, "10", "300", "🏠 Motion\n[image]")
	requireRemoved(t, path)
}

func TestSendNotificationWithoutEnricherStoresMarker(t *testing.T) {
	ctx := context.Background()
	store := openTestStore(t)
	messenger := &mediaMessenger{}
	app := buildNoMediaTestApp(messenger, store, mediaTestClient(""))
	path := writeTestFile(t, "voice.mp3")

	_, err := app.SendNotification(ctx, Notification{
		ChatID:     "10",
		Attachment: &transport.Attachment{Kind: transport.AttachmentAudio, Path: path, MimeType: "audio/mpeg", Size: 4},
	})
	if err != nil {
		t.Fatal(err)
	}
	app.pending.Wait()

	requireStoredSelf(t, store, "10", "300", "[voice]")
	requireRemoved(t, path)
}

func TestSendNotificationSendFailureRemovesFile(t *testing.T) {
	ctx := context.Background()
	store := openTestStore(t)
	messenger := &mediaMessenger{mediaErr: errors.New("send failed")}
	app := buildMediaTestApp(t, messenger, store, mediaTestClient(""))
	path := writeTestFile(t, "snap.jpg")

	_, err := app.SendNotification(ctx, Notification{
		ChatID:     "10",
		Attachment: &transport.Attachment{Kind: transport.AttachmentImage, Path: path, MimeType: "image/jpeg", Size: 4},
	})
	if err == nil {
		t.Fatal("expected send error")
	}
	app.pending.Wait()
	requireRemoved(t, path)
}

func TestDeliverDueRemindersStoresReminderInMemory(t *testing.T) {
	ctx := context.Background()
	store := openTestStore(t)
	now := time.Date(2026, 10, 18, 9, 0, 0, 0, time.UTC)
	if err := store.UpsertReminder(ctx, storage.Reminder{
		ID:          "r-1",
		ChatID:      "10",
		RequesterID: "user-1",
		DueAt:       now.Add(-time.Minute),
		Text:        "take the pills",
		Status:      storage.ReminderPending,
		CreatedAt:   now.Add(-time.Hour),
	}); err != nil {
		t.Fatal(err)
	}
	messenger := &mediaMessenger{}
	app := buildMediaTestApp(t, messenger, store, mediaTestClient(""))

	if err := app.DeliverDueReminders(ctx, now); err != nil {
		t.Fatal(err)
	}
	app.pending.Wait()

	requireStoredSelf(t, store, "10", "101", "🔔 take the pills")
}

func TestWaitPendingRespectsContext(t *testing.T) {
	app := buildNoMediaTestApp(&mediaMessenger{}, openTestStore(t), mediaTestClient(""))
	if err := app.WaitPending(context.Background()); err != nil {
		t.Fatalf("no pending work: %v", err)
	}

	app.pending.Add(1)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Millisecond)
	defer cancel()
	if err := app.WaitPending(ctx); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("err = %v", err)
	}
	app.pending.Done()
	if err := app.WaitPending(context.Background()); err != nil {
		t.Fatalf("after done: %v", err)
	}
}

func TestSendNotificationAfterShutdownSkipsStorage(t *testing.T) {
	ctx := context.Background()
	store := openTestStore(t)
	messenger := &mediaMessenger{}
	app := buildMediaTestApp(t, messenger, store, mediaTestClient(""))
	if err := app.WaitPending(ctx); err != nil {
		t.Fatal(err)
	}
	path := writeTestFile(t, "snap.jpg")

	if _, err := app.SendNotification(ctx, Notification{
		ChatID:     "10",
		Attachment: &transport.Attachment{Kind: transport.AttachmentImage, Path: path, MimeType: "image/jpeg", Size: 4},
	}); err != nil {
		t.Fatal(err)
	}
	app.pending.Wait()

	requireRemoved(t, path)
	if _, ok, err := store.GetMessage(ctx, "10", "300"); err != nil || ok {
		t.Fatalf("message must not be stored after shutdown: ok=%v err=%v", ok, err)
	}
}
