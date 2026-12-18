package mixer

import (
	"io"
	"log/slog"
	"sync/atomic"
	"testing"
	"time"
)

// scriptedReader hands out frames one per Read, then parks until closed.
type scriptedReader struct {
	frames  chan []byte
	blockMs atomic.Int32
	closed  chan struct{}
	sent    int64
	reads   atomic.Int64
}

func newScriptedReader(blockMs int) *scriptedReader {
	r := &scriptedReader{frames: make(chan []byte, 64), closed: make(chan struct{})}
	r.blockMs.Store(int32(blockMs))
	return r
}

func (r *scriptedReader) Read(p []byte) (int, error) {
	r.reads.Add(1)
	select {
	case f := <-r.frames:
		return copy(p, f), nil
	case <-r.closed:
		return 0, io.EOF
	}
}

func (r *scriptedReader) Close() error { close(r.closed); return nil }

type blockReader struct{ *scriptedReader }

func (r blockReader) BlockMs() int { return int(r.blockMs.Load()) }

// feed returns once the read loop is back in Read after the last frame, so
// that frame's queueing and dropping have finished.
func feed(t *testing.T, m *Mixer, r *scriptedReader, n int) {
	t.Helper()
	for range n {
		r.frames <- make([]byte, m.frameSizeBytes)
	}
	r.sent += int64(n)
	waitFor(t, time.Second, "frames processed", func() bool { return r.reads.Load() > r.sent })
}

func TestQueueDepth(t *testing.T) {
	for _, c := range []struct{ blockMs, want int }{
		{0, liveQueueDepth}, {10, liveQueueDepth}, {20, liveQueueDepth}, {16, liveQueueDepth + 1},
		{40, liveQueueDepth + 1}, {24, liveQueueDepth + 2}, {80, liveQueueDepth + 3},
		{400, maxBlockQueueDepth},
	} {
		if got := queueDepth(c.blockMs); got != c.want {
			t.Errorf("queueDepth(%d) = %d, want %d", c.blockMs, got, c.want)
		}
	}
}

// TestReadLoop_BlockSourceQueuesTwoBlocks: two 40 ms blocks landing together,
// a late block followed by an on-time one, are four frames. A plain live source
// keeps three of them; a 40 ms block source keeps all four.
func TestReadLoop_BlockSourceQueuesTwoBlocks(t *testing.T) {
	m := New(slog.New(slog.NewTextHandler(io.Discard, nil)), DefaultSampleRate)

	plain := newScriptedReader(40)
	pp := m.AddParticipant("plain", plain, io.Discard)
	feed(t, m, plain, 4)
	if pp.Dropped() != 1 || pp.Queued() != liveQueueDepth {
		t.Errorf("plain source: dropped %d, queued %d; want 1 and %d", pp.Dropped(), pp.Queued(), liveQueueDepth)
	}

	blocks := newScriptedReader(40)
	bp := m.AddParticipant("blocks", blockReader{blocks}, io.Discard)
	feed(t, m, blocks, 4)
	if bp.Dropped() != 0 || bp.Queued() != 4 {
		t.Errorf("40 ms block source: dropped %d, queued %d; want 0 and 4", bp.Dropped(), bp.Queued())
	}

	// A chain change back to 20 ms blocks sheds the extra depth on the next frame.
	blocks.blockMs.Store(20)
	feed(t, m, blocks, 1)
	if bp.Dropped() != 2 || bp.Queued() != liveQueueDepth {
		t.Errorf("after the change to 20 ms: dropped %d, queued %d; want 2 and %d", bp.Dropped(), bp.Queued(), liveQueueDepth)
	}

	m.RemoveParticipant("plain")
	m.RemoveParticipant("blocks")
}
