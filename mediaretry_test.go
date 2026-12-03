package main

import (
	"errors"
	"fmt"
	"testing"

	"go.mau.fi/whatsmeow"
	"go.mau.fi/whatsmeow/proto/waE2E"
	"go.mau.fi/whatsmeow/types/events"
	"google.golang.org/protobuf/proto"
)

func TestMediaGone(t *testing.T) {
	for _, err := range []error{whatsmeow.ErrMediaDownloadFailedWith403, whatsmeow.ErrMediaDownloadFailedWith404, whatsmeow.ErrMediaDownloadFailedWith410,
		fmt.Errorf("wrapped: %w", whatsmeow.ErrMediaDownloadFailedWith403)} {
		if !mediaGone(err) {
			t.Errorf("mediaGone(%v) = false", err)
		}
	}
	for _, err := range []error{nil, errors.New("timeout"), whatsmeow.ErrInvalidMediaSHA256} {
		if mediaGone(err) {
			t.Errorf("mediaGone(%v) = true", err)
		}
	}
}

func TestDownloadablePartSetsDirectPath(t *testing.T) {
	msgs := map[string]*waE2E.Message{
		"image":    {ImageMessage: &waE2E.ImageMessage{DirectPath: proto.String("/old")}},
		"video":    {VideoMessage: &waE2E.VideoMessage{DirectPath: proto.String("/old")}},
		"ptv":      {PtvMessage: &waE2E.VideoMessage{DirectPath: proto.String("/old")}},
		"audio":    {AudioMessage: &waE2E.AudioMessage{DirectPath: proto.String("/old")}},
		"document": {DocumentMessage: &waE2E.DocumentMessage{DirectPath: proto.String("/old")}},
		"sticker":  {StickerMessage: &waE2E.StickerMessage{DirectPath: proto.String("/old")}},
	}
	for name, msg := range msgs {
		part, set := downloadablePart(msg)
		if part == nil {
			t.Fatalf("%s: no part", name)
		}
		set("/new")
		if got := part.GetDirectPath(); got != "/new" {
			t.Errorf("%s: direct path = %q", name, got)
		}
	}
	if part, _ := downloadablePart(&waE2E.Message{Conversation: proto.String("hi")}); part != nil {
		t.Error("text message returned a downloadable part")
	}
}

func TestMediaRetryRouting(t *testing.T) {
	w := &WA{}
	ch, done := w.waitMediaRetry("A")
	w.handleMediaRetry(&events.MediaRetry{MessageID: "B"}) // no waiter: dropped
	w.handleMediaRetry(&events.MediaRetry{MessageID: "A"})
	w.handleMediaRetry(&events.MediaRetry{MessageID: "A"}) // duplicate: must not block
	if evt := <-ch; evt.MessageID != "A" {
		t.Fatalf("got %s", evt.MessageID)
	}
	done()
	if len(w.retries) != 0 {
		t.Fatal("waiter not removed")
	}
}
