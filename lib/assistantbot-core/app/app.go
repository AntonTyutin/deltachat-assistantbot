package app

import (
	"context"
	"log/slog"
	"sync"
	"time"

	"github.com/AntonTyutin/assistantbot-core/media"
	"github.com/AntonTyutin/assistantbot-core/memory"
	"github.com/AntonTyutin/assistantbot-core/metrics"
	"github.com/AntonTyutin/assistantbot-core/reply"
	"github.com/AntonTyutin/assistantbot-core/storage"
	"github.com/AntonTyutin/assistantbot-core/tracing"
	"github.com/AntonTyutin/assistantbot-core/transport"
)

type App struct {
	messenger  transport.Messenger
	memory     *memory.Pipeline
	replies    *reply.Service
	logger     *slog.Logger
	recorder   metrics.Recorder
	processor  *messageProcessor
	chatMemory *chatMemoryLocker

	media           *media.Enricher
	transcriptLabel string
	seenMedia       *seenSet

	// pending tracks background storage of reminders and notifications; pendingClosed
	// (under pendingMu) stops new work once shutdown waits for it.
	pending       sync.WaitGroup
	pendingMu     sync.Mutex
	pendingClosed bool
}

func New(messenger transport.Messenger, memoryPipeline *memory.Pipeline, replyService *reply.Service, logger *slog.Logger, recorder metrics.Recorder, opts ...Option) *App {
	if recorder == nil {
		recorder = metrics.Noop
	}
	a := &App{
		messenger:       messenger,
		memory:          memoryPipeline,
		replies:         replyService,
		logger:          logger,
		recorder:        recorder,
		processor:       newMessageProcessor(),
		chatMemory:      newChatMemoryLocker(recorder),
		transcriptLabel: DefaultTranscriptLabel,
		seenMedia:       newSeenSet(),
	}
	for _, o := range opts {
		o(a)
	}
	return a
}

// RunChatMemory enqueues fn on the per-chat prepare FIFO queue (fast path before reply).
func (a *App) RunChatMemory(ctx context.Context, chatID string, fn func(context.Context) error) error {
	return a.chatMemory.runPrepare(ctx, chatID, fn)
}

func (a *App) DeliverDueReminders(ctx context.Context, now time.Time) error {
	return a.memory.DeliverDueReminders(ctx, now, func(ctx context.Context, chatID, text string) error {
		id, err := a.messenger.SendText(ctx, transport.OutboundMessage{ChatID: chatID, Text: text})
		if err != nil {
			return err
		}
		a.storeOutbound(ctx, chatID, id, text)
		return nil
	})
}

func (a *App) Run(ctx context.Context) error {
	return a.messenger.Run(ctx, transport.EventHandlers{
		OnNewMessage: func(ctx context.Context, message transport.Message) error {
			a.startMessageProcessing(ctx, message)
			return nil
		},
		OnMessageUpdated: func(ctx context.Context, message transport.Message) error {
			if err := a.handleMessageUpdated(ctx, message); err != nil {
				a.logger.Error("message update handler failed", "chat_id", message.ChatID, "message_id", message.ID, "error", err)
			}
			return nil
		},
		OnMessageDeleted: func(ctx context.Context, chatID, messageID string) error {
			if err := a.handleMessageDeleted(ctx, chatID, messageID); err != nil {
				a.logger.Error("message delete handler failed", "chat_id", chatID, "message_id", messageID, "error", err)
			}
			return nil
		},
		OnLocationUpdated: func(ctx context.Context, participantID string, latitude, longitude float64) error {
			if err := a.handleLocationUpdated(ctx, participantID, latitude, longitude); err != nil {
				a.logger.Error("location update handler failed", "participant_id", participantID, "error", err)
			}
			return nil
		},
	})
}

func (a *App) startMessageProcessing(parent context.Context, message transport.Message) {
	// Mark the attachment before the goroutine starts, so an update event that arrives
	// before begin() does not start a second run for the same file.
	a.markMediaSeen(message)
	go func() {
		procCtx, release, state := a.processor.begin(parent, message)
		defer release()
		if err := a.handleMessageProcessing(procCtx, state, message, false); err != nil && !isProcessingCancelled(err) {
			a.logger.ErrorContext(procCtx, "message processing failed", "chat_id", message.ChatID, "message_id", message.ID, "error", err)
		}
	}()
}

func (a *App) handleMessageUpdated(ctx context.Context, message transport.Message) error {
	if a.processor.onUpdated(message) {
		a.logger.Info("message update scheduled", "chat_id", message.ChatID, "message_id", message.ID)
		return nil
	}
	if a.needsMediaProcessing(message) {
		a.logger.Info("message media became available", "chat_id", message.ChatID, "message_id", message.ID)
		a.startMessageProcessing(ctx, message)
	}
	return nil
}

func (a *App) handleMessageDeleted(parent context.Context, chatID, messageID string) error {
	a.processor.onDeleted(chatID, messageID)
	if chatID != "" && messageID != "" {
		bgCtx := tracing.WithParentTraceID(tracing.WithTraceID(parent, tracing.NewID()), tracing.TraceID(parent))
		go func() {
			if err := a.chatMemory.runBackground(bgCtx, chatID, func(ctx context.Context) error {
				return a.memory.ProcessMessageDelete(ctx, chatID, messageID)
			}); err != nil {
				a.logger.ErrorContext(bgCtx, "background memory delete failed",
					"chat_id", chatID,
					"message_id", messageID,
					"error", err,
				)
			}
		}()
	}
	a.logger.Info("message delete scheduled", "chat_id", chatID, "message_id", messageID)
	return nil
}

func (a *App) handleLocationUpdated(ctx context.Context, participantID string, latitude, longitude float64) error {
	if participantID == "" {
		return nil
	}
	if err := a.memory.UpdateParticipantLocationFromCoordinates(ctx, participantID, latitude, longitude); err != nil {
		return err
	}
	a.logger.Info("participant location updated from coordinates", "participant_id", participantID)
	return nil
}

// HandleMessage runs the full inbound pipeline synchronously. Tests and direct callers use it;
// the transport path uses startMessageProcessing instead.
func (a *App) HandleMessage(ctx context.Context, message transport.Message) error {
	procCtx, release, state := a.processor.begin(ctx, message)
	defer release()
	return a.handleMessageProcessing(procCtx, state, message, true)
}

func (a *App) handleMessageProcessing(procCtx context.Context, state *messageState, message transport.Message, waitBackground bool) (err error) {
	if message.SentAt.IsZero() {
		message.SentAt = time.Now()
	}
	handleStart := time.Now()
	var sentReply bool
	var background sync.WaitGroup
	defer func() {
		if waitBackground {
			background.Wait()
		}
		if isProcessingCancelled(err) || isContextCancelled(procCtx) {
			err = nil
		}
		result := metrics.ResultError
		if err == nil {
			if sentReply {
				result = metrics.ResultReplied
			} else {
				result = metrics.ResultNoReply
			}
		}
		a.recorder.RecordInboundMessageHandle(result, time.Since(handleStart))
	}()

	defer func() {
		// Store bot messages already sent (the transcript) even if processing failed later.
		if err != nil && !isProcessingCancelled(err) {
			if sent := a.processor.takeSent(state); len(sent) > 0 {
				a.finishMessageMemory(procCtx, state, sent, !waitBackground)
			}
		}
	}()

	if _, _, deleted := a.processor.snapshot(state); deleted {
		return errMessageDeleted
	}

	if err := a.memory.EnsureChat(procCtx, message); err != nil {
		return err
	}

	var outbound *transport.OutboundMessage
	var classification reply.Classification
	var topic storage.Topic
	var revision uint64
	var deleted bool
	for {
		message, revision, deleted = a.processor.snapshot(state)
		if deleted {
			return errMessageDeleted
		}

		revBefore := revision
		message, err = a.enrichMedia(procCtx, state, message)
		if err != nil {
			return err
		}
		a.sendTranscript(procCtx, state, message)

		err = a.RunChatMemory(procCtx, message.ChatID, func(ctx context.Context) error {
			var prepErr error
			prepStart := time.Now()
			topic, prepErr = a.memory.PrepareForReply(ctx, message)
			a.recorder.RecordMessagePhase(metrics.PhaseMemoryPrepare, time.Since(prepStart))
			return prepErr
		})
		if err != nil {
			return err
		}

		replyCtx := a.processor.replyContext(procCtx, state)
		t1 := time.Now()
		outbound, classification, err = a.replies.Decide(replyCtx, message, topic)
		a.recorder.RecordMessagePhase(metrics.PhaseReply, time.Since(t1))
		if err != nil {
			if isContextCancelled(replyCtx) {
				message, revision, deleted = a.processor.snapshot(state)
				if deleted {
					return errMessageDeleted
				}
				if revision != revBefore {
					continue
				}
			}
			return err
		}

		message, revision, deleted = a.processor.snapshot(state)
		if deleted {
			return errMessageDeleted
		}
		if revision == revBefore {
			break
		}
	}

	a.logger.InfoContext(procCtx, "message classified", "chat_id", message.ChatID, "message_id", message.ID, "intent", classification.Intent, "reason", classification.Reason)

	var replyID string
	if outbound != nil {
		if _, _, deleted = a.processor.snapshot(state); deleted {
			return errMessageDeleted
		}
		if isContextCancelled(procCtx) {
			return context.Cause(procCtx)
		}

		t2 := time.Now()
		replyID, err = a.messenger.SendText(procCtx, *outbound)
		if err != nil {
			return err
		}
		sentReply = true
		a.recorder.RecordMessagePhase(metrics.PhaseSend, time.Since(t2))

		message, _, deleted = a.processor.snapshot(state)
		if deleted {
			return errMessageDeleted
		}
		a.logger.InfoContext(procCtx, "reply sent", "chat_id", outbound.ChatID, "message_id", replyID, "reply_to_id", outbound.ReplyToID)
	}

	sent := a.processor.takeSent(state)
	if outbound != nil {
		sent = append(sent, sentOutbound{message: *outbound, id: replyID})
	}
	background.Add(1)
	go func() {
		defer background.Done()
		a.finishMessageMemory(procCtx, state, sent, !waitBackground)
	}()

	return nil
}

func (a *App) finishMessageMemory(procCtx context.Context, state *messageState, sent []sentOutbound, async bool) {
	message, _, deleted := a.processor.snapshot(state)
	if deleted {
		return
	}
	chatID := message.ChatID
	if chatID == "" && len(sent) > 0 {
		chatID = sent[0].message.ChatID
	}
	bgCtx := tracing.WithParentTraceID(tracing.WithTraceID(procCtx, tracing.NewID()), tracing.TraceID(procCtx))
	run := func() {
		_ = a.chatMemory.runBackground(bgCtx, chatID, func(ctx context.Context) error {
			a.finishMessageMemoryLocked(ctx, state, sent)
			return nil
		})
	}
	if async {
		go run()
		return
	}
	run()
}

func (a *App) finishMessageMemoryLocked(procCtx context.Context, state *messageState, sent []sentOutbound) {
	for {
		message, revision, deleted := a.processor.snapshot(state)
		if deleted {
			return
		}

		revBefore := revision
		memoryCtx := a.processor.memoryContext(procCtx, state)
		t0 := time.Now()
		err := a.memory.ProcessMessageUpdate(memoryCtx, message)
		a.recorder.RecordMessagePhase(metrics.PhaseMemoryBackground, time.Since(t0))
		if err != nil {
			if isContextCancelled(memoryCtx) {
				message, revision, deleted = a.processor.snapshot(state)
				if deleted {
					return
				}
				if revision != revBefore {
					continue
				}
			}
			a.logger.ErrorContext(procCtx, "background memory update failed",
				"chat_id", message.ChatID,
				"message_id", message.ID,
				"error", err,
			)
			return
		}

		message, revision, deleted = a.processor.snapshot(state)
		if deleted {
			return
		}
		if revision != revBefore {
			continue
		}
		break
	}

	for _, out := range sent {
		if out.id == "" {
			continue
		}
		message, _, deleted := a.processor.snapshot(state)
		if deleted {
			return
		}
		outboundStart := time.Now()
		if _, err := a.memory.ProcessMessage(procCtx, transport.Message{
			ID:         out.id,
			ChatID:     out.message.ChatID,
			SenderID:   "self",
			Sender:     "Me",
			Text:       out.message.Text,
			IsGroup:    message.IsGroup,
			IsFromSelf: true,
			ReplyToID:  out.message.ReplyToID,
			SentAt:     time.Now(),
		}); err != nil {
			a.logger.ErrorContext(procCtx, "background outbound message storage failed",
				"chat_id", out.message.ChatID,
				"message_id", out.id,
				"error", err,
			)
		} else {
			a.recorder.RecordMessagePhase(metrics.PhaseMemoryOutbound, time.Since(outboundStart))
		}
	}
}
