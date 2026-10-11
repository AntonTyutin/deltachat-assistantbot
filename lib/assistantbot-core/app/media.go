package app

import (
	"context"
	"strings"
	"sync"
	"time"

	"github.com/AntonTyutin/assistantbot-core/media"
	"github.com/AntonTyutin/assistantbot-core/transport"
)

// DefaultTranscriptLabel prefixes the transcript message of a voice message.
const DefaultTranscriptLabel = "Voice message transcript"

// Option configures [App].
type Option func(*App)

// WithMedia enables image and audio understanding. A nil enricher disables it.
func WithMedia(enricher *media.Enricher, transcriptLabel string) Option {
	return func(a *App) {
		a.media = enricher
		a.transcriptLabel = strings.TrimSpace(transcriptLabel)
		if a.transcriptLabel == "" {
			a.transcriptLabel = DefaultTranscriptLabel
		}
	}
}

// enrichMedia analyzes the message attachment once and stores the result in state.
// Images in groups are analyzed only when the message is addressed to the bot.
func (a *App) enrichMedia(ctx context.Context, state *messageState, message transport.Message) (transport.Message, error) {
	if a.media == nil || message.IsFromSelf {
		return message, nil
	}
	if message.Media != nil && !message.Media.Skipped {
		return message, nil
	}
	attachment, ok := media.Primary(message)
	if !ok {
		return message, nil
	}
	key := media.Key(message, attachment)
	a.seenMedia.add(key)
	caption := strings.TrimSpace(message.Text)
	if message.Media != nil {
		caption = message.Media.Caption
	}
	info := transport.MediaInfo{Kind: attachment.Kind, Caption: caption}

	if attachment.Kind == transport.AttachmentImage {
		probe := message
		probe.Media = &info
		addressed, err := a.replies.Addressed(ctx, probe)
		if err != nil {
			return message, err
		}
		if !addressed {
			info.Skipped = true
			a.processor.setMedia(state, key, info)
			return media.Apply(message, info), nil
		}
	}

	raw := message
	raw.Text = caption
	raw.Media = nil
	start := time.Now()
	analyzed, err := a.media.Analyze(ctx, raw, attachment)
	if err != nil {
		if isContextCancelled(ctx) {
			return message, context.Cause(ctx)
		}
		a.logger.WarnContext(ctx, "media analysis failed",
			"chat_id", message.ChatID,
			"message_id", message.ID,
			"kind", attachment.Kind,
			"size", attachment.Size,
			"error", err,
		)
	} else {
		attrs := []any{"chat_id", message.ChatID, "message_id", message.ID, "kind", attachment.Kind, "duration", time.Since(start)}
		if analyzed.Image != nil {
			attrs = append(attrs, "class", analyzed.Image.Class)
		}
		if analyzed.Transcript != "" {
			attrs = append(attrs, "transcript_len", len([]rune(analyzed.Transcript)))
		}
		a.logger.InfoContext(ctx, "media analyzed", attrs...)
	}
	a.processor.setMedia(state, key, analyzed)
	return media.Apply(message, analyzed), nil
}

// sendTranscript posts the transcript of a voice message once, quoting the original.
func (a *App) sendTranscript(ctx context.Context, state *messageState, message transport.Message) {
	if message.Media == nil || message.Media.Kind != transport.AttachmentAudio || message.Media.Transcript == "" {
		return
	}
	if !a.processor.claimTranscript(state) {
		return
	}
	outbound := transport.OutboundMessage{
		ChatID:    message.ChatID,
		Text:      a.transcriptLabel + ":\n" + message.Media.Transcript,
		ReplyToID: message.ID,
	}
	id, err := a.messenger.SendText(ctx, outbound)
	if err != nil {
		a.processor.unclaimTranscript(state)
		a.logger.ErrorContext(ctx, "transcript send failed", "chat_id", message.ChatID, "message_id", message.ID, "error", err)
		return
	}
	a.processor.addSent(state, sentOutbound{message: outbound, id: id})
	a.logger.InfoContext(ctx, "transcript sent", "chat_id", message.ChatID, "message_id", id, "reply_to_id", message.ID)
}

func (a *App) markMediaSeen(message transport.Message) {
	if a.media == nil || message.IsFromSelf {
		return
	}
	if attachment, ok := media.Primary(message); ok {
		a.seenMedia.add(media.Key(message, attachment))
	}
}

// needsMediaProcessing reports whether an updated message has an attachment that was never
// processed, e.g. a large file that finished downloading after the first pass.
func (a *App) needsMediaProcessing(message transport.Message) bool {
	if a.media == nil || message.IsFromSelf {
		return false
	}
	attachment, ok := media.Primary(message)
	if !ok {
		return false
	}
	return !a.seenMedia.has(media.Key(message, attachment))
}

const (
	seenMediaTTL = 24 * time.Hour
	seenMediaMax = 10000
)

// seenSet remembers processed attachment keys for a while. It is in memory only.
type seenSet struct {
	mu    sync.Mutex
	items map[string]time.Time
	now   func() time.Time
}

func newSeenSet() *seenSet {
	return &seenSet{items: map[string]time.Time{}, now: time.Now}
}

func (s *seenSet) add(key string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	now := s.now()
	if len(s.items) >= seenMediaMax {
		for k, at := range s.items {
			if now.Sub(at) > seenMediaTTL {
				delete(s.items, k)
			}
		}
		if len(s.items) >= seenMediaMax {
			oldestKey, oldest := "", now
			for k, at := range s.items {
				if at.Before(oldest) {
					oldestKey, oldest = k, at
				}
			}
			delete(s.items, oldestKey)
		}
	}
	s.items[key] = now
}

func (s *seenSet) has(key string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	at, ok := s.items[key]
	return ok && s.now().Sub(at) <= seenMediaTTL
}
