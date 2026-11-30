package llm

import (
	"errors"
	"fmt"
	"net/http"
	"strings"
)

// ErrAllModelsFailed is returned when every retry attempt failed for a task.
var ErrAllModelsFailed = errors.New("all llm retry attempts failed")

// ErrEmptyMessageContent is returned when the model finishes without tool calls and no text.
var ErrEmptyMessageContent = errors.New("llm returned empty message content")

// HTTPError is a non-2xx response from the chat completions endpoint.
type HTTPError struct {
	StatusCode int
	Body       string
}

func (e *HTTPError) Error() string {
	return fmt.Sprintf("chat completion http %d: %s", e.StatusCode, e.Body)
}

// IsToolRejected reports whether the provider rejected the request because of a tool
// (for example an OpenRouter server tool blocked by workspace policy). Such requests
// fail the same way with every model, so retrying them is pointless.
func IsToolRejected(err error) bool {
	var httpErr *HTTPError
	if !errors.As(err, &httpErr) {
		return false
	}
	if httpErr.StatusCode != http.StatusBadRequest && httpErr.StatusCode != http.StatusForbidden {
		return false
	}
	return strings.Contains(strings.ToLower(httpErr.Body), "tool")
}

func allModelsFailedError(task string, errs []error) error {
	return fmt.Errorf("%w for task %q: %w", ErrAllModelsFailed, task, errors.Join(errs...))
}
