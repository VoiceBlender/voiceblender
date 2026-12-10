package wsmedia

import (
	"testing"
	"time"
)

// produce writes a 20 ms frame on an absolute schedule until stop closes.
func produce(sb *streamBuffer, frame []byte, stop <-chan struct{}) {
	tk := time.NewTicker(20 * time.Millisecond)
	defer tk.Stop()
	for {
		select {
		case <-stop:
			return
		case <-tk.C:
			sb.Write(frame)
		}
	}
}

func (sb *streamBuffer) queuedBytes() int {
	sb.mu.Lock()
	defer sb.mu.Unlock()
	return len(sb.buf)
}

// TestStreamBufferStalledReaderCatchesUp: a reader that stalls for 200 ms, as
// a filter waiting on a GPU does, reads back to back through what piled up
// meanwhile, so the stall does not stay on as latency.
func TestStreamBufferStalledReaderCatchesUp(t *testing.T) {
	sb := newStreamBuffer(64000, 20, 0, 16000)
	frame := make([]byte, 640)
	stop := make(chan struct{})
	defer close(stop)
	go produce(sb, frame, stop)

	out := make([]byte, 640)
	for range 10 {
		if _, err := sb.Read(out); err != nil {
			t.Fatal(err)
		}
	}
	time.Sleep(200 * time.Millisecond)
	for range 15 {
		if _, err := sb.Read(out); err != nil {
			t.Fatal(err)
		}
	}
	if q := sb.queuedBytes() / len(frame); q > 2 {
		t.Errorf("%d frames still queued after the stall, want at most 2", q)
	}
}

// TestStreamBufferLateProducerKeepsPace: audio that arrives late and all at
// once is still handed out a frame per 20 ms, as before.
func TestStreamBufferLateProducerKeepsPace(t *testing.T) {
	sb := newStreamBuffer(64000, 20, 0, 16000)
	frame := make([]byte, 640)
	out := make([]byte, 640)
	sb.Write(frame)
	if _, err := sb.Read(out); err != nil {
		t.Fatal(err)
	}
	go func() {
		time.Sleep(200 * time.Millisecond)
		for range 10 {
			sb.Write(frame)
		}
	}()
	start := time.Now()
	for range 10 {
		if _, err := sb.Read(out); err != nil {
			t.Fatal(err)
		}
	}
	if d := time.Since(start); d < 340*time.Millisecond {
		t.Errorf("10 late frames read in %v, want them paced (about 380 ms)", d)
	}
}

// TestStreamBufferStalledReaderKeepsPlayoutLead: with a playout lead, a reader
// that stalls catches up only as far as the lead, which it keeps.
func TestStreamBufferStalledReaderKeepsPlayoutLead(t *testing.T) {
	const lead = 4
	sb := newStreamBuffer(64000, 20, lead*640, 16000)
	frame := make([]byte, 640)
	for i := range 320 {
		frame[2*i+1] = 0x40 // speech, so the playout never trims it
	}
	stop := make(chan struct{})
	defer close(stop)
	go produce(sb, frame, stop)

	out := make([]byte, 640)
	for range 10 {
		if _, err := sb.Read(out); err != nil {
			t.Fatal(err)
		}
	}
	time.Sleep(200 * time.Millisecond)
	for range 15 {
		if _, err := sb.Read(out); err != nil {
			t.Fatal(err)
		}
	}
	if q := sb.queuedBytes() / len(frame); q < lead-1 || q > lead+2 {
		t.Errorf("%d frames queued after the stall, want the %d-frame lead", q, lead)
	}
}
