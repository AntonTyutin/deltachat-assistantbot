package llm

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"strings"
	"time"

	"github.com/AntonTyutin/assistantbot-core/metrics"
)

type MediaKind string

const (
	MediaImage MediaKind = "image"
	MediaAudio MediaKind = "audio"
)

// MediaPart is one image or audio file sent to a multimodal model.
type MediaPart struct {
	Kind     MediaKind
	MimeType string
	// Format is the input_audio format (ogg, mp3, wav, ...); used for audio only.
	Format string
	Data   []byte
}

// MediaClient completes JSON tasks that take images or audio as input.
type MediaClient interface {
	CompleteJSONWithMedia(ctx context.Context, task string, input any, schema string, media []MediaPart) (json.RawMessage, error)
}

type mediaContentPart struct {
	Type       string           `json:"type"`
	Text       string           `json:"text,omitempty"`
	ImageURL   *mediaImageURL   `json:"image_url,omitempty"`
	InputAudio *mediaInputAudio `json:"input_audio,omitempty"`
}

type mediaImageURL struct {
	URL string `json:"url"`
}

type mediaInputAudio struct {
	Data   string `json:"data"`
	Format string `json:"format"`
}

type mediaChatMessage struct {
	Role    string `json:"role"`
	Content any    `json:"content"`
}

type mediaRequestBody struct {
	Model               string             `json:"model"`
	Messages            []mediaChatMessage `json:"messages"`
	Temperature         float32            `json:"temperature"`
	MaxCompletionTokens int                `json:"max_completion_tokens,omitempty"`
}

// CompleteJSONWithMedia is CompleteJSON with images or audio attached to the user message.
// It uses a raw HTTP request because go-openai has no input_audio content part.
func (c *OpenRouterClient) CompleteJSONWithMedia(ctx context.Context, task string, input any, schema string, media []MediaPart) (json.RawMessage, error) {
	if len(media) == 0 {
		return nil, fmt.Errorf("no media provided for task %q", task)
	}
	inputJSON, err := json.Marshal(input)
	if err != nil {
		return nil, err
	}
	var raw json.RawMessage
	err = c.withModelRetry(ctx, task, func(ctx context.Context, model string) error {
		var attemptErr error
		raw, attemptErr = c.completeJSONWithMediaModel(ctx, model, task, schema, inputJSON, media)
		return attemptErr
	})
	if err != nil {
		return nil, err
	}
	return raw, nil
}

func (c *OpenRouterClient) completeJSONWithMediaModel(ctx context.Context, model, task, schema string, inputJSON []byte, media []MediaPart) (json.RawMessage, error) {
	if c.prompts == nil {
		return nil, fmt.Errorf("llm prompts not configured")
	}
	systemPrompt := c.prompts.SystemPrompt(task)
	userPrompt := CompleteJSONUserPrompt(task, schema, inputJSON)
	PromptPartsForCompleteJSON(systemPrompt, userPrompt).Record(c.mrec(), task)

	parts := []mediaContentPart{{Type: "text", Text: userPrompt}}
	for _, part := range media {
		encoded := base64.StdEncoding.EncodeToString(part.Data)
		switch part.Kind {
		case MediaImage:
			parts = append(parts, mediaContentPart{
				Type:     "image_url",
				ImageURL: &mediaImageURL{URL: "data:" + part.MimeType + ";base64," + encoded},
			})
		case MediaAudio:
			parts = append(parts, mediaContentPart{
				Type:       "input_audio",
				InputAudio: &mediaInputAudio{Data: encoded, Format: part.Format},
			})
		default:
			return nil, fmt.Errorf("unsupported media kind %q", part.Kind)
		}
	}
	body := mediaRequestBody{
		Model: model,
		Messages: []mediaChatMessage{
			{Role: "system", Content: systemPrompt},
			{Role: "user", Content: parts},
		},
		Temperature:         0.2,
		MaxCompletionTokens: c.maxCompletionTokensForTask(task),
	}
	c.debugLogMediaRequest(ctx, task, model, body, media)

	httpClient := c.mediaHTTPClient
	if httpClient == nil {
		httpClient = c.httpClient
	}
	start := time.Now()
	resp, err := c.postChatCompletion(ctx, httpClient, body)
	dur := time.Since(start)
	method := metrics.MethodCompleteJSONMedia
	if err != nil {
		c.mrec().RecordChatCompletion(task, model, method, dur, err, "", 0, 0, 0)
		return nil, err
	}
	c.debugLogChatResponse(ctx, task, model, method, 0, resp)
	u := resp.Usage
	if len(resp.Choices) == 0 {
		c.mrec().RecordChatCompletion(task, model, method, dur, nil, "empty_choices", u.PromptTokens, u.CompletionTokens, u.TotalTokens)
		return nil, fmt.Errorf("llm response has no choices")
	}
	content, ok := jsonContent(resp.Choices[0].Message.Content)
	if !ok {
		c.mrec().RecordChatCompletion(task, model, method, dur, nil, "invalid_json", u.PromptTokens, u.CompletionTokens, u.TotalTokens)
		return nil, fmt.Errorf("llm returned invalid JSON")
	}
	c.mrec().RecordChatCompletion(task, model, method, dur, nil, "success", u.PromptTokens, u.CompletionTokens, u.TotalTokens)
	return content, nil
}

// jsonContent strips optional markdown fences and reports whether the rest is valid JSON.
func jsonContent(raw string) (json.RawMessage, bool) {
	content := strings.TrimSpace(raw)
	content = strings.TrimPrefix(content, "```json")
	content = strings.TrimPrefix(content, "```")
	content = strings.TrimSuffix(content, "```")
	content = strings.TrimSpace(content)
	if !json.Valid([]byte(content)) {
		return nil, false
	}
	return json.RawMessage(content), true
}

// debugLogMediaRequest logs the request with media replaced by a short description,
// so debug logs do not get megabytes of base64.
func (c *OpenRouterClient) debugLogMediaRequest(ctx context.Context, task, model string, body mediaRequestBody, media []MediaPart) {
	if !c.debugEnabled(ctx) {
		return
	}
	described := make([]string, 0, len(media))
	for _, part := range media {
		described = append(described, fmt.Sprintf("<%s, %d bytes, %s>", part.Kind, len(part.Data), part.MimeType))
	}
	text := ""
	if parts, ok := body.Messages[1].Content.([]mediaContentPart); ok && len(parts) > 0 {
		text = parts[0].Text
	}
	c.logger.DebugContext(ctx, "llm request",
		"task", task,
		"model", model,
		"method", metrics.MethodCompleteJSONMedia,
		"step", 0,
		"max_completion_tokens", body.MaxCompletionTokens,
		"system", body.Messages[0].Content,
		"user", text,
		"media", described,
	)
}
