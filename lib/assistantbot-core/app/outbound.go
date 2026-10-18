package app

import (
	"context"
	"errors"
	"os"
	"strings"
	"time"

	"github.com/AntonTyutin/assistantbot-core/media"
	"github.com/AntonTyutin/assistantbot-core/tracing"
	"github.com/AntonTyutin/assistantbot-core/transport"
)

// Notification is a message the bot sends on behalf of an external system, without the LLM.
type Notification struct {
	ChatID string
	Text   string
	// Attachment is optional. Its file is owned by SendNotification and removed when done.
	Attachment *transport.Attachment
	// Voice sends an audio attachment as a voice message.
	Voice bool
}

// WaitPending stops new background storage of sent reminders and notifications and waits
// until the started work is done, or ctx ends. Call it on shutdown, before closing the store.
func (a *App) WaitPending(ctx context.Context) error {
	a.pendingMu.Lock()
	a.pendingClosed = true
	a.pendingMu.Unlock()
	done := make(chan struct{})
	go func() {
		a.pending.Wait()
		close(done)
	}()
	select {
	case <-done:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

// SendNotification sends the notification and returns the message id. Media analysis and
// memory storage run afterwards in the background; their failures are only logged.
func (a *App) SendNotification(ctx context.Context, n Notification) (string, error) {
	if n.Attachment == nil {
		id, err := a.messenger.SendText(ctx, transport.OutboundMessage{ChatID: n.ChatID, Text: n.Text})
		if err != nil {
			return "", err
		}
		a.storeOutbound(ctx, n.ChatID, id, n.Text)
		return id, nil
	}

	attachment := *n.Attachment
	id, err := a.messenger.SendMedia(ctx, transport.MediaMessage{
		ChatID:    n.ChatID,
		Caption:   n.Text,
		MediaPath: attachment.Path,
		MediaType: notificationMediaType(attachment, n.Voice),
		MimeType:  attachment.MimeType,
		FileName:  attachment.FileName,
	})
	if err != nil {
		a.removeFile(ctx, attachment.Path)
		return "", err
	}

	bgCtx := context.WithoutCancel(ctx)
	if !a.startPending(ctx, n.ChatID, id) {
		a.removeFile(ctx, attachment.Path)
		return id, nil
	}
	go func() {
		defer a.pending.Done()
		text := a.describeSentMedia(bgCtx, n.ChatID, id, n.Text, attachment)
		a.removeFile(bgCtx, attachment.Path)
		a.storeOutboundNow(bgCtx, n.ChatID, id, text)
	}()
	return id, nil
}

func notificationMediaType(attachment transport.Attachment, voice bool) string {
	switch attachment.Kind {
	case transport.AttachmentAudio:
		if voice {
			return transport.MediaTypeVoice
		}
		return transport.MediaTypeAudio
	default:
		if attachment.MimeType == "image/gif" {
			return transport.MediaTypeGif
		}
		return transport.MediaTypeImage
	}
}

// describeSentMedia builds the memory text of a sent attachment the same way as for
// incoming media. Unlike incoming media, it is always analyzed and no transcript is posted.
func (a *App) describeSentMedia(ctx context.Context, chatID, messageID, caption string, attachment transport.Attachment) string {
	info := transport.MediaInfo{Kind: attachment.Kind, Caption: strings.TrimSpace(caption)}
	if a.media == nil {
		return media.ComposeText(info)
	}
	start := time.Now()
	analyzed, err := a.media.Analyze(ctx, transport.Message{ChatID: chatID, ID: messageID, Text: caption}, attachment)
	if err != nil {
		a.logger.WarnContext(ctx, "media analysis failed",
			"chat_id", chatID,
			"message_id", messageID,
			"kind", attachment.Kind,
			"size", attachment.Size,
			"error", err,
		)
		return media.ComposeText(analyzed)
	}
	a.logger.InfoContext(ctx, "media analyzed", "chat_id", chatID, "message_id", messageID, "kind", attachment.Kind, "duration", time.Since(start))
	return media.ComposeText(analyzed)
}

func (a *App) removeFile(ctx context.Context, path string) {
	if err := os.Remove(path); err != nil && !errors.Is(err, os.ErrNotExist) {
		a.logger.WarnContext(ctx, "temp file remove failed", "path", path, "error", err)
	}
}

// storeOutbound stores a message the bot sent outside a reply (reminder, notification)
// in chat memory, in the background. The send is already done, so errors are only logged.
func (a *App) storeOutbound(ctx context.Context, chatID, messageID, text string) {
	if messageID == "" {
		return
	}
	bgCtx := context.WithoutCancel(ctx)
	if !a.startPending(ctx, chatID, messageID) {
		return
	}
	go func() {
		defer a.pending.Done()
		a.storeOutboundNow(bgCtx, chatID, messageID, text)
	}()
}

// startPending registers background work unless shutdown has begun. The mutex keeps
// pending.Add from running concurrently with pending.Wait in WaitPending.
func (a *App) startPending(ctx context.Context, chatID, messageID string) bool {
	a.pendingMu.Lock()
	defer a.pendingMu.Unlock()
	if a.pendingClosed {
		a.logger.WarnContext(ctx, "shutting down; sent message not stored in memory", "chat_id", chatID, "message_id", messageID)
		return false
	}
	a.pending.Add(1)
	return true
}

// storeOutboundNow waits for the chat background queue and stores the message.
func (a *App) storeOutboundNow(ctx context.Context, chatID, messageID, text string) {
	if messageID == "" {
		return
	}
	ctx = tracing.WithParentTraceID(tracing.WithTraceID(ctx, tracing.NewID()), tracing.TraceID(ctx))
	err := a.chatMemory.runBackground(ctx, chatID, func(ctx context.Context) error {
		isGroup, err := a.memory.ChatIsGroup(ctx, chatID)
		if err != nil {
			return err
		}
		_, err = a.memory.ProcessMessage(ctx, transport.Message{
			ID:         messageID,
			ChatID:     chatID,
			SenderID:   "self",
			Sender:     "Me",
			Text:       text,
			IsGroup:    isGroup,
			IsFromSelf: true,
			SentAt:     time.Now(),
		})
		return err
	})
	if err != nil {
		a.logger.ErrorContext(ctx, "background outbound message storage failed",
			"chat_id", chatID,
			"message_id", messageID,
			"error", err,
		)
	}
}
