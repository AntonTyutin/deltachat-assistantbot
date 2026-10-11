package llm

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/AntonTyutin/assistantbot-core/llm/prompts"
)

func TestCompleteJSONWithMediaSendsContentParts(t *testing.T) {
	var got struct {
		Model    string `json:"model"`
		Messages []struct {
			Role    string          `json:"role"`
			Content json.RawMessage `json:"content"`
		} `json:"messages"`
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, err := io.ReadAll(r.Body)
		if err != nil {
			t.Error(err)
		}
		if err := json.Unmarshal(body, &got); err != nil {
			t.Error(err)
		}
		_, _ = w.Write([]byte("{\"choices\":[{\"message\":{\"role\":\"assistant\",\"content\":\"```json\\n{\\\"transcript\\\":\\\"hi\\\"}\\n```\"}}]}"))
	}))
	t.Cleanup(srv.Close)

	client := NewOpenRouterClient(srv.URL, "key", "default-model", map[string]string{TaskTranscribeAudio: "audio-model"}, nil, 0, 128, nil,
		WithPrompts(prompts.FixedTestRegistry()))
	raw, err := client.CompleteJSONWithMedia(t.Context(), TaskTranscribeAudio, map[string]any{}, `{"transcript":""}`, []MediaPart{
		{Kind: MediaAudio, MimeType: "audio/ogg", Format: "ogg", Data: []byte("abc")},
		{Kind: MediaImage, MimeType: "image/png", Data: []byte("xyz")},
	})
	if err != nil {
		t.Fatal(err)
	}
	if string(raw) != `{"transcript":"hi"}` {
		t.Fatalf("unexpected result %s", raw)
	}
	if got.Model != "audio-model" || len(got.Messages) != 2 || got.Messages[0].Role != "system" {
		t.Fatalf("unexpected request: %+v", got)
	}
	var parts []mediaContentPart
	if err := json.Unmarshal(got.Messages[1].Content, &parts); err != nil {
		t.Fatal(err)
	}
	if len(parts) != 3 || parts[0].Type != "text" {
		t.Fatalf("unexpected parts: %+v", parts)
	}
	if parts[1].Type != "input_audio" || parts[1].InputAudio.Format != "ogg" || parts[1].InputAudio.Data != "YWJj" {
		t.Fatalf("unexpected audio part: %+v", parts[1])
	}
	if parts[2].Type != "image_url" || parts[2].ImageURL.URL != "data:image/png;base64,eHl6" {
		t.Fatalf("unexpected image part: %+v", parts[2])
	}
}
