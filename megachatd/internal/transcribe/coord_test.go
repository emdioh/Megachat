package transcribe

import (
	"context"
	"net/http"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/emdioh/megachat/megachatd/internal/api"
	"github.com/emdioh/megachat/megachatd/internal/bus"
)

type fakeLease struct {
	mine atomic.Bool
}

func newFakeLease(mine bool) *fakeLease {
	l := &fakeLease{}
	l.mine.Store(mine)
	return l
}

func (l *fakeLease) StillMine() bool { return l.mine.Load() }

type fakeCoord struct {
	mu      sync.Mutex
	calls   []CoordVoice
	acquire func(ctx context.Context, v CoordVoice) CoordLease
}

func (f *fakeCoord) Acquire(ctx context.Context, v CoordVoice) CoordLease {
	f.mu.Lock()
	f.calls = append(f.calls, v)
	fn := f.acquire
	f.mu.Unlock()
	if fn != nil {
		return fn(ctx, v)
	}
	return newFakeLease(true)
}

func (f *fakeCoord) recorded() []CoordVoice {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]CoordVoice(nil), f.calls...)
}

type countingMedia struct {
	path  string
	calls atomic.Int32
}

func (m *countingMedia) AttachmentBlob(_ context.Context, _, _ string) (api.BlobOut, error) {
	m.calls.Add(1)
	return api.BlobOut{Path: m.path}, nil
}

func newCoordAutoEnv(t *testing.T, audio string, co Coord, media Media, q QuotedFinder) *autoEnv {
	t.Helper()
	e := &autoEnv{disp: &sentDispatcher{}, api: newFakeAPI(t), now: time.Now()}
	e.cfg = newConfig(t, e.api.URL)
	b := bus.New()
	t.Cleanup(b.Close)
	e.svc = New(Deps{
		Store:      newMemStore(),
		Config:     e.cfg,
		Bus:        b,
		Media:      media,
		Dispatcher: e.disp,
		Quoted:     q,
		Coord:      co,
		Now:        func() time.Time { return e.now },
	})
	if err := e.svc.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(e.svc.Stop)
	e.auto = e.svc.auto
	return e
}

func TestCoordSkipAvoidsDownloadAndSTT(t *testing.T) {
	audio := writeFile(t, t.TempDir(), "v.oga", "OggS")
	media := &countingMedia{path: audio}
	co := &fakeCoord{acquire: func(context.Context, CoordVoice) CoordLease { return nil }}
	e := newCoordAutoEnv(t, audio, co, media, nil)
	_ = e.cfg.SetAutoTranscribeGlobal("whatsapp", true)

	msg := e.voice("whatsapp", "39@c.us", "false_39@c.us_V1", "att-1")
	msg["message"].(map[string]any)["audio_seconds"] = 12
	e.auto.HandleMessage(msg)
	e.auto.Wait()

	calls := co.recorded()
	if len(calls) != 1 || calls[0].MessageID != "false_39@c.us_V1" || calls[0].Seconds != 12 {
		t.Fatalf("Acquire calls = %+v", calls)
	}
	if media.calls.Load() != 0 {
		t.Errorf("media downloaded %d times when coordinator stood down, want 0", media.calls.Load())
	}
	if len(e.disp.all()) != 0 {
		t.Errorf("posted %v when coordinator stood down", e.disp.all())
	}
}

func TestCoordTagsWhatsAppOnlyAndNotCommands(t *testing.T) {
	audio := writeFile(t, t.TempDir(), "v.oga", "OggS")
	co := &fakeCoord{}
	e := newCoordAutoEnv(t, audio, co, fakeMedia{path: audio}, nil)
	_ = e.cfg.SetAutoTranscribeGlobal("whatsapp", true)
	_ = e.cfg.SetAutoTranscribeGlobal("signal", true)

	// WhatsApp voice note -> tagged with conversion_source "wat/1".
	e.auto.HandleMessage(e.voice("whatsapp", "39@c.us", "false_39@c.us_V2", "att-wa"))
	sent := e.waitSent(t, 1)
	if sent[0]["conversion_source"] != "wat/1" {
		t.Errorf("whatsapp transcription conversion_source = %v, want wat/1", sent[0]["conversion_source"])
	}

	// Signal voice note -> NOT coordinated and NOT tagged.
	e.auto.HandleMessage(e.voice("signal", "+39111", "sig-1", "att-sig"))
	sent = e.waitSent(t, 2)
	if _, has := sent[1]["conversion_source"]; has {
		t.Errorf("signal transcription must not set conversion_source: %v", sent[1])
	}
	if len(co.recorded()) != 1 {
		t.Errorf("coordinator should only be called for whatsapp, got %+v", co.recorded())
	}

	// Command reply -> NOT tagged.
	e.auto.HandleMessage(e.command("whatsapp", "39@c.us", "cmd-1", "!transcription", nil))
	sent = e.waitSent(t, 3)
	if _, has := sent[2]["conversion_source"]; has {
		t.Errorf("command reply must not set conversion_source: %v", sent[2])
	}
}

func TestCoordLeaseLostBeforePostingDropsResult(t *testing.T) {
	audio := writeFile(t, t.TempDir(), "v.oga", "OggS")
	lease := newFakeLease(true)
	co := &fakeCoord{acquire: func(context.Context, CoordVoice) CoordLease { return lease }}
	e := newCoordAutoEnv(t, audio, co, fakeMedia{path: audio}, nil)
	// Block the STT response until we invalidate the lease.
	unblock := make(chan struct{})
	inSTT := make(chan struct{})
	e.api.handler = func(_ int, _ upload, w http.ResponseWriter) {
		close(inSTT)
		<-unblock
		_, _ = w.Write([]byte(`{"text":"troppo tardi"}`))
	}
	_ = e.cfg.SetAutoTranscribeGlobal("whatsapp", true)

	e.auto.HandleMessage(e.voice("whatsapp", "39@c.us", "false_39@c.us_V3", "att-3"))
	<-inSTT
	lease.mine.Store(false)
	close(unblock)
	e.auto.Wait()
	// Give onTranscriptionDone callback a chance to run and finish.
	time.Sleep(100 * time.Millisecond)
	e.auto.Wait()

	if got := e.disp.all(); len(got) != 0 {
		t.Fatalf("must not post when StillMine() became false, got %+v", got)
	}
}

func TestCoordOnDemandTBypassesAcquireButStillTags(t *testing.T) {
	audio := writeFile(t, t.TempDir(), "v.oga", "OggS")
	co := &fakeCoord{acquire: func(context.Context, CoordVoice) CoordLease {
		t.Error("explicit !t must not wait on Acquire")
		return nil
	}}
	q := &fakeQuoted{qm: &QuotedMessage{
		MsgID: "false_39@c.us_V4", Timestamp: 1000, MediaKind: "voice", AttachmentID: "att-4",
	}}
	e := newCoordAutoEnv(t, audio, co, fakeMedia{path: audio}, q)

	e.auto.HandleMessage(e.command("whatsapp", "39@c.us", "cmd-t", "!t", map[string]any{
		"reply_to_message_id": "false_39@c.us_V4",
	}))
	sent := e.waitSent(t, 1)
	if sent[0]["conversion_source"] != "wat/1" {
		t.Errorf("!t whatsapp reply conversion_source = %v, want wat/1", sent[0]["conversion_source"])
	}
}

func TestCoordStopCancelsAcquire(t *testing.T) {
	audio := writeFile(t, t.TempDir(), "v.oga", "OggS")
	entered := make(chan struct{})
	cancelled := make(chan struct{})
	co := &fakeCoord{acquire: func(ctx context.Context, _ CoordVoice) CoordLease {
		close(entered)
		<-ctx.Done()
		close(cancelled)
		return nil
	}}
	e := newCoordAutoEnv(t, audio, co, fakeMedia{path: audio}, nil)
	_ = e.cfg.SetAutoTranscribeGlobal("whatsapp", true)

	e.auto.HandleMessage(e.voice("whatsapp", "39@c.us", "false_39@c.us_V5", "att-5"))
	<-entered
	e.svc.Stop()
	select {
	case <-cancelled:
	case <-time.After(time.Second):
		t.Fatal("Stop() did not cancel in-flight Coord.Acquire")
	}
}
