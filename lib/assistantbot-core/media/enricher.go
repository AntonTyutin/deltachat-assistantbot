// Package media turns image and audio attachments into text the rest of the bot can use.
package media

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/AntonTyutin/assistantbot-core/llm"
	"github.com/AntonTyutin/assistantbot-core/transport"
)

// DefaultMaxBytes is the attachment size limit when none is configured.
const DefaultMaxBytes int64 = 10 << 20

// ErrTooLarge is returned for attachments over the size limit.
var ErrTooLarge = errors.New("attachment too large")

const imageSchema = `{"class":"text_page|announcement|meme|other","description":"one or two sentences about what is in the picture","text":"summary of the page text for text_page, full announcement text for announcement, empty otherwise"}`

const transcriptSchema = `{"transcript":"exact transcript of the speech in its original language"}`

type Enricher struct {
	client   llm.MediaClient
	maxBytes int64
}

func NewEnricher(client llm.MediaClient, maxBytes int64) *Enricher {
	if maxBytes <= 0 {
		maxBytes = DefaultMaxBytes
	}
	return &Enricher{client: client, maxBytes: maxBytes}
}

// Key identifies one attachment of one message, so the same file is analyzed once.
func Key(message transport.Message, attachment transport.Attachment) string {
	return fmt.Sprintf("%s\x00%s\x00%s\x00%d", message.ChatID, message.ID, attachment.Path, attachment.Size)
}

// Primary returns the attachment the bot analyzes (the first image or audio).
func Primary(message transport.Message) (transport.Attachment, bool) {
	for _, attachment := range message.Attachments {
		if attachment.Kind == transport.AttachmentImage || attachment.Kind == transport.AttachmentAudio {
			return attachment, true
		}
	}
	return transport.Attachment{}, false
}

// Analyze classifies an image or transcribes audio. On error the returned info has Failed set.
func (e *Enricher) Analyze(ctx context.Context, message transport.Message, attachment transport.Attachment) (transport.MediaInfo, error) {
	info := transport.MediaInfo{Kind: attachment.Kind, Caption: strings.TrimSpace(message.Text)}
	data, err := e.readFile(attachment)
	if err != nil {
		info.Failed = true
		return info, err
	}
	switch attachment.Kind {
	case transport.AttachmentImage:
		analysis, err := e.classifyImage(ctx, info.Caption, attachment, data)
		if err != nil {
			info.Failed = true
			return info, err
		}
		info.Image = &analysis
	case transport.AttachmentAudio:
		transcript, err := e.transcribe(ctx, attachment, data)
		if err != nil {
			info.Failed = true
			return info, err
		}
		info.Transcript = transcript
	default:
		info.Failed = true
		return info, fmt.Errorf("unsupported attachment kind %q", attachment.Kind)
	}
	return info, nil
}

func (e *Enricher) readFile(attachment transport.Attachment) ([]byte, error) {
	stat, err := os.Stat(attachment.Path)
	if err != nil {
		return nil, err
	}
	if stat.Size() > e.maxBytes {
		return nil, fmt.Errorf("%w: %d bytes, limit %d", ErrTooLarge, stat.Size(), e.maxBytes)
	}
	return os.ReadFile(attachment.Path)
}

func (e *Enricher) classifyImage(ctx context.Context, caption string, attachment transport.Attachment, data []byte) (transport.ImageAnalysis, error) {
	mime := attachment.MimeType
	if mime == "" {
		mime = "image/jpeg"
	}
	raw, err := e.client.CompleteJSONWithMedia(ctx, llm.TaskClassifyImage, map[string]any{"caption": caption}, imageSchema, []llm.MediaPart{{
		Kind:     llm.MediaImage,
		MimeType: mime,
		Data:     data,
	}})
	if err != nil {
		return transport.ImageAnalysis{}, err
	}
	var analysis transport.ImageAnalysis
	if err := json.Unmarshal(raw, &analysis); err != nil {
		return transport.ImageAnalysis{}, fmt.Errorf("decode image analysis: %w", err)
	}
	analysis.Class = normalizeClass(analysis.Class)
	analysis.Description = strings.TrimSpace(analysis.Description)
	analysis.Text = strings.TrimSpace(analysis.Text)
	if analysis.Class != transport.ImageClassTextPage && analysis.Class != transport.ImageClassAnnouncement {
		analysis.Text = ""
	}
	return analysis, nil
}

func normalizeClass(class string) string {
	switch class = strings.ToLower(strings.TrimSpace(class)); class {
	case transport.ImageClassTextPage, transport.ImageClassAnnouncement, transport.ImageClassMeme:
		return class
	default:
		return transport.ImageClassOther
	}
}

func (e *Enricher) transcribe(ctx context.Context, attachment transport.Attachment, data []byte) (string, error) {
	raw, err := e.client.CompleteJSONWithMedia(ctx, llm.TaskTranscribeAudio, map[string]any{}, transcriptSchema, []llm.MediaPart{{
		Kind:     llm.MediaAudio,
		MimeType: attachment.MimeType,
		Format:   AudioFormat(attachment),
		Data:     data,
	}})
	if err != nil {
		return "", err
	}
	var out struct {
		Transcript string `json:"transcript"`
	}
	if err := json.Unmarshal(raw, &out); err != nil {
		return "", fmt.Errorf("decode transcript: %w", err)
	}
	transcript := strings.TrimSpace(out.Transcript)
	if transcript == "" {
		return "", errors.New("empty transcript")
	}
	return transcript, nil
}

// AudioFormat maps an attachment to an OpenRouter input_audio format.
func AudioFormat(attachment transport.Attachment) string {
	mime := strings.ToLower(attachment.MimeType)
	switch {
	case strings.Contains(mime, "ogg"), strings.Contains(mime, "opus"):
		return "ogg"
	case strings.Contains(mime, "mpeg"), strings.Contains(mime, "mp3"):
		return "mp3"
	case strings.Contains(mime, "wav"):
		return "wav"
	case strings.Contains(mime, "flac"):
		return "flac"
	case strings.Contains(mime, "aac"):
		return "aac"
	case strings.Contains(mime, "mp4"), strings.Contains(mime, "m4a"):
		return "m4a"
	}
	ext := strings.TrimPrefix(strings.ToLower(filepath.Ext(attachment.FileName)), ".")
	if ext == "" {
		ext = strings.TrimPrefix(strings.ToLower(filepath.Ext(attachment.Path)), ".")
	}
	switch ext {
	case "opus", "oga":
		return "ogg"
	case "":
		return "ogg"
	}
	return ext
}

// Apply returns the message with media info attached and Text rewritten for memory and replies:
// the caption, then a media marker line, then the transcript or image text.
func Apply(message transport.Message, info transport.MediaInfo) transport.Message {
	infoCopy := info
	if info.Image != nil {
		image := *info.Image
		infoCopy.Image = &image
	}
	message.Media = &infoCopy
	message.Text = ComposeText(info)
	return message
}

// ComposeText builds the stored text of a media message.
func ComposeText(info transport.MediaInfo) string {
	lines := []string{}
	if info.Caption != "" {
		lines = append(lines, info.Caption)
	}
	switch info.Kind {
	case transport.AttachmentAudio:
		if info.Transcript != "" {
			lines = append(lines, "[voice] "+info.Transcript)
		} else {
			lines = append(lines, "[voice]")
		}
	case transport.AttachmentImage:
		if info.Image == nil {
			lines = append(lines, "[image]")
			break
		}
		marker := "[image: " + info.Image.Class + "]"
		if info.Image.Description != "" {
			marker += " " + info.Image.Description
		}
		lines = append(lines, marker)
		if info.Image.Text != "" {
			lines = append(lines, info.Image.Text)
		}
	}
	return strings.Join(lines, "\n")
}
