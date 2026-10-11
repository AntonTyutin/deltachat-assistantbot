package llm

import (
	"context"
	"encoding/json"
	"fmt"

	openai "github.com/sashabaranov/go-openai"
)

type StaticClient struct {
	Responses map[string]json.RawMessage
}

func (c StaticClient) CompleteJSON(_ context.Context, task string, _ any, _ string) (json.RawMessage, error) {
	if value, ok := c.Responses[task]; ok {
		return value, nil
	}
	return json.RawMessage(`{}`), nil
}

func (c StaticClient) ChatWithTools(_ context.Context, task string, _ []openai.ChatCompletionMessage, _ []ToolDefinition, _ ToolExecutorFunc) (string, error) {
	if value, ok := c.Responses[task]; ok {
		return string(value), nil
	}
	return "", fmt.Errorf("ChatWithTools not supported by StaticClient for task %q", task)
}

// CompleteJSONWithMedia returns the static response for task, like CompleteJSON.
func (c StaticClient) CompleteJSONWithMedia(ctx context.Context, task string, input any, schema string, _ []MediaPart) (json.RawMessage, error) {
	return c.CompleteJSON(ctx, task, input, schema)
}
