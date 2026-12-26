package main

import (
	"context"

	"github.com/emdioh/megachat/megachatd/internal/api"
	"github.com/emdioh/megachat/megachatd/internal/coord"
	"github.com/emdioh/megachat/megachatd/internal/proto/whatsapp"
	"github.com/emdioh/megachat/megachatd/internal/transcribe"
	"go.mau.fi/whatsmeow/types"
)

type coordJIDCanonicalizer interface {
	CanonicalCoordJID(j types.JID) types.JID
}

// waCoordAdapter bridges transcribe.Coord (WAHA ids) to coord.Coordinator
// (native WhatsApp JIDs and raw stanza ids), so the coordinator hashes the
// exact same voice ID and phone-number JID as wa-transcriber.
type waCoordAdapter struct {
	wa coordJIDCanonicalizer
	co *coord.Coordinator
}

func (a waCoordAdapter) Acquire(ctx context.Context, v transcribe.CoordVoice) transcribe.CoordLease {
	if v.Protocol != api.ProtocolWhatsApp || a.co == nil {
		return nil
	}
	p := whatsapp.ParseMsgID(v.MessageID)
	if p.ID == "" {
		return nil
	}
	chatStr := v.ContactID
	if chatStr == "" {
		chatStr = p.Chat
	}
	rawChat, err := whatsapp.JIDFromWAHA(chatStr)
	if err != nil {
		return nil
	}
	chat := rawChat.ToNonAD()
	if a.wa != nil {
		chat = a.wa.CanonicalCoordJID(chat)
	}
	fromMe := v.FromMe || (p.Serialized && p.FromMe)
	var sender types.JID
	if !fromMe {
		if rawChat.Server == types.GroupServer {
			if p.Participant != "" {
				if pj, err := whatsapp.JIDFromWAHA(p.Participant); err == nil {
					sender = pj.ToNonAD()
				}
			}
		} else {
			sender = chat
		}
	}
	lease := a.co.Acquire(ctx, coord.Voice{
		Chat:    chat,
		ID:      p.ID,
		Sender:  sender,
		FromMe:  fromMe,
		Seconds: v.Seconds,
	})
	if lease == nil {
		return nil
	}
	return lease
}
