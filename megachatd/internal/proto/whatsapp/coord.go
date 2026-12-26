package whatsapp

import (
	"context"
	"strings"
	"time"

	"go.mau.fi/whatsmeow/proto/waCommon"
	"go.mau.fi/whatsmeow/proto/waE2E"
	"go.mau.fi/whatsmeow/types"
	"go.mau.fi/whatsmeow/types/events"
	gproto "google.golang.org/protobuf/proto"
)

// Wire format for multi-transcriber coordination (interoperates with
// wa-transcriber; see wa-transcriber docs/ARCHITECTURE.md §6).
const (
	// ClaimGroupingKey marks an empty reaction as "I am transcribing this".
	ClaimGroupingKey = "wat/claim/1"
	// TagSource is set in ContextInfo.ConversionSource of a transcription
	// reply, so peers can recognise it without visible markers.
	TagSource = "wat/1"
	// LegacyPrefix is how transcriptions start; recognised so an older
	// instance without ConversionSource is still detected.
	LegacyPrefix = "🎤 Trascrizione:"
)

// CoordObserver receives peer coordination signals observed on WhatsApp.
// *coord.Coordinator implements it.
type CoordObserver interface {
	ObserveClaim(chat types.JID, voiceID string, from types.JID, at time.Time)
	ObserveTranscription(chat types.JID, voiceID string, from types.JID)
}

// SetCoordObserver registers (or clears, with nil) the observer notified of
// incoming peer claims and tagged transcriptions.
func (b *Backend) SetCoordObserver(obs CoordObserver) {
	b.coordMu.Lock()
	b.coordObs = obs
	b.coordMu.Unlock()
}

func (b *Backend) coordObserver() CoordObserver {
	b.coordMu.RLock()
	obs := b.coordObs
	b.coordMu.RUnlock()
	return obs
}

// SelfJIDs returns our own JIDs (phone-number and LID form) for coordination
// ranking, preferring the phone-number JID first.
func (b *Backend) SelfJIDs() []types.JID {
	cli := b.currentClient()
	if cli == nil {
		return nil
	}
	d := cli.Device()
	if d == nil {
		return nil
	}
	var out []types.JID
	if d.ID != nil {
		out = append(out, d.ID.ToNonAD())
	}
	if !d.LID.IsEmpty() {
		out = append(out, d.LID.ToNonAD())
	}
	return out
}

// CanonicalCoordJID maps a LID JID to its phone-number JID when the local LID
// table knows it, and strips any device suffix. Both voice notes and incoming
// coordination signals pass through this so @lid/@c.us twins share one key and
// crossing-claim ranks agree with wa-transcriber.
func (b *Backend) CanonicalCoordJID(j types.JID) types.JID {
	if j.IsEmpty() {
		return j
	}
	j = j.ToNonAD()
	if j.Server == types.HiddenUserServer {
		if phone := b.lidLookup(j.User + "@lid"); phone != "" {
			return types.NewJID(phone, types.DefaultUserServer)
		}
	}
	return j
}

// Claim publishes "I am transcribing voiceID" as an empty reaction carrying
// ClaimGroupingKey: no reaction is added, so nothing is visible in the chat.
// Implements coord.Signals.
func (b *Backend) Claim(ctx context.Context, chat, voiceSender types.JID, voiceID string) error {
	cli, err := b.requireClient()
	if err != nil {
		return err
	}
	msg := cli.BuildReaction(chat, voiceSender, types.MessageID(voiceID), "")
	if r := msg.GetReactionMessage(); r != nil {
		r.GroupingKey = gproto.String(ClaimGroupingKey)
	}
	ctx, cancel := context.WithTimeout(ctx, sendTimeout)
	defer cancel()
	_, err = cli.SendMessage(ctx, chat, msg)
	return err
}

func (b *Backend) coordSenderJID(info types.MessageInfo) types.JID {
	sender := info.Sender.ToNonAD()
	if sender.Server != types.DefaultUserServer && info.SenderAlt.Server == types.DefaultUserServer {
		sender = info.SenderAlt.ToNonAD()
	}
	if sender.IsEmpty() && !info.IsGroup && !info.IsFromMe {
		sender = info.Chat.ToNonAD()
	}
	return b.CanonicalCoordJID(sender)
}

func (b *Backend) observeClaim(e *events.Message, rm *waE2E.ReactionMessage) {
	obs := b.coordObserver()
	if obs == nil {
		return
	}
	voiceID := rm.GetKey().GetID()
	if voiceID == "" {
		return
	}
	chat := e.Info.Chat.ToNonAD()
	if chat.IsEmpty() {
		chat = chatOfKey(rm.GetKey())
	}
	chat = b.CanonicalCoordJID(chat)
	sender := b.coordSenderJID(e.Info)
	if chat.IsEmpty() || sender.IsEmpty() {
		return
	}
	at := e.Info.Timestamp
	if at.IsZero() {
		at = nowFunc()
	}
	obs.ObserveClaim(chat, voiceID, sender, at)
}

func (b *Backend) observeTranscription(e *events.Message, voiceID string) {
	obs := b.coordObserver()
	if obs == nil || voiceID == "" {
		return
	}
	chat := b.CanonicalCoordJID(e.Info.Chat)
	sender := b.coordSenderJID(e.Info)
	if chat.IsEmpty() || sender.IsEmpty() {
		return
	}
	obs.ObserveTranscription(chat, voiceID, sender)
}

// transcriptionOf reports the voice-note stanza ID that a peer transcription
// reply belongs to, or "" if ext is not a recognised transcription reply.
func transcriptionOf(ext *waE2E.ExtendedTextMessage) string {
	ci := ext.GetContextInfo()
	if ci.GetStanzaID() == "" {
		return ""
	}
	if ci.GetConversionSource() == TagSource ||
		strings.HasPrefix(strings.TrimSpace(ext.GetText()), LegacyPrefix) {
		return ci.GetStanzaID()
	}
	return ""
}

func chatOfKey(k *waCommon.MessageKey) types.JID {
	if k == nil || k.GetRemoteJID() == "" {
		return types.EmptyJID
	}
	jid, err := types.ParseJID(k.GetRemoteJID())
	if err != nil {
		return types.EmptyJID
	}
	return jid.ToNonAD()
}
