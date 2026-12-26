package whatsapp

import (
	"context"
	"sync"
	"testing"
	"time"

	"github.com/emdioh/megachat/megachatd/internal/coord"
	"github.com/emdioh/megachat/megachatd/internal/proto"
	"go.mau.fi/whatsmeow/proto/waCommon"
	"go.mau.fi/whatsmeow/proto/waE2E"
	"go.mau.fi/whatsmeow/types"
	"go.mau.fi/whatsmeow/types/events"
	gproto "google.golang.org/protobuf/proto"
)

type recordedClaim struct {
	chat    types.JID
	voiceID string
	from    types.JID
	at      time.Time
}

type recordedTranscription struct {
	chat    types.JID
	voiceID string
	from    types.JID
}

type fakeCoordObserver struct {
	mu             sync.Mutex
	claims         []recordedClaim
	transcriptions []recordedTranscription
}

func (f *fakeCoordObserver) ObserveClaim(chat types.JID, voiceID string, from types.JID, at time.Time) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.claims = append(f.claims, recordedClaim{chat: chat, voiceID: voiceID, from: from, at: at})
}

func (f *fakeCoordObserver) ObserveTranscription(chat types.JID, voiceID string, from types.JID) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.transcriptions = append(f.transcriptions, recordedTranscription{chat: chat, voiceID: voiceID, from: from})
}

// Compile-time check that *Backend satisfies coord.Signals and *coord.Coordinator
// satisfies CoordObserver.
var (
	_ coord.Signals = (*Backend)(nil)
	_ CoordObserver = (*coord.Coordinator)(nil)
)

func TestCoordClaimWireFormat(t *testing.T) {
	e := newEnv(t)
	chat := types.NewJID("120363000000000000", types.GroupServer)
	sender := types.NewJID("391234567890", types.DefaultUserServer)

	if err := e.b.Claim(context.Background(), chat, sender, "VOICE123"); err != nil {
		t.Fatalf("Claim: %v", err)
	}
	s := lastSent(t, e)
	if s.To != chat {
		t.Fatalf("sent to %v, want %v", s.To, chat)
	}
	rm := s.Msg.GetReactionMessage()
	if rm == nil {
		t.Fatalf("expected ReactionMessage, got %+v", s.Msg)
	}
	if rm.GetText() != "" {
		t.Errorf("reaction text = %q, want empty", rm.GetText())
	}
	if rm.GetGroupingKey() != ClaimGroupingKey {
		t.Errorf("grouping key = %q, want %q", rm.GetGroupingKey(), ClaimGroupingKey)
	}
	if rm.GetKey().GetID() != "VOICE123" {
		t.Errorf("key ID = %q, want VOICE123", rm.GetKey().GetID())
	}
	if rm.GetKey().GetRemoteJID() != chat.String() {
		t.Errorf("key RemoteJID = %q, want %q", rm.GetKey().GetRemoteJID(), chat.String())
	}
}

func TestCoordSelfJIDs(t *testing.T) {
	e := newEnv(t)
	jids := e.b.SelfJIDs()
	if len(jids) != 2 {
		t.Fatalf("SelfJIDs = %v, want 2 JIDs", jids)
	}
	if jids[0].String() != "390000000000@s.whatsapp.net" {
		t.Errorf("jids[0] = %v, want phone JID without device suffix", jids[0])
	}
	if jids[1].String() != "555555@lid" {
		t.Errorf("jids[1] = %v, want LID", jids[1])
	}
}

func TestCoordInboundClaimInterceptedBeforeReactions(t *testing.T) {
	e := newEnv(t)
	obs := &fakeCoordObserver{}
	e.b.SetCoordObserver(obs)

	claimMsg := &waE2E.Message{ReactionMessage: &waE2E.ReactionMessage{
		Key: &waCommon.MessageKey{
			RemoteJID: gproto.String("120363000000000000@g.us"),
			ID:        gproto.String("3EB0VOICE1"),
		},
		Text:        gproto.String(""),
		GroupingKey: gproto.String(ClaimGroupingKey),
	}}
	ev := groupEvent("120363000000000000", "20508603076702@lid", "CLAIM1", false, "Peer", claimMsg)
	ev.Info.SenderAlt = types.NewJID("393331111111", types.DefaultUserServer)

	// Must produce ZERO backend events (never remove existing reactions or pollute UI).
	if got := e.b.messageEvents(ev, false); len(got) != 0 {
		t.Fatalf("claim emitted events: %+v", got)
	}
	if len(obs.claims) != 1 {
		t.Fatalf("observed claims = %d, want 1", len(obs.claims))
	}
	c := obs.claims[0]
	if c.chat.String() != "120363000000000000@g.us" || c.voiceID != "3EB0VOICE1" || c.from.String() != "393331111111@s.whatsapp.net" {
		t.Fatalf("observed claim = %+v", c)
	}

	// Own claim echo and history sync claims must produce zero events and NOT notify observer.
	ownEv := groupEvent("120363000000000000", "555555@lid", "CLAIM2", true, "", claimMsg)
	if got := e.b.messageEvents(ownEv, false); len(got) != 0 {
		t.Fatalf("own claim echo emitted events: %+v", got)
	}
	if got := e.b.messageEvents(ev, true); len(got) != 0 {
		t.Fatalf("history claim emitted events: %+v", got)
	}
	if len(obs.claims) != 1 {
		t.Fatalf("own/history claims must not notify observer, got %d", len(obs.claims))
	}

	// Normal empty reaction (without ClaimGroupingKey) still emits EventReactionUpdate.
	normalRemove := &waE2E.Message{ReactionMessage: &waE2E.ReactionMessage{
		Key:  &waCommon.MessageKey{RemoteJID: gproto.String("120363000000000000@g.us"), ID: gproto.String("3EB0VOICE1")},
		Text: gproto.String(""),
	}}
	normalEv := groupEvent("120363000000000000", "20508603076702@lid", "REACT1", false, "Peer", normalRemove)
	evs := e.b.messageEvents(normalEv, false)
	if len(evs) != 1 || evs[0].Type != proto.EventReactionUpdate {
		t.Fatalf("normal empty reaction = %+v, want 1 EventReactionUpdate", evs)
	}
}

func TestCoordInboundClaimResolvesLIDFromCache(t *testing.T) {
	e := newEnv(t)
	e.lids.put("189025889575055", "393339999999")
	obs := &fakeCoordObserver{}
	e.b.SetCoordObserver(obs)

	claimMsg := &waE2E.Message{ReactionMessage: &waE2E.ReactionMessage{
		Key:         &waCommon.MessageKey{RemoteJID: gproto.String("189025889575055@lid"), ID: gproto.String("V99")},
		Text:        gproto.String(""),
		GroupingKey: gproto.String(ClaimGroupingKey),
	}}
	ev := dmEvent("189025889575055", types.HiddenUserServer, "C99", false, claimMsg)
	if got := e.b.messageEvents(ev, false); len(got) != 0 {
		t.Fatalf("claim emitted events: %+v", got)
	}
	if len(obs.claims) != 1 {
		t.Fatalf("claims = %d, want 1", len(obs.claims))
	}
	// Both chat and sender resolve from @lid to phone JID so @lid/@c.us twins match.
	c := obs.claims[0]
	if c.chat.String() != "393339999999@s.whatsapp.net" || c.from.String() != "393339999999@s.whatsapp.net" {
		t.Fatalf("LID resolution failed: %+v", c)
	}
}

func TestCoordInboundTranscriptionObservedAndStillEmitted(t *testing.T) {
	e := newEnv(t)
	obs := &fakeCoordObserver{}
	e.b.SetCoordObserver(obs)

	// 1. Tagged via ConversionSource == "wat/1" (even without legacy prefix).
	taggedMsg := &waE2E.Message{ExtendedTextMessage: &waE2E.ExtendedTextMessage{
		Text: gproto.String("Transcript: hello"),
		ContextInfo: &waE2E.ContextInfo{
			StanzaID:         gproto.String("VOICE_A"),
			ConversionSource: gproto.String(TagSource),
		},
	}}
	ev1 := groupEvent("120363000000000000", "20508603076702@lid", "TR1", false, "Peer", taggedMsg)
	ev1.Info.SenderAlt = types.NewJID("393331111111", types.DefaultUserServer)
	evs := e.b.messageEvents(ev1, false)
	if len(evs) != 1 || evs[0].Type != proto.EventMessage {
		t.Fatalf("tagged transcription must still emit EventMessage, got %+v", evs)
	}

	// 2. Recognised via legacy "🎤 Trascrizione:" prefix (no ConversionSource).
	legacyMsg := &waE2E.Message{ExtendedTextMessage: &waE2E.ExtendedTextMessage{
		Text:        gproto.String("🎤 Trascrizione:\n\nciao mondo"),
		ContextInfo: &waE2E.ContextInfo{StanzaID: gproto.String("VOICE_B")},
	}}
	ev2 := dmEvent("393332222222", types.DefaultUserServer, "TR2", false, legacyMsg)
	evs2 := e.b.messageEvents(ev2, false)
	if len(evs2) != 1 || evs2[0].Type != proto.EventMessage {
		t.Fatalf("legacy transcription must still emit EventMessage, got %+v", evs2)
	}

	// 3. Own transcription echo & history sync must NOT notify observer.
	ownEv := dmEvent("393332222222", types.DefaultUserServer, "TR3", true, taggedMsg)
	_ = e.b.messageEvents(ownEv, false)
	_ = e.b.messageEvents(ev1, true)

	// 4. Plain reply without tag or legacy prefix must NOT notify observer.
	plainReply := &waE2E.Message{ExtendedTextMessage: &waE2E.ExtendedTextMessage{
		Text:        gproto.String("ok thanks"),
		ContextInfo: &waE2E.ContextInfo{StanzaID: gproto.String("VOICE_C")},
	}}
	_ = e.b.messageEvents(dmEvent("393332222222", types.DefaultUserServer, "R1", false, plainReply), false)

	if len(obs.transcriptions) != 2 {
		t.Fatalf("observed transcriptions = %+v, want 2", obs.transcriptions)
	}
	if obs.transcriptions[0].voiceID != "VOICE_A" || obs.transcriptions[0].from.String() != "393331111111@s.whatsapp.net" {
		t.Errorf("first transcription = %+v", obs.transcriptions[0])
	}
	if obs.transcriptions[1].voiceID != "VOICE_B" || obs.transcriptions[1].chat.String() != "393332222222@s.whatsapp.net" {
		t.Errorf("second transcription = %+v", obs.transcriptions[1])
	}
}

func TestSendMessageSetsConversionSourceOnReply(t *testing.T) {
	e := newEnv(t)
	_, err := e.b.SendMessage(context.Background(), "391234567890@c.us", "🎤 Trascrizione:\n\nciao", proto.Quote{
		ReplyToMessageID: "false_391234567890@c.us_3EB0VOICE",
		ConversionSource: TagSource,
	})
	if err != nil {
		t.Fatalf("SendMessage: %v", err)
	}
	s := lastSent(t, e)
	ext := s.Msg.GetExtendedTextMessage()
	if ext == nil || ext.GetContextInfo() == nil {
		t.Fatalf("expected ExtendedTextMessage with ContextInfo, got %+v", s.Msg)
	}
	if got := ext.GetContextInfo().GetConversionSource(); got != TagSource {
		t.Errorf("ConversionSource = %q, want %q", got, TagSource)
	}
	if got := ext.GetContextInfo().GetStanzaID(); got != "3EB0VOICE" {
		t.Errorf("StanzaID = %q, want 3EB0VOICE", got)
	}
}

func TestVoiceNoteEmitsAudioSeconds(t *testing.T) {
	e := newEnv(t)
	voice := &waE2E.Message{AudioMessage: &waE2E.AudioMessage{
		Mimetype: str("audio/ogg; codecs=opus"),
		PTT:      gproto.Bool(true),
		Seconds:  gproto.Uint32(17),
	}}
	ev := dmEvent("391234567890", types.DefaultUserServer, "VSEC1", false, voice)
	ev.Info.Timestamp = baseTime
	p := one(t, e.b.messageEvents(ev, false)).Payload
	if p["audio_seconds"] != 17 {
		t.Errorf("audio_seconds = %#v, want 17", p["audio_seconds"])
	}
	// Ensure zero-duration audio doesn't emit a bogus key.
	zeroVoice := &waE2E.Message{AudioMessage: &waE2E.AudioMessage{
		Mimetype: str("audio/ogg; codecs=opus"),
		PTT:      gproto.Bool(true),
	}}
	p0 := one(t, e.b.messageEvents(&events.Message{
		Info:    ev.Info,
		Message: zeroVoice,
	}, false)).Payload
	if _, has := p0["audio_seconds"]; has {
		t.Errorf("unexpected audio_seconds on 0-duration voice: %v", p0["audio_seconds"])
	}
}
