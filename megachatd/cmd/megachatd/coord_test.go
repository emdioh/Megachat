package main

import (
	"context"
	"io"
	"log/slog"
	"sync"
	"testing"
	"time"

	"github.com/emdioh/megachat/megachatd/internal/api"
	"github.com/emdioh/megachat/megachatd/internal/coord"
	"github.com/emdioh/megachat/megachatd/internal/transcribe"
	"go.mau.fi/whatsmeow/types"
)

type spySignals struct {
	mu          sync.Mutex
	chat        types.JID
	voiceSender types.JID
	voiceID     string
	calls       int
}

func (s *spySignals) Claim(_ context.Context, chat, voiceSender types.JID, voiceID string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.chat = chat
	s.voiceSender = voiceSender
	s.voiceID = voiceID
	s.calls++
	return nil
}

type staticCanonicalizer map[types.JID]types.JID

func (m staticCanonicalizer) CanonicalCoordJID(j types.JID) types.JID {
	if mapped, ok := m[j.ToNonAD()]; ok {
		return mapped
	}
	return j.ToNonAD()
}

func TestWACoordAdapterTranslatesWAHAIDsForGroupAndDM(t *testing.T) {
	self := types.NewJID("390000000000", types.DefaultUserServer)
	sig := &spySignals{}
	co := &coord.Coordinator{
		Self:         func() []types.JID { return []types.JID{self} },
		Signals:      sig,
		Log:          slog.New(slog.NewTextHandler(io.Discard, nil)),
		ClaimMode:    true,
		DelayBase:    time.Millisecond,
		DelaySpread:  2 * time.Millisecond,
		Settle:       time.Millisecond,
		WatchdogBase: 50 * time.Millisecond,
	}
	lidJID := types.NewJID("189025889575055", types.HiddenUserServer)
	pnJID := types.NewJID("393331234567", types.DefaultUserServer)
	ad := waCoordAdapter{wa: staticCanonicalizer{lidJID: pnJID}, co: co}

	// 1. Group incoming voice note: extracts raw stanza ID and participant JID.
	lease := ad.Acquire(context.Background(), transcribe.CoordVoice{
		Protocol:  api.ProtocolWhatsApp,
		ContactID: "120363000000000000@g.us",
		MessageID: "false_120363000000000000@g.us_3EB0VOICE1_20508603076702@lid",
		FromMe:    false,
		Seconds:   5,
	})
	if lease == nil || !lease.StillMine() {
		t.Fatal("expected valid lease for group voice note")
	}
	if sig.calls != 1 || sig.chat.String() != "120363000000000000@g.us" ||
		sig.voiceID != "3EB0VOICE1" || sig.voiceSender.String() != "20508603076702@lid" {
		t.Fatalf("group claim = (%v, %v, %q, calls=%d)", sig.chat, sig.voiceSender, sig.voiceID, sig.calls)
	}

	// 2. Peer transcription observed on @s.whatsapp.net matches @lid DM via canonicalizer.
	co.ObserveTranscription(pnJID, "3EB0VOICE2", pnJID)
	lease2 := ad.Acquire(context.Background(), transcribe.CoordVoice{
		Protocol:  api.ProtocolWhatsApp,
		ContactID: "189025889575055@lid",
		MessageID: "false_189025889575055@lid_3EB0VOICE2",
		FromMe:    false,
	})
	if lease2 != nil {
		t.Fatal("expected nil lease when peer already transcribed the @lid/@c.us twin")
	}

	// 3. Own voice note passes empty voiceSender (BuildReaction sets FromMe=true).
	lease3 := ad.Acquire(context.Background(), transcribe.CoordVoice{
		Protocol:  api.ProtocolWhatsApp,
		ContactID: "393331234567@c.us",
		MessageID: "true_393331234567@c.us_3EB0VOICE3",
		FromMe:    true,
	})
	if lease3 == nil {
		t.Fatal("expected lease for own voice note")
	}
	if sig.calls != 2 || !sig.voiceSender.IsEmpty() || sig.voiceID != "3EB0VOICE3" || sig.chat != pnJID {
		t.Fatalf("own claim = (%v, %v, %q, calls=%d)", sig.chat, sig.voiceSender, sig.voiceID, sig.calls)
	}
}
