package llm

import (
	"context"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"

	openai "github.com/sashabaranov/go-openai"
)

func TestChatWithToolsStopsRetryWhenToolRejected(t *testing.T) {
	t.Parallel()
	var calls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		w.WriteHeader(http.StatusForbidden)
		_, _ = w.Write([]byte(`{"error":{"message":"Tool 'openrouter:web_fetch' is blocked by this workspace's server tool policy.","code":403}}`))
	}))
	t.Cleanup(srv.Close)

	client := NewOpenRouterClient(srv.URL, "test-key", "test-model", nil, nil, 0, 128, nil)
	_, err := client.ChatWithTools(t.Context(), TaskGenerateChatReply,
		[]openai.ChatCompletionMessage{{Role: openai.ChatMessageRoleUser, Content: "hi"}},
		[]ToolDefinition{{Type: "openrouter:web_fetch"}},
		func(_ context.Context, _, _ string) (string, error) { return "", nil },
	)
	if !IsToolRejected(err) {
		t.Fatalf("expected tool rejected error, got %v", err)
	}
	if got := calls.Load(); got != 1 {
		t.Fatalf("expected 1 request without retries, got %d", got)
	}
}
