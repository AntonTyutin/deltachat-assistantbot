package deltachat

import (
	"errors"
	"fmt"
	"reflect"
	"testing"

	"github.com/AntonTyutin/assistantbot-core/transport"
	chatmail "github.com/chatmail/rpc-client-go/v2/deltachat"
)

func TestSoleAccountID(t *testing.T) {
	id, err := soleAccountIDFromIDs([]uint32{3})
	if err != nil {
		t.Fatal(err)
	}
	if id != 3 {
		t.Fatalf("expected account 3, got %d", id)
	}
}

func TestSoleAccountIDMissing(t *testing.T) {
	_, err := soleAccountIDFromIDs(nil)
	if err == nil {
		t.Fatal("expected error for missing account")
	}
}

func TestSoleAccountIDMultiple(t *testing.T) {
	_, err := soleAccountIDFromIDs([]uint32{1, 2})
	if err == nil {
		t.Fatal("expected error for multiple accounts")
	}
}

func soleAccountIDFromIDs(ids []uint32) (uint32, error) {
	switch len(ids) {
	case 0:
		return 0, fmt.Errorf("no DeltaChat account; run `assistantbot setup-account`")
	case 1:
		return ids[0], nil
	default:
		return 0, fmt.Errorf("multiple DeltaChat accounts found; only one account per bot instance is supported")
	}
}

func TestRecoverRPCPanicConvertsPanicToError(t *testing.T) {
	err := callWithRecoveredRPCPanic()
	if err == nil {
		t.Fatal("expected recovered panic error")
	}
	if err.Error() != "deltachat rpc client panic: boom" {
		t.Fatalf("unexpected error: %v", err)
	}
}

func TestLatestLocationsByContactAllContactsUseLatestPerContact(t *testing.T) {
	locations := latestLocationsByContact([]chatmail.Location{
		{ContactId: 10, MsgId: 101, Latitude: 1, Longitude: 1, Timestamp: 1000},
		{ContactId: 10, MsgId: 102, Latitude: 2, Longitude: 2, Timestamp: 2000},
		{ContactId: 11, MsgId: 201, Latitude: 3, Longitude: 3, Timestamp: 1500},
		{ContactId: 11, MsgId: 202, Latitude: 4, Longitude: 4, Timestamp: 1200},
		{ContactId: 0, MsgId: 999, Latitude: 5, Longitude: 5, Timestamp: 5000},
	}, nil)
	if len(locations) != 2 {
		t.Fatalf("expected 2 locations, got %d", len(locations))
	}
	byContact := map[uint32]chatmail.Location{}
	for _, location := range locations {
		byContact[location.ContactId] = location
	}
	if byContact[10].MsgId != 102 {
		t.Fatalf("expected latest msg for contact 10, got %d", byContact[10].MsgId)
	}
	if byContact[11].MsgId != 201 {
		t.Fatalf("expected latest msg for contact 11, got %d", byContact[11].MsgId)
	}
}

func TestLatestLocationsByContactSingleContact(t *testing.T) {
	contactID := uint32(10)
	locations := latestLocationsByContact([]chatmail.Location{
		{ContactId: 10, MsgId: 101, Latitude: 1, Longitude: 1, Timestamp: 1000},
		{ContactId: 10, MsgId: 102, Latitude: 2, Longitude: 2, Timestamp: 2000},
		{ContactId: 11, MsgId: 201, Latitude: 3, Longitude: 3, Timestamp: 3000},
	}, &contactID)
	if len(locations) != 1 {
		t.Fatalf("expected 1 location, got %d", len(locations))
	}
	if locations[0].ContactId != 10 || locations[0].MsgId != 102 {
		t.Fatalf("unexpected selected location: %+v", locations[0])
	}
}

func callWithRecoveredRPCPanic() (err error) {
	defer recoverRPCPanic(&err)
	panic("boom")
}

func TestRPCClientUnsupportedActions(t *testing.T) {
	client := NewRPCClient("deltachat-rpc-server", "/tmp/accounts")

	testCases := []struct {
		name string
		err  error
	}{
		{
			name: "edit",
			err:  client.EditMessage(t.Context(), transport.MessageEdit{}),
		},
		{
			name: "delete",
			err:  client.DeleteMessage(t.Context(), "chat", "message"),
		},
		{
			name: "react",
			err:  client.React(t.Context(), transport.MessageReaction{}),
		},
		{
			name: "typing",
			err:  client.SetTyping(t.Context(), transport.TypingState{}),
		},
	}

	for _, tc := range testCases {
		if tc.err == nil {
			t.Fatalf("%s: expected unsupported error", tc.name)
		}
		if !isUnsupportedCapability(tc.err) {
			t.Fatalf("%s: expected unsupported capability error, got %v", tc.name, tc.err)
		}
	}
}

func TestRPCClientSendMediaRequiresRunningClient(t *testing.T) {
	client := NewRPCClient("", t.TempDir())
	_, err := client.SendMedia(t.Context(), transport.MediaMessage{ChatID: "1", MediaPath: "/tmp/a.png", MediaType: transport.MediaTypeImage})
	if err == nil || isUnsupportedCapability(err) {
		t.Fatalf("expected not running error, got %v", err)
	}
}

func isUnsupportedCapability(err error) bool {
	return errors.Is(err, transport.ErrUnsupportedCapability)
}

func TestConvertAttachments(t *testing.T) {
	file := "/data/blobs/voice.ogg"
	mime := "audio/ogg"
	cases := []struct {
		name string
		msg  chatmail.Message
		want []transport.Attachment
	}{
		{"voice", chatmail.Message{ViewType: chatmail.ViewtypeVoice, File: &file, FileMime: &mime, FileBytes: 42, DownloadState: chatmail.DownloadStateDone},
			[]transport.Attachment{{Kind: transport.AttachmentAudio, Path: file, MimeType: mime, Size: 42}}},
		{"image", chatmail.Message{ViewType: chatmail.ViewtypeImage, File: &file, DownloadState: chatmail.DownloadStateDone},
			[]transport.Attachment{{Kind: transport.AttachmentImage, Path: file}}},
		{"not downloaded", chatmail.Message{ViewType: chatmail.ViewtypeVoice, File: &file, DownloadState: chatmail.DownloadStateAvailable}, nil},
		{"gif", chatmail.Message{ViewType: chatmail.ViewtypeGif, File: &file, DownloadState: chatmail.DownloadStateDone}, nil},
		{"text", chatmail.Message{ViewType: chatmail.ViewtypeText}, nil},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := convertAttachments(tc.msg)
			if !reflect.DeepEqual(got, tc.want) {
				t.Fatalf("got %+v, want %+v", got, tc.want)
			}
		})
	}
}

func TestMediaViewtype(t *testing.T) {
	for mediaType, want := range map[string]chatmail.Viewtype{
		transport.MediaTypeImage: chatmail.ViewtypeImage,
		transport.MediaTypeGif:   chatmail.ViewtypeGif,
		transport.MediaTypeAudio: chatmail.ViewtypeAudio,
		transport.MediaTypeVoice: chatmail.ViewtypeVoice,
		"":                       chatmail.ViewtypeFile,
	} {
		got, err := mediaViewtype(mediaType)
		if err != nil || got != want {
			t.Errorf("mediaViewtype(%q) = %q, %v; want %q", mediaType, got, err, want)
		}
	}
	if _, err := mediaViewtype("video"); err == nil {
		t.Error("expected error for unsupported media type")
	}
}

func TestChatTypeName(t *testing.T) {
	for chatType, want := range map[chatmail.ChatType]string{
		chatmail.ChatTypeSingle:       "direct",
		chatmail.ChatTypeGroup:        "group",
		chatmail.ChatTypeMailinglist:  "mailinglist",
		chatmail.ChatTypeOutBroadcast: "broadcast",
	} {
		if got := chatTypeName(chatType); got != want {
			t.Errorf("chatTypeName(%q) = %q, want %q", chatType, got, want)
		}
	}
}
