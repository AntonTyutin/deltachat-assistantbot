package deltachat

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/AntonTyutin/assistantbot-core/transport"
	chatmail "github.com/chatmail/rpc-client-go/v2/deltachat"
)

type RPCClient struct {
	accountsPath string
	serverCmd    string
	rpc          *chatmail.Rpc
	accountID    uint32
}

func NewRPCClient(serverCmd, accountsPath string) *RPCClient {
	return &RPCClient{
		serverCmd:    serverCmd,
		accountsPath: accountsPath,
	}
}

// ConfiguredAccountAddr returns the configured e-mail address of the sole account
// in accountsPath. It opens a short-lived RPC session (same as CLI helpers).
func (c *RPCClient) ConfiguredAccountAddr(ctx context.Context) (string, error) {
	rpc, transport, err := openRPC(ctx, c.accountsPath, c.serverCmd)
	if err != nil {
		return "", err
	}
	defer transport.Close()

	accountID, err := soleAccountID(rpc)
	if err != nil {
		return "", err
	}
	return configuredAccountAddr(rpc, accountID)
}

func (c *RPCClient) Run(ctx context.Context, handlers EventHandlers) error {
	rpc, transport, err := openRPC(ctx, c.accountsPath, c.serverCmd)
	if err != nil {
		return err
	}
	defer transport.Close()

	accountID, err := soleAccountID(rpc)
	if err != nil {
		return err
	}

	c.rpc = rpc
	c.accountID = accountID

	bot := chatmail.NewBot(rpc)
	handlerErr := make(chan error, 1)
	runErr := make(chan error, 1)

	bot.OnNewMsg(func(bot *chatmail.Bot, accID uint32, msgID uint32) {
		c.handleMessageEvent(ctx, bot, handlerErr, handlers.OnNewMessage, accID, msgID)
	})
	bot.On(&chatmail.EventTypeMsgsChanged{}, func(bot *chatmail.Bot, accID uint32, event chatmail.EventType) {
		changed, ok := event.(*chatmail.EventTypeMsgsChanged)
		if !ok || changed.MsgId == 0 {
			return
		}
		c.handleMessageEvent(ctx, bot, handlerErr, handlers.OnMessageUpdated, accID, changed.MsgId)
	})
	bot.On(&chatmail.EventTypeMsgDeleted{}, func(bot *chatmail.Bot, accID uint32, event chatmail.EventType) {
		deleted, ok := event.(*chatmail.EventTypeMsgDeleted)
		if !ok {
			return
		}
		if handlers.OnMessageDeleted == nil {
			return
		}
		chatID := strconv.FormatUint(uint64(deleted.ChatId), 10)
		messageID := strconv.FormatUint(uint64(deleted.MsgId), 10)
		if err := handlers.OnMessageDeleted(ctx, chatID, messageID); err != nil {
			reportHandlerError(bot, handlerErr, err)
		}
	})
	bot.On(&chatmail.EventTypeLocationChanged{}, func(bot *chatmail.Bot, accID uint32, event chatmail.EventType) {
		changed, ok := event.(*chatmail.EventTypeLocationChanged)
		if !ok {
			return
		}
		c.handleLocationChangedEvent(ctx, bot, handlerErr, handlers.OnLocationUpdated, accID, changed.ContactId)
	})

	go func() {
		runErr <- bot.Run()
	}()

	select {
	case <-ctx.Done():
		bot.Stop()
		return ctx.Err()
	case err := <-handlerErr:
		bot.Stop()
		return err
	case err := <-runErr:
		return err
	}
}

func (c *RPCClient) handleMessageEvent(ctx context.Context, bot *chatmail.Bot, handlerErr chan<- error, handler func(context.Context, Message) error, accID uint32, msgID uint32) {
	if handler == nil {
		return
	}
	message, err := c.loadMessage(accID, msgID)
	if err != nil {
		fmt.Fprintf(os.Stderr, "skip deltachat message event: account_id=%d msg_id=%d error=%v\n", accID, msgID, err)
		return
	}
	if message.SenderID == "" {
		return
	}
	if err := handler(ctx, message); err != nil {
		reportHandlerError(bot, handlerErr, err)
	}
}

func (c *RPCClient) handleLocationChangedEvent(ctx context.Context, bot *chatmail.Bot, handlerErr chan<- error, handler LocationUpdatedHandler, accID uint32, contactID *uint32) {
	if handler == nil {
		return
	}
	locations, err := c.rpc.GetLocations(accID, nil, contactID, 0, 0)
	if err != nil {
		fmt.Fprintf(os.Stderr, "skip deltachat location changed event: account_id=%d error=%v\n", accID, err)
		return
	}
	for _, location := range latestLocationsByContact(locations, contactID) {
		lat := location.Latitude
		lon := location.Longitude
		participantID := strconv.FormatUint(uint64(location.ContactId), 10)
		if err := handler(ctx, participantID, lat, lon); err != nil {
			reportHandlerError(bot, handlerErr, err)
			return
		}
	}
}

func latestLocationsByContact(locations []chatmail.Location, contactID *uint32) []chatmail.Location {
	if contactID != nil {
		var (
			best      chatmail.Location
			found     bool
			bestStamp int64
		)
		for _, location := range locations {
			if location.ContactId != *contactID {
				continue
			}
			if !found || location.Timestamp > bestStamp {
				best = location
				bestStamp = location.Timestamp
				found = true
			}
		}
		if !found {
			return nil
		}
		return []chatmail.Location{best}
	}

	bestByContact := map[uint32]chatmail.Location{}
	for _, location := range locations {
		if location.ContactId == 0 {
			continue
		}
		best, ok := bestByContact[location.ContactId]
		if !ok || location.Timestamp > best.Timestamp {
			bestByContact[location.ContactId] = location
		}
	}
	result := make([]chatmail.Location, 0, len(bestByContact))
	for _, location := range bestByContact {
		result = append(result, location)
	}
	return result
}

func reportHandlerError(bot *chatmail.Bot, handlerErr chan<- error, err error) {
	select {
	case handlerErr <- err:
		bot.Stop()
	default:
	}
}

func (c *RPCClient) SendText(ctx context.Context, message OutboundMessage) (string, error) {
	if c.rpc == nil {
		return "", fmt.Errorf("deltachat client is not running")
	}
	chatID, err := parseUint32(message.ChatID)
	if err != nil {
		return "", err
	}
	text := message.Text
	data := chatmail.MessageData{Text: &text}
	if message.ReplyToID != "" {
		replyToID, err := parseUint32(message.ReplyToID)
		if err != nil {
			return "", err
		}
		data.QuotedMessageId = &replyToID
	}
	messageID, err := c.rpc.SendMsg(c.accountID, chatID, data)
	if err != nil {
		return "", err
	}
	return strconv.FormatUint(uint64(messageID), 10), nil
}

func (c *RPCClient) EditMessage(context.Context, MessageEdit) error {
	return transport.UnsupportedCapabilityError{
		Capability: transport.CapabilityEditMessage,
		Transport:  "deltachat",
	}
}

func (c *RPCClient) DeleteMessage(context.Context, string, string) error {
	return transport.UnsupportedCapabilityError{
		Capability: transport.CapabilityDeleteMessage,
		Transport:  "deltachat",
	}
}

func (c *RPCClient) React(context.Context, MessageReaction) error {
	return transport.UnsupportedCapabilityError{
		Capability: transport.CapabilityReact,
		Transport:  "deltachat",
	}
}

func (c *RPCClient) SetTyping(context.Context, TypingState) error {
	return transport.UnsupportedCapabilityError{
		Capability: transport.CapabilityTyping,
		Transport:  "deltachat",
	}
}

// SendMedia sends a local file with an optional caption. Core copies a file from outside
// its blob dir into the blob dir, so the caller may remove MediaPath after the call.
func (c *RPCClient) SendMedia(ctx context.Context, media MediaMessage) (string, error) {
	if c.rpc == nil {
		return "", fmt.Errorf("deltachat client is not running")
	}
	if media.MediaPath == "" {
		return "", fmt.Errorf("deltachat send media: only local files are supported")
	}
	chatID, err := parseUint32(media.ChatID)
	if err != nil {
		return "", err
	}
	viewtype, err := mediaViewtype(media.MediaType)
	if err != nil {
		return "", err
	}
	file := media.MediaPath
	data := chatmail.MessageData{File: &file, Viewtype: &viewtype}
	if media.Caption != "" {
		caption := media.Caption
		data.Text = &caption
	}
	if media.FileName != "" {
		name := media.FileName
		data.Filename = &name
	}
	if media.ReplyToID != "" {
		replyToID, err := parseUint32(media.ReplyToID)
		if err != nil {
			return "", err
		}
		data.QuotedMessageId = &replyToID
	}
	messageID, err := c.rpc.SendMsg(c.accountID, chatID, data)
	if err != nil {
		return "", err
	}
	return strconv.FormatUint(uint64(messageID), 10), nil
}

func mediaViewtype(mediaType string) (chatmail.Viewtype, error) {
	switch mediaType {
	case transport.MediaTypeImage:
		return chatmail.ViewtypeImage, nil
	case transport.MediaTypeGif:
		return chatmail.ViewtypeGif, nil
	case transport.MediaTypeAudio:
		return chatmail.ViewtypeAudio, nil
	case transport.MediaTypeVoice:
		return chatmail.ViewtypeVoice, nil
	case "":
		return chatmail.ViewtypeFile, nil
	default:
		return "", fmt.Errorf("deltachat send media: unsupported media type %q", mediaType)
	}
}

// ChatInfo is one entry of the bot's chat list.
type ChatInfo struct {
	ID       uint32 `json:"id"`
	Type     string `json:"type"`
	Name     string `json:"name"`
	Archived bool   `json:"archived,omitempty"`
}

// chatlistArchivedOnly is DC_GCL_ARCHIVED_ONLY.
const chatlistArchivedOnly uint32 = 0x01

// ListChats returns the chats of the running bot account, archived ones included.
func (c *RPCClient) ListChats(ctx context.Context) (chats []ChatInfo, err error) {
	if c.rpc == nil {
		return nil, fmt.Errorf("deltachat client is not running")
	}
	defer recoverRPCPanic(&err)

	active, err := c.rpc.GetChatlistEntries(c.accountID, nil, nil, nil)
	if err != nil {
		return nil, err
	}
	archivedFlag := chatlistArchivedOnly
	archived, err := c.rpc.GetChatlistEntries(c.accountID, &archivedFlag, nil, nil)
	if err != nil {
		return nil, err
	}
	for _, id := range append(active, archived...) {
		if id <= chatIDLastSpecial {
			continue
		}
		chat, err := c.rpc.GetBasicChatInfo(c.accountID, id)
		if err != nil {
			return nil, err
		}
		chats = append(chats, ChatInfo{ID: id, Type: chatTypeName(chat.ChatType), Name: chat.Name, Archived: chat.Archived})
	}
	return chats, nil
}

// chatIDLastSpecial is DC_CHAT_ID_LAST_SPECIAL; lower ids are placeholders such as the archive link.
const chatIDLastSpecial uint32 = 9

func chatTypeName(chatType chatmail.ChatType) string {
	switch chatType {
	case chatmail.ChatTypeSingle:
		return "direct"
	case chatmail.ChatTypeGroup:
		return "group"
	case chatmail.ChatTypeMailinglist:
		return "mailinglist"
	case chatmail.ChatTypeOutBroadcast, chatmail.ChatTypeInBroadcast:
		return "broadcast"
	default:
		return strings.ToLower(string(chatType))
	}
}

// rpcMessagePayload loads get_message JSON without chatmail.Message's custom
// UnmarshalJSON, which panics when "quote" is set (rpc-client-go v2.49.0 bug).
type rpcMessagePayload struct {
	ChatId            uint32                 `json:"chatId"`
	FromId            uint32                 `json:"fromId"`
	Id                uint32                 `json:"id"`
	ParentId          *uint32                `json:"parentId,omitempty"`
	Sender            chatmail.Contact       `json:"sender"`
	Text              string                 `json:"text"`
	Timestamp         int64                  `json:"timestamp"`
	ReceivedTimestamp int64                  `json:"receivedTimestamp"`
	State             uint32                 `json:"state"`
	ViewType          chatmail.Viewtype      `json:"viewType"`
	File              *string                `json:"file,omitempty"`
	FileBytes         uint64                 `json:"fileBytes"`
	FileMime          *string                `json:"fileMime,omitempty"`
	FileName          *string                `json:"fileName,omitempty"`
	DownloadState     chatmail.DownloadState `json:"downloadState"`
}

func (c *RPCClient) loadMessage(accountID uint32, msgID uint32) (message Message, err error) {
	defer recoverRPCPanic(&err)

	var payload rpcMessagePayload
	if err := c.rpc.Transport.CallResult(c.rpc.Context, &payload, "get_message", accountID, msgID); err != nil {
		return Message{}, err
	}
	if payload.FromId <= chatmail.ContactLastSpecial {
		return Message{}, nil
	}
	chat, err := c.rpc.GetBasicChatInfo(accountID, payload.ChatId)
	if err != nil {
		return Message{}, err
	}
	msg := chatmail.Message{
		Id:                payload.Id,
		ChatId:            payload.ChatId,
		FromId:            payload.FromId,
		ParentId:          payload.ParentId,
		Sender:            payload.Sender,
		Text:              payload.Text,
		Timestamp:         payload.Timestamp,
		ReceivedTimestamp: payload.ReceivedTimestamp,
		State:             payload.State,
		ViewType:          payload.ViewType,
		File:              payload.File,
		FileBytes:         payload.FileBytes,
		FileMime:          payload.FileMime,
		FileName:          payload.FileName,
		DownloadState:     payload.DownloadState,
	}
	return convertMessage(msg, chat), nil
}

func recoverRPCPanic(err *error) {
	if recovered := recover(); recovered != nil {
		*err = fmt.Errorf("deltachat rpc client panic: %v", recovered)
	}
}

func SetupAccount(ctx context.Context, serverCmd, accountsPath, setupQR string) (string, error) {
	rpc, transport, err := openRPC(ctx, accountsPath, serverCmd)
	if err != nil {
		return "", err
	}
	defer transport.Close()

	accountID, err := firstOrCreateAccount(rpc)
	if err != nil {
		return "", err
	}

	configured, err := rpc.IsConfigured(accountID)
	if err != nil {
		return "", err
	}
	if !configured {
		botFlag := "1"
		if err := rpc.SetConfig(accountID, "bot", &botFlag); err != nil {
			return "", err
		}
		if err := rpc.AddTransportFromQr(accountID, setupQR); err != nil {
			return "", err
		}
	}

	return configuredAccountAddr(rpc, accountID)
}

func InviteLink(ctx context.Context, serverCmd, accountsPath string) (string, error) {
	rpc, transport, err := openRPC(ctx, accountsPath, serverCmd)
	if err != nil {
		return "", err
	}
	defer transport.Close()

	accountID, err := soleAccountID(rpc)
	if err != nil {
		return "", err
	}
	if err := ensureAccountConfigured(rpc, accountID); err != nil {
		return "", err
	}
	return rpc.GetChatSecurejoinQrCode(accountID, nil)
}

type BotProfileUpdate struct {
	Name      string
	Bio       string
	PhotoPath string
}

func UpdateBotProfile(ctx context.Context, serverCmd, accountsPath string, update BotProfileUpdate) error {
	rpc, transport, err := openRPC(ctx, accountsPath, serverCmd)
	if err != nil {
		return err
	}
	defer transport.Close()

	accountID, err := soleAccountID(rpc)
	if err != nil {
		return err
	}

	if strings.TrimSpace(update.Name) != "" {
		name := update.Name
		if err := rpc.SetConfig(accountID, "displayname", &name); err != nil {
			return fmt.Errorf("set display name: %w", err)
		}
	}
	if strings.TrimSpace(update.Bio) != "" {
		bio := update.Bio
		if err := rpc.SetConfig(accountID, "selfstatus", &bio); err != nil {
			return fmt.Errorf("set bio: %w", err)
		}
	}
	if strings.TrimSpace(update.PhotoPath) != "" {
		absPhotoPath, err := filepath.Abs(update.PhotoPath)
		if err != nil {
			return fmt.Errorf("resolve photo path: %w", err)
		}
		photo := absPhotoPath
		if err := rpc.SetConfig(accountID, "selfavatar", &photo); err != nil {
			return fmt.Errorf("set photo: %w", err)
		}
	}
	return nil
}

func openRPC(ctx context.Context, accountsPath, serverCmd string) (*chatmail.Rpc, *chatmail.IOTransport, error) {
	if err := validateAccountsDir(accountsPath); err != nil {
		return nil, nil, err
	}

	trans := chatmail.NewIOTransport()
	if serverCmd != "" {
		trans.Cmd = serverCmd
	}
	trans.AccountsDir = accountsPath
	trans.Stderr = rpcServerStderr()
	if err := trans.Open(); err != nil {
		return nil, nil, mapOpenRPCError(err, accountsPath)
	}
	return &chatmail.Rpc{Context: ctx, Transport: trans}, trans, nil
}

func ensureAccountConfigured(rpc *chatmail.Rpc, accountID uint32) error {
	configured, err := rpc.IsConfigured(accountID)
	if err != nil {
		return err
	}
	if !configured {
		return fmt.Errorf("DeltaChat account is not configured; run `assistantbot setup-account --qr-data=...`")
	}
	return nil
}

func mapOpenRPCError(err error, accountsPath string) error {
	if errors.Is(err, context.Canceled) {
		return fmt.Errorf("deltachat RPC server stopped unexpectedly; check %s is writable and the account is configured", accountsPath)
	}
	return err
}

func firstOrCreateAccount(rpc *chatmail.Rpc) (uint32, error) {
	ids, err := rpc.GetAllAccountIds()
	if err != nil {
		return 0, err
	}
	if len(ids) > 1 {
		return 0, fmt.Errorf("multiple DeltaChat accounts found; only one account per bot instance is supported")
	}
	if len(ids) == 1 {
		return ids[0], nil
	}
	return rpc.AddAccount()
}

func soleAccountID(rpc *chatmail.Rpc) (uint32, error) {
	ids, err := rpc.GetAllAccountIds()
	if err != nil {
		return 0, err
	}
	switch len(ids) {
	case 0:
		return 0, fmt.Errorf("no DeltaChat account; run `assistantbot setup-account`")
	case 1:
		return ids[0], nil
	default:
		return 0, fmt.Errorf("multiple DeltaChat accounts found; only one account per bot instance is supported")
	}
}

func configuredAccountAddr(rpc *chatmail.Rpc, accountID uint32) (string, error) {
	account, err := rpc.GetAccountInfo(accountID)
	if err != nil {
		return "", err
	}
	configured, ok := account.(*chatmail.AccountConfigured)
	if !ok || configured.Addr == nil || strings.TrimSpace(*configured.Addr) == "" {
		return "", fmt.Errorf("configured DeltaChat account %d has no address", accountID)
	}
	return *configured.Addr, nil
}

func convertMessage(msg chatmail.Message, chat chatmail.BasicChat) Message {
	replyToID := ""
	if msg.ParentId != nil {
		replyToID = strconv.FormatUint(uint64(*msg.ParentId), 10)
	}
	sentAt := time.Unix(msg.Timestamp, 0)
	if msg.Timestamp == 0 {
		sentAt = time.Unix(msg.ReceivedTimestamp, 0)
	}
	return Message{
		ID:          strconv.FormatUint(uint64(msg.Id), 10),
		ChatID:      strconv.FormatUint(uint64(msg.ChatId), 10),
		SenderID:    strconv.FormatUint(uint64(msg.FromId), 10),
		Sender:      contactName(msg.Sender),
		Text:        msg.Text,
		IsGroup:     chat.ChatType == chatmail.ChatTypeGroup || chat.ChatType == chatmail.ChatTypeMailinglist,
		IsFromSelf:  msg.FromId == chatmail.ContactSelf || msg.State >= chatmail.MsgStateOutPreparing,
		ReplyToID:   replyToID,
		SentAt:      sentAt,
		Attachments: convertAttachments(msg),
	}
}

// convertAttachments maps a downloaded image or audio file to a transport attachment.
// Messages still waiting for download-on-demand have no usable file yet; a later
// MsgsChanged event delivers them again once downloaded.
func convertAttachments(msg chatmail.Message) []transport.Attachment {
	if msg.File == nil || strings.TrimSpace(*msg.File) == "" {
		return nil
	}
	if msg.DownloadState != "" && msg.DownloadState != chatmail.DownloadStateDone {
		return nil
	}
	var kind transport.AttachmentKind
	switch msg.ViewType {
	case chatmail.ViewtypeImage, chatmail.ViewtypeSticker:
		kind = transport.AttachmentImage
	case chatmail.ViewtypeVoice, chatmail.ViewtypeAudio:
		kind = transport.AttachmentAudio
	default:
		return nil
	}
	return []transport.Attachment{{
		Kind:     kind,
		Path:     *msg.File,
		MimeType: derefString(msg.FileMime),
		FileName: derefString(msg.FileName),
		Size:     int64(msg.FileBytes),
	}}
}

func derefString(value *string) string {
	if value == nil {
		return ""
	}
	return *value
}

func contactName(contact chatmail.Contact) string {
	if contact.Name != "" {
		return contact.Name
	}
	if contact.DisplayName != "" {
		return contact.DisplayName
	}
	return contact.NameAndAddr
}

func parseUint32(value string) (uint32, error) {
	parsed, err := strconv.ParseUint(value, 10, 32)
	if err != nil {
		return 0, fmt.Errorf("invalid DeltaChat numeric id %q: %w", value, err)
	}
	return uint32(parsed), nil
}
