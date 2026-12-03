package main

import (
	"context"
	"errors"
	"fmt"
	"time"

	"go.mau.fi/whatsmeow"
	"go.mau.fi/whatsmeow/proto/waE2E"
	"go.mau.fi/whatsmeow/proto/waMmsRetry"
	"go.mau.fi/whatsmeow/types"
	"go.mau.fi/whatsmeow/types/events"
)

// WhatsApp's CDN drops media after some weeks (403/404/410). The phone usually still has the
// file, and on request re-uploads it and answers with a fresh direct path. This is what WhatsApp
// clients do when you tap an old attachment. The request (a "media retry receipt") goes only to
// our own phone; nothing is sent to anyone else.

// mediaRetryTimeout bounds the wait for each request. The phone answers in a few seconds when
// it is online; it doesn't answer at all when it can't match the address, so the next form is
// tried after this.
const mediaRetryTimeout = 30 * time.Second

// mediaGone reports whether a download failed because the CDN no longer has the file.
func mediaGone(err error) bool {
	return errors.Is(err, whatsmeow.ErrMediaDownloadFailedWith403) ||
		errors.Is(err, whatsmeow.ErrMediaDownloadFailedWith404) ||
		errors.Is(err, whatsmeow.ErrMediaDownloadFailedWith410)
}

// downloadablePart returns the attachment inside msg and a setter for its direct path.
func downloadablePart(msg *waE2E.Message) (whatsmeow.DownloadableMessage, func(string)) {
	switch {
	case msg.GetImageMessage() != nil:
		x := msg.GetImageMessage()
		return x, func(p string) { x.DirectPath = &p }
	case msg.GetVideoMessage() != nil:
		x := msg.GetVideoMessage()
		return x, func(p string) { x.DirectPath = &p }
	case msg.GetPtvMessage() != nil: // video notes: a VideoMessage under another field
		x := msg.GetPtvMessage()
		return x, func(p string) { x.DirectPath = &p }
	case msg.GetAudioMessage() != nil:
		x := msg.GetAudioMessage()
		return x, func(p string) { x.DirectPath = &p }
	case msg.GetDocumentMessage() != nil:
		x := msg.GetDocumentMessage()
		return x, func(p string) { x.DirectPath = &p }
	case msg.GetStickerMessage() != nil:
		x := msg.GetStickerMessage()
		return x, func(p string) { x.DirectPath = &p }
	}
	return nil, nil
}

// waitMediaRetry registers interest in the phone's answer for a message id.
func (w *WA) waitMediaRetry(id types.MessageID) (<-chan *events.MediaRetry, func()) {
	ch := make(chan *events.MediaRetry, 1)
	w.retryMu.Lock()
	if w.retries == nil {
		w.retries = map[types.MessageID]chan *events.MediaRetry{}
	}
	w.retries[id] = ch
	w.retryMu.Unlock()
	return ch, func() {
		w.retryMu.Lock()
		if w.retries[id] == ch {
			delete(w.retries, id)
		}
		w.retryMu.Unlock()
	}
}

func (w *WA) handleMediaRetry(evt *events.MediaRetry) {
	w.retryMu.Lock()
	ch := w.retries[evt.MessageID]
	w.retryMu.Unlock()
	if ch != nil {
		select {
		case ch <- evt:
		default:
		}
	}
}

// retryMediaFromPhone asks the phone to re-upload the attachment of m and returns the new direct
// path. The phone matches the request against its own copy of the message, which may be keyed by
// phone number or by LID, so both forms are tried when the first is not found or not answered.
func (w *WA) retryMediaFromPhone(ctx context.Context, m *MessageRow, mediaKey []byte) (string, error) {
	chat, err := types.ParseJID(m.ChatJID)
	if err != nil {
		return "", err
	}
	sender, _ := types.ParseJID(m.SenderJID)
	isGroup := chat.Server == types.GroupServer

	var lastErr error
	for _, info := range w.retryAddresses(ctx, chat, sender, isGroup, m) {
		path, err := w.sendMediaRetry(ctx, info, mediaKey)
		if err == nil {
			return path, nil
		}
		lastErr = err
		if !errors.Is(err, errRetryNotFound) && !errors.Is(err, errRetryNoAnswer) {
			break
		}
	}
	return "", lastErr
}

var (
	errRetryNotFound = errors.New("the phone doesn't have this message or its media any more")
	errRetryNoAnswer = fmt.Errorf("the phone didn't answer within %s (is it online? it may also no longer have the message)", mediaRetryTimeout)
)

// retryAddresses lists the ways to address the message: as archived first, then with the LID
// forms of the DM chat or group sender when they are known.
func (w *WA) retryAddresses(ctx context.Context, chat, sender types.JID, isGroup bool, m *MessageRow) []*types.MessageInfo {
	mk := func(c, s types.JID) *types.MessageInfo {
		return &types.MessageInfo{ID: m.ID, MessageSource: types.MessageSource{Chat: c, Sender: s, IsFromMe: m.FromMe, IsGroup: isGroup}}
	}
	out := []*types.MessageInfo{mk(chat, sender)}
	lids := w.Client().Store.LIDs
	if lids == nil {
		return out
	}
	switch {
	case !isGroup && chat.Server == types.DefaultUserServer:
		if lid, err := lids.GetLIDForPN(ctx, chat); err == nil && !lid.IsEmpty() {
			out = append(out, mk(lid, sender))
		}
	case isGroup && sender.Server == types.DefaultUserServer:
		if lid, err := lids.GetLIDForPN(ctx, sender); err == nil && !lid.IsEmpty() {
			out = append(out, mk(chat, lid))
		}
	}
	return out
}

func (w *WA) sendMediaRetry(ctx context.Context, info *types.MessageInfo, mediaKey []byte) (string, error) {
	answer, done := w.waitMediaRetry(info.ID)
	defer done()
	if err := w.Client().SendMediaRetryReceipt(ctx, info, mediaKey); err != nil {
		return "", fmt.Errorf("ask phone to re-upload: %w", err)
	}
	timer := time.NewTimer(mediaRetryTimeout)
	defer timer.Stop()
	var evt *events.MediaRetry
	select {
	case evt = <-answer:
	case <-timer.C:
		return "", errRetryNoAnswer
	case <-ctx.Done():
		return "", ctx.Err()
	}
	notif, err := whatsmeow.DecryptMediaRetryNotification(evt, mediaKey)
	if errors.Is(err, whatsmeow.ErrMediaNotAvailableOnPhone) {
		return "", errRetryNotFound
	} else if err != nil {
		return "", err
	}
	switch notif.GetResult() {
	case waMmsRetry.MediaRetryNotification_SUCCESS:
		if notif.GetDirectPath() == "" {
			return "", errors.New("the phone answered without a new download path")
		}
		return notif.GetDirectPath(), nil
	case waMmsRetry.MediaRetryNotification_NOT_FOUND:
		return "", errRetryNotFound
	default:
		return "", fmt.Errorf("the phone couldn't re-upload the media (%s)", notif.GetResult())
	}
}
