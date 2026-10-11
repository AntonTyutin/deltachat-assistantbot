package app

import (
	"context"
	"errors"
	"strings"
	"sync"

	"github.com/AntonTyutin/assistantbot-core/media"
	"github.com/AntonTyutin/assistantbot-core/tracing"
	"github.com/AntonTyutin/assistantbot-core/transport"
)

var (
	errMessageDeleted = errors.New("message deleted")
	errMessageUpdated = errors.New("message updated")
)

type messageProcessor struct {
	states sync.Map // string -> *messageState
}

type messageState struct {
	mu sync.Mutex

	message  transport.Message
	revision uint64
	deleted  bool
	runToken uint64

	runCancel    context.CancelCauseFunc
	memoryCancel context.CancelCauseFunc
	replyCancel  context.CancelCauseFunc

	// Media enrichment result for the attachment identified by mediaKey. It survives
	// revisions (caption edits) so the same file is not sent to the LLM twice.
	mediaKey       string
	mediaInfo      *transport.MediaInfo
	transcriptSent bool
	// sent holds bot messages sent before the reply (the transcript), stored in memory with it.
	sent []sentOutbound
}

type sentOutbound struct {
	message transport.OutboundMessage
	id      string
}

func newMessageProcessor() *messageProcessor {
	return &messageProcessor{}
}

func messageKey(chatID, messageID string) string {
	return chatID + "\x00" + messageID
}

// begin starts processing for a message and returns a cancellable context.
// The release function must be called when processing finishes.
func (p *messageProcessor) begin(parent context.Context, message transport.Message) (context.Context, func(), *messageState) {
	key := messageKey(message.ChatID, message.ID)
	raw, _ := p.states.LoadOrStore(key, &messageState{})
	st := raw.(*messageState)

	st.mu.Lock()
	st.message = message
	st.deleted = false
	st.runToken++
	runToken := st.runToken
	if st.runCancel != nil {
		st.runCancel(errMessageUpdated)
	}
	if st.memoryCancel != nil {
		st.memoryCancel(errMessageUpdated)
	}
	if st.replyCancel != nil {
		st.replyCancel(errMessageUpdated)
	}
	parent = tracing.WithTraceID(parent, tracing.NewID())
	runCtx, runCancel := context.WithCancelCause(parent)
	st.runCancel = runCancel
	st.memoryCancel = nil
	st.replyCancel = nil
	st.mu.Unlock()

	release := func() {
		st.mu.Lock()
		if st.runToken != runToken {
			st.mu.Unlock()
			return
		}
		if st.memoryCancel != nil {
			st.memoryCancel(errMessageUpdated)
			st.memoryCancel = nil
		}
		if st.replyCancel != nil {
			st.replyCancel(errMessageUpdated)
			st.replyCancel = nil
		}
		st.runCancel = nil
		st.mu.Unlock()
		p.states.CompareAndDelete(key, st)
	}
	return runCtx, release, st
}

// onUpdated applies an update to a message that is being processed. It reports false when
// no processing is running for the message.
func (p *messageProcessor) onUpdated(message transport.Message) bool {
	key := messageKey(message.ChatID, message.ID)
	raw, ok := p.states.Load(key)
	if !ok {
		return false
	}
	st := raw.(*messageState)
	st.mu.Lock()
	defer st.mu.Unlock()
	if st.deleted {
		return true
	}
	st.message = message
	st.revision++
	if st.memoryCancel != nil {
		st.memoryCancel(errMessageUpdated)
		st.memoryCancel = nil
	}
	if st.replyCancel != nil {
		st.replyCancel(errMessageUpdated)
		st.replyCancel = nil
	}
	return true
}

func (p *messageProcessor) onDeleted(chatID, messageID string) {
	key := messageKey(chatID, messageID)
	raw, ok := p.states.Load(key)
	if !ok {
		return
	}
	st := raw.(*messageState)
	st.mu.Lock()
	defer st.mu.Unlock()
	st.deleted = true
	if st.memoryCancel != nil {
		st.memoryCancel(errMessageDeleted)
		st.memoryCancel = nil
	}
	if st.replyCancel != nil {
		st.replyCancel(errMessageDeleted)
		st.replyCancel = nil
	}
	if st.runCancel != nil {
		st.runCancel(errMessageDeleted)
	}
}

// snapshot returns the current message revision. When the message attachment was already
// analyzed, the result is applied with the current caption.
func (p *messageProcessor) snapshot(st *messageState) (transport.Message, uint64, bool) {
	st.mu.Lock()
	defer st.mu.Unlock()
	message := st.message
	if st.mediaInfo != nil {
		if attachment, ok := media.Primary(message); ok && media.Key(message, attachment) == st.mediaKey {
			info := *st.mediaInfo
			info.Caption = strings.TrimSpace(message.Text)
			message = media.Apply(message, info)
		}
	}
	return message, st.revision, st.deleted
}

func (p *messageProcessor) setMedia(st *messageState, key string, info transport.MediaInfo) {
	st.mu.Lock()
	defer st.mu.Unlock()
	st.mediaKey = key
	st.mediaInfo = &info
}

// claimTranscript reports whether the caller should send the transcript; true only once per message.
func (p *messageProcessor) claimTranscript(st *messageState) bool {
	st.mu.Lock()
	defer st.mu.Unlock()
	if st.transcriptSent {
		return false
	}
	st.transcriptSent = true
	return true
}

// unclaimTranscript allows a retry after a failed transcript send.
func (p *messageProcessor) unclaimTranscript(st *messageState) {
	st.mu.Lock()
	defer st.mu.Unlock()
	st.transcriptSent = false
}

func (p *messageProcessor) addSent(st *messageState, sent sentOutbound) {
	st.mu.Lock()
	defer st.mu.Unlock()
	st.sent = append(st.sent, sent)
}

func (p *messageProcessor) takeSent(st *messageState) []sentOutbound {
	st.mu.Lock()
	defer st.mu.Unlock()
	sent := st.sent
	st.sent = nil
	return sent
}

// memoryContext returns a context for one memory attempt. A message update cancels the
// previous memory context without stopping the overall processing context.
func (p *messageProcessor) memoryContext(parent context.Context, st *messageState) context.Context {
	st.mu.Lock()
	defer st.mu.Unlock()
	if st.deleted {
		ctx, cancel := context.WithCancelCause(parent)
		cancel(errMessageDeleted)
		return ctx
	}
	if st.memoryCancel != nil {
		st.memoryCancel(errMessageUpdated)
	}
	ctx, cancel := context.WithCancelCause(parent)
	st.memoryCancel = cancel
	return ctx
}

// replyContext returns a context for one reply/LLM attempt. A message update cancels the
// previous reply context without stopping the overall processing context.
func (p *messageProcessor) replyContext(parent context.Context, st *messageState) context.Context {
	st.mu.Lock()
	defer st.mu.Unlock()
	if st.deleted {
		ctx, cancel := context.WithCancelCause(parent)
		cancel(errMessageDeleted)
		return ctx
	}
	if st.replyCancel != nil {
		st.replyCancel(errMessageUpdated)
	}
	ctx, cancel := context.WithCancelCause(parent)
	st.replyCancel = cancel
	return ctx
}

func isProcessingCancelled(err error) bool {
	return errors.Is(err, errMessageDeleted) || errors.Is(err, errMessageUpdated) || errors.Is(err, context.Canceled)
}

func isContextCancelled(ctx context.Context) bool {
	cause := context.Cause(ctx)
	return errors.Is(cause, errMessageDeleted) || errors.Is(cause, errMessageUpdated) || errors.Is(ctx.Err(), context.Canceled)
}
