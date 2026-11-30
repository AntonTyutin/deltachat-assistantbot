package llm

import (
	"errors"
	"fmt"
	"testing"
)

func TestAllModelsFailedError(t *testing.T) {
	err := allModelsFailedError("generate_chat_reply", []error{fmt.Errorf("model-a: timeout")})
	if !errors.Is(err, ErrAllModelsFailed) {
		t.Fatalf("expected ErrAllModelsFailed, got %v", err)
	}
}

func TestIsToolRejected(t *testing.T) {
	blocked := &HTTPError{StatusCode: 403, Body: `{"error":{"message":"Tool 'openrouter:web_fetch' is blocked by this workspace's server tool policy."}}`}
	cases := []struct {
		name string
		err  error
		want bool
	}{
		{"blocked server tool", blocked, true},
		{"wrapped in retry error", allModelsFailedError("generate_chat_reply", []error{fmt.Errorf("attempt 1 (m): %w", blocked)}), true},
		{"bad request about tools", &HTTPError{StatusCode: 400, Body: "invalid tool schema"}, true},
		{"rate limit", &HTTPError{StatusCode: 429, Body: "tool rate limit"}, false},
		{"model not found", &HTTPError{StatusCode: 404, Body: "No endpoints found that support tool use"}, false},
		{"forbidden without tool", &HTTPError{StatusCode: 403, Body: "key disabled"}, false},
		{"plain error", errors.New("tool failed"), false},
	}
	for _, tc := range cases {
		if got := IsToolRejected(tc.err); got != tc.want {
			t.Errorf("%s: got %v, want %v", tc.name, got, tc.want)
		}
	}
}
