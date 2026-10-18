package notify

import (
	"bytes"
	"net/http"

	"github.com/AntonTyutin/assistantbot-core/transport"
)

// sniffLen is how many leading bytes detectMedia looks at.
const sniffLen = 512

// mediaType is an allowed attachment type detected from the file content.
type mediaType struct {
	Kind     transport.AttachmentKind
	MimeType string
	Ext      string
}

// detectMedia detects an allowed image or audio type from the leading bytes of a file.
// The client-supplied content type is never trusted.
func detectMedia(head []byte) (mediaType, bool) {
	switch http.DetectContentType(head) {
	case "image/jpeg":
		return mediaType{transport.AttachmentImage, "image/jpeg", ".jpg"}, true
	case "image/png":
		return mediaType{transport.AttachmentImage, "image/png", ".png"}, true
	case "image/gif":
		return mediaType{transport.AttachmentImage, "image/gif", ".gif"}, true
	case "image/webp":
		return mediaType{transport.AttachmentImage, "image/webp", ".webp"}, true
	case "audio/mpeg":
		return mediaType{transport.AttachmentAudio, "audio/mpeg", ".mp3"}, true
	case "audio/wave":
		return mediaType{transport.AttachmentAudio, "audio/wav", ".wav"}, true
	case "application/ogg":
		// Ogg can hold video too; accept only Opus and Vorbis audio.
		if bytes.Contains(head, []byte("OpusHead")) {
			return mediaType{transport.AttachmentAudio, "audio/ogg", ".ogg"}, true
		}
		if bytes.Contains(head, []byte("\x01vorbis")) {
			return mediaType{transport.AttachmentAudio, "audio/ogg", ".ogg"}, true
		}
		return mediaType{}, false
	}
	if isM4A(head) {
		return mediaType{transport.AttachmentAudio, "audio/mp4", ".m4a"}, true
	}
	if len(head) >= 2 && head[0] == 0xFF && head[1]&0xE0 == 0xE0 {
		switch head[1] & 0x06 {
		case 0x00:
			// ADTS AAC: MPEG sync word with layer bits 00.
			return mediaType{transport.AttachmentAudio, "audio/aac", ".aac"}, true
		case 0x02:
			// MPEG audio layer III without an ID3 tag.
			return mediaType{transport.AttachmentAudio, "audio/mpeg", ".mp3"}, true
		}
	}
	return mediaType{}, false
}

// isM4A reports an MP4 container whose brands mark it as audio (M4A / M4B).
// Other MP4 brands are video and are rejected.
func isM4A(head []byte) bool {
	if len(head) < 12 || string(head[4:8]) != "ftyp" {
		return false
	}
	boxSize := int(head[0])<<24 | int(head[1])<<16 | int(head[2])<<8 | int(head[3])
	if boxSize < 16 || boxSize > len(head) {
		boxSize = len(head)
	}
	isAudioBrand := func(brand []byte) bool {
		return string(brand) == "M4A " || string(brand) == "M4B "
	}
	if isAudioBrand(head[8:12]) {
		return true
	}
	// Compatible brands start after the major brand and the minor version.
	for i := 16; i+4 <= boxSize; i += 4 {
		if isAudioBrand(head[i : i+4]) {
			return true
		}
	}
	return false
}
