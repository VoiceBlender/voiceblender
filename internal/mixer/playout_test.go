package mixer

import (
	"encoding/binary"
	"io"
	"log/slog"
	"sync/atomic"
	"testing"
	"time"
)

type playoutReader struct {
	*scriptedReader
	playoutMs atomic.Int32
}

func (r *playoutReader) BlockMs() int   { return int(r.blockMs.Load()) }
func (r *playoutReader) PlayoutMs() int { return int(r.playoutMs.Load()) }

func newPlayoutReader(blockMs, playoutMs int) *playoutReader {
	r := &playoutReader{scriptedReader: newScriptedReader(blockMs)}
	r.playoutMs.Store(int32(playoutMs))
	return r
}

func speechFrame(size int) []byte {
	f := make([]byte, size)
	for i := 0; i+1 < size; i += 2 {
		binary.LittleEndian.PutUint16(f[i:], uint16(int16(8000)))
	}
	return f
}

func feedFrames(t *testing.T, p *Participant, r *scriptedReader, frame []byte, n int) {
	t.Helper()
	want := p.framesRead.Load() + uint64(n)
	for range n {
		r.frames <- frame
	}
	waitFor(t, time.Second, "frames read", func() bool { return p.framesRead.Load() >= want })
}

func TestQueueLimit(t *testing.T) {
	for _, c := range []struct{ blockMs, playoutMs, want int }{
		{20, 0, 3},
		{40, 0, 4},
		{20, 60, 16},
		{16, 80, 18},
		{20, 70, 17},
		{80, 500, 41},
	} {
		got := queueLimit(c.blockMs, c.playoutMs)
		if got != c.want {
			t.Errorf("queueLimit(%d, %d) = %d, want %d", c.blockMs, c.playoutMs, got, c.want)
		}
		if got > sourceQueueCap {
			t.Errorf("queueLimit(%d, %d) = %d is past the queue's capacity %d", c.blockMs, c.playoutMs, got, sourceQueueCap)
		}
	}
}

// TestPlayoutLeadHeldAndRebuilt: a source with a 60 ms lead plays only once
// three frames are queued, without counting the wait as starved. A stall that
// empties the queue builds the lead up again before play resumes.
func TestPlayoutLeadHeldAndRebuilt(t *testing.T) {
	m := New(slog.New(slog.NewTextHandler(io.Discard, nil)), DefaultSampleRate)
	r := newPlayoutReader(20, 60)
	p := m.AddParticipant("leg", r, io.Discard)
	defer m.RemoveParticipant("leg")
	frame := speechFrame(m.frameSizeBytes)

	feedFrames(t, p, r.scriptedReader, frame, 2)
	m.mixTick()
	if p.Queued() != 2 || p.Starved() != 0 {
		t.Fatalf("building the lead: queued %d, starved %d; want 2 and 0", p.Queued(), p.Starved())
	}
	feedFrames(t, p, r.scriptedReader, frame, 1)
	m.mixTick()
	if p.Queued() != 2 {
		t.Fatalf("lead built: queued %d after a tick, want 2", p.Queued())
	}

	m.mixTick()
	m.mixTick()
	m.mixTick() // the stall: nothing left
	if p.Queued() != 0 || p.Starved() != 1 {
		t.Fatalf("after the stall: queued %d, starved %d; want 0 and 1", p.Queued(), p.Starved())
	}
	feedFrames(t, p, r.scriptedReader, frame, 2)
	m.mixTick()
	if p.Queued() != 2 || p.Starved() != 1 {
		t.Errorf("rebuilding the lead: queued %d, starved %d; want 2 and 1", p.Queued(), p.Starved())
	}
	feedFrames(t, p, r.scriptedReader, frame, 1)
	m.mixTick()
	if p.Queued() != 2 {
		t.Errorf("lead rebuilt: queued %d after a tick, want 2", p.Queued())
	}
}

// TestPlayoutTrimsSurplusInPauses: a queue that held more than its lead for a
// whole window, as after a catch-up, sheds the surplus from quiet frames only.
// Speech is kept, up to the queue's limit, past which the oldest is dropped.
func TestPlayoutTrimsSurplusInPauses(t *testing.T) {
	m := New(slog.New(slog.NewTextHandler(io.Discard, nil)), DefaultSampleRate)
	r := newPlayoutReader(20, 60)
	p := m.AddParticipant("leg", r, io.Discard)
	defer m.RemoveParticipant("leg")
	speech, quiet := speechFrame(m.frameSizeBytes), make([]byte, m.frameSizeBytes)

	feedFrames(t, p, r.scriptedReader, speech, 6) // the 3-frame lead and 3 more
	for range leadWindowTicks {
		m.mixTick()
		feedFrames(t, p, r.scriptedReader, speech, 1)
	}
	if p.Queued() != 6 || p.Dropped() != 0 || p.Starved() != 0 {
		t.Fatalf("after a window: queued %d, dropped %d, starved %d; want 6, 0, 0", p.Queued(), p.Dropped(), p.Starved())
	}
	feedFrames(t, p, r.scriptedReader, speech, 2)
	if p.Dropped() != 0 {
		t.Fatalf("speech was trimmed: dropped %d", p.Dropped())
	}
	feedFrames(t, p, r.scriptedReader, quiet, 5)
	if p.Queued() != 10 || p.Trimmed() != 3 || p.Dropped() != 0 {
		t.Fatalf("in the pause: queued %d, trimmed %d, dropped %d; want 10, 3, 0", p.Queued(), p.Trimmed(), p.Dropped())
	}

	limit := queueLimit(20, 60)
	feedFrames(t, p, r.scriptedReader, speech, limit-p.Queued())
	feedFrames(t, p, r.scriptedReader, speech, 1)
	if p.Queued() != limit || p.Dropped() != 1 {
		t.Errorf("speech at the limit: queued %d, dropped %d; want %d and 1", p.Queued(), p.Dropped(), limit)
	}
}

// TestPlayoutLeadFollowsTheSource: a lead turned on mid-call is built before
// play resumes, and one turned off plays the queue straight away.
func TestPlayoutLeadFollowsTheSource(t *testing.T) {
	m := New(slog.New(slog.NewTextHandler(io.Discard, nil)), DefaultSampleRate)
	r := newPlayoutReader(20, 0)
	p := m.AddParticipant("leg", r, io.Discard)
	defer m.RemoveParticipant("leg")
	frame := speechFrame(m.frameSizeBytes)

	feedFrames(t, p, r.scriptedReader, frame, 1)
	m.mixTick()
	if p.Queued() != 0 {
		t.Fatalf("no lead: queued %d after a tick, want 0", p.Queued())
	}
	r.playoutMs.Store(40)
	feedFrames(t, p, r.scriptedReader, frame, 1)
	m.mixTick()
	if p.Queued() != 1 || p.Starved() != 0 {
		t.Fatalf("lead turned on: queued %d, starved %d; want 1 and 0", p.Queued(), p.Starved())
	}
	r.playoutMs.Store(0)
	m.mixTick()
	if p.Queued() != 0 {
		t.Errorf("lead turned off: queued %d after a tick, want 0", p.Queued())
	}
}
