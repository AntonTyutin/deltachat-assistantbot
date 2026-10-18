package runner

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/AntonTyutin/assistantbot-core/app"
	"github.com/AntonTyutin/assistantbot-core/llm"
	"github.com/AntonTyutin/assistantbot-core/llm/prompts"
	"github.com/AntonTyutin/assistantbot-core/mcpclient"
	"github.com/AntonTyutin/assistantbot-core/media"
	"github.com/AntonTyutin/assistantbot-core/memory"
	"github.com/AntonTyutin/assistantbot-core/metrics"
	"github.com/AntonTyutin/assistantbot-core/notify"
	"github.com/AntonTyutin/assistantbot-core/reply"
	"github.com/AntonTyutin/assistantbot-core/scheduler"
	"github.com/AntonTyutin/assistantbot-core/storage"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/promhttp"

	"assistantbot/internal/adminapi"
	"assistantbot/internal/config"
	"assistantbot/internal/deltachat"
	"assistantbot/internal/version"
)

func NewFromConfig(ctx context.Context, cfg config.Config, logger *slog.Logger) (_ *app.App, _ func(), err error) {
	if err := cfg.ValidateRun(); err != nil {
		return nil, nil, err
	}

	// Bind all ports first, so a busy or bad address stops startup before anything else runs.
	ports, err := listenPorts(cfg)
	if err != nil {
		return nil, nil, err
	}
	// cleanupFns run concurrently on shutdown; closeStore runs last, after pending memory writes.
	cleanupFns := []func(){}
	closeStore := func() {}
	defer func() {
		if err != nil {
			ports.close()
			runConcurrently(cleanupFns)
			closeStore()
		}
	}()

	for _, w := range cfg.MCPConfigWarnings {
		logger.Warn("mcp configuration", "detail", w)
	}
	if config.AppDebug() {
		logger.Warn("APP_DEBUG enabled", "detail", "LLM and tool call payloads are logged at debug level and may contain sensitive data")
	}

	store, err := storage.Open(ctx, cfg.DBPath, cfg.DBEncryptionKey, storage.Options{
		RecentMessagesLimit: cfg.RecentMessagesLimit,
		EmbeddingDimensions: cfg.EmbeddingDimensions,
	})
	if err != nil {
		return nil, nil, fmt.Errorf("open storage: %w", err)
	}

	closeStore = func() {
		if err := store.Close(); err != nil {
			logger.Error("store close failed", "error", err)
		}
	}

	deltachatClient := deltachat.NewRPCClient(cfg.DeltaChatRPCServerCmd, cfg.DeltaChatAccountsPath)
	metricsBotID := metricsBotIDFallback()
	if accountAddr, err := deltachatClient.ConfiguredAccountAddr(ctx); err != nil {
		logger.Warn("could not resolve bot account address for metrics bot_id; using hostname", "error", err, "bot_id", metricsBotID)
	} else {
		metricsBotID = accountAddr
	}

	recorder := metrics.Noop
	if ports.metrics != nil {
		shutdownMetrics, metricsRecorder := startMetricsServer(ctx, ports.metrics, metricsBotID, logger)
		cleanupFns = append(cleanupFns, shutdownMetrics)
		recorder = metricsRecorder
	}

	promptReg, err := prompts.Load(cfg.LLMPromptsFile)
	if err != nil {
		return nil, nil, fmt.Errorf("load llm prompts: %w", err)
	}
	promptReg.SetInstanceContext(prompts.InstanceContext{
		BotNames: cfg.BotNames,
		Version:  version.Version,
	})

	llmClient := llm.NewOpenRouterClient(
		cfg.LLMBaseURL,
		cfg.LLMAPIKey,
		cfg.LLMModel,
		cfg.LLMTaskModels,
		cfg.LLMTaskMaxCompletionTokens,
		cfg.HTTPTimeout,
		cfg.LLMMaxCompletionTokens,
		logger,
		llm.WithPrompts(promptReg),
		llm.WithRecorder(recorder),
		llm.WithRetryBackoffMultiplier(cfg.LLMRetryBackoffMultiplier),
		llm.WithMediaTimeout(cfg.MediaTimeout),
	)
	embedder := llm.NewOpenAICompatibleEmbedder(
		cfg.LLMBaseURL,
		cfg.LLMAPIKey,
		cfg.EmbeddingModel,
		cfg.EmbeddingDimensions,
		cfg.HTTPTimeout,
		llm.WithEmbedderLogger(logger),
		llm.WithEmbedderRecorder(recorder),
	)

	var mcpReg *mcpclient.Registry
	if len(cfg.MCPServers) > 0 {
		logger.Info("connecting mcp servers", "count", len(cfg.MCPServers))
		httpClient := &http.Client{Timeout: cfg.HTTPTimeout}
		connectCtx, cancel := context.WithTimeout(ctx, cfg.HTTPTimeout)
		var connectWarnings []string
		mcpReg, connectWarnings = mcpclient.Connect(connectCtx, cfg.MCPServers, httpClient, recorder, logger)
		cancel()
		for _, w := range connectWarnings {
			logger.Warn("mcp connection", "detail", w)
		}
		if mcpReg != nil {
			cleanupFns = append(cleanupFns, func() {
				if err := mcpReg.Close(); err != nil {
					logger.Error("mcp registry close failed", "error", err)
				}
			})
		}
	}

	memoryPipeline := memory.NewPipeline(store, llmClient, embedder, mcpReg, promptReg, memory.Config{
		TopicKNNMessages: cfg.TopicKNNMessages,
		TopicKNNTopics:   cfg.TopicKNNTopics,
		ListKNNLists:     cfg.ListKNNLists,
		Recorder:         recorder,
		Logger:           logger,
	})
	replyService := reply.NewService(memoryPipeline, llmClient, promptReg, cfg.BotNames, mcpReg, logger, recorder, cfg.RecentMessagesLimit)
	mediaEnricher := media.NewEnricher(llmClient, cfg.MediaMaxBytes)
	bot := app.New(deltachatClient, memoryPipeline, replyService, logger, recorder, app.WithMedia(mediaEnricher, cfg.TranscriptLabel))

	if cfg.NotifyAddr != "" {
		if err := os.MkdirAll(cfg.NotifyTmpDir, 0o700); err != nil {
			return nil, nil, fmt.Errorf("create notify tmp dir: %w", err)
		}
		removeStaleUploads(cfg.NotifyTmpDir, logger)
		mux := http.NewServeMux()
		mux.Handle("/api/notify", notify.NewHandler(notify.Config{
			Token:         cfg.NotifyToken,
			Targets:       cfg.NotifyTargets,
			TmpDir:        cfg.NotifyTmpDir,
			Prefix:        cfg.NotifyPrefix,
			RatePerMinute: cfg.NotifyRatePerMinute,
		}, bot, logger))
		cleanupFns = append(cleanupFns, startHTTPServer(ctx, "notify", &http.Server{
			Addr:              cfg.NotifyAddr,
			Handler:           mux,
			ReadHeaderTimeout: 10 * time.Second,
			// Leaves time for a 20 MB upload over a slow tunnel.
			ReadTimeout: 5 * time.Minute,
		}, ports.notify, logger))
		logger.Info("notify API enabled", "addr", cfg.NotifyAddr, "targets", len(cfg.NotifyTargets))
	}
	cleanupFns = append(cleanupFns, startHTTPServer(ctx, "admin", &http.Server{
		Addr:              cfg.AdminAddr,
		Handler:           adminapi.NewHandler(deltachatClient, logger),
		ReadHeaderTimeout: 10 * time.Second,
	}, ports.admin, logger))

	go func() {
		err := scheduler.RunReminders(ctx, cfg.ReminderPollInterval, logger, func(ctx context.Context, now time.Time) error {
			return bot.DeliverDueReminders(ctx, now)
		})
		if err != nil && !errors.Is(err, context.Canceled) {
			logger.Error("reminder scheduler stopped", "error", err)
		}
	}()

	logger.Info("Assistant Bot started", "db_path", cfg.DBPath, "model", cfg.LLMModel, "account", metricsBotID, "dc_accounts_path", cfg.DeltaChatAccountsPath)
	cleanup := func() {
		// One deadline for the whole shutdown, so it fits Docker's stop grace period.
		waitCtx, cancel := context.WithTimeout(context.Background(), shutdownTimeout)
		defer cancel()
		// Servers stop first, so no new notifications start while pending ones finish.
		runConcurrently(cleanupFns)
		if err := bot.WaitPending(waitCtx); err != nil {
			logger.Warn("pending memory writes not finished before shutdown", "error", err)
		}
		closeStore()
	}
	return bot, cleanup, nil
}

// shutdownTimeout covers server shutdown and pending memory writes; it fits in Docker's
// default 10 s stop grace period.
const shutdownTimeout = 9 * time.Second

func runConcurrently(fns []func()) {
	var wg sync.WaitGroup
	for i := len(fns) - 1; i >= 0; i-- {
		wg.Add(1)
		go func(f func()) {
			defer wg.Done()
			f()
		}(fns[i])
	}
	wg.Wait()
}

// removeStaleUploads deletes notify uploads left by a previous run that stopped before
// they were sent or analyzed. The dir is private to the bot.
func removeStaleUploads(dir string, logger *slog.Logger) {
	paths, err := filepath.Glob(filepath.Join(dir, notify.TempFilePattern))
	if err != nil {
		logger.Warn("list stale notify uploads failed", "dir", dir, "error", err)
		return
	}
	for _, path := range paths {
		if err := os.Remove(path); err != nil && !errors.Is(err, os.ErrNotExist) {
			logger.Warn("remove stale notify upload failed", "path", path, "error", err)
		}
	}
	if len(paths) > 0 {
		logger.Info("removed stale notify uploads", "count", len(paths))
	}
}

// boundPorts holds the listeners of the bot's HTTP servers; nil means the server is disabled.
type boundPorts struct {
	metrics net.Listener
	notify  net.Listener
	admin   net.Listener
}

func listenPorts(cfg config.Config) (boundPorts, error) {
	var ports boundPorts
	for _, p := range []struct {
		env  string
		addr string
		ln   *net.Listener
	}{
		{"ASSISTANT_BOT_METRICS_ADDR", strings.TrimSpace(cfg.MetricsAddr), &ports.metrics},
		{"ASSISTANT_BOT_NOTIFY_ADDR", cfg.NotifyAddr, &ports.notify},
		{"ASSISTANT_BOT_ADMIN_ADDR", cfg.AdminAddr, &ports.admin},
	} {
		if p.addr == "" {
			continue
		}
		ln, err := net.Listen("tcp", p.addr)
		if err != nil {
			ports.close()
			return boundPorts{}, fmt.Errorf("%s: listen on %s: %w", p.env, p.addr, err)
		}
		*p.ln = ln
	}
	return ports, nil
}

func (p boundPorts) close() {
	for _, ln := range []net.Listener{p.metrics, p.notify, p.admin} {
		if ln != nil {
			_ = ln.Close()
		}
	}
}

func startMetricsServer(ctx context.Context, ln net.Listener, botID string, logger *slog.Logger) (func(), metrics.Recorder) {
	reg := prometheus.NewRegistry()
	recorder := metrics.NewPrometheus(reg, botID, version.Version)
	mux := http.NewServeMux()
	mux.Handle("/metrics", promhttp.HandlerFor(reg, promhttp.HandlerOpts{EnableOpenMetrics: true}))
	shutdown := startHTTPServer(ctx, "metrics", &http.Server{
		Addr:    ln.Addr().String(),
		Handler: mux,
	}, ln, logger)
	return shutdown, recorder
}

// startHTTPServer serves srv on an already bound listener until ctx is done and returns a shutdown func.
func startHTTPServer(ctx context.Context, name string, srv *http.Server, ln net.Listener, logger *slog.Logger) func() {
	shutdown := func() {
		shutdownCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		if err := srv.Shutdown(shutdownCtx); err != nil && !errors.Is(err, http.ErrServerClosed) {
			logger.Error(name+" server shutdown", "error", err)
		}
	}
	go func() {
		logger.Info(name+" server listening", "addr", srv.Addr)
		if err := srv.Serve(ln); err != nil && !errors.Is(err, http.ErrServerClosed) {
			logger.Error(name+" server exited", "error", err)
		}
	}()
	go func() {
		<-ctx.Done()
		shutdown()
	}()
	return shutdown
}

func metricsBotIDFallback() string {
	host, err := os.Hostname()
	if err != nil {
		return "unknown"
	}
	host = strings.TrimSpace(host)
	if host == "" {
		return "unknown"
	}
	return host
}
