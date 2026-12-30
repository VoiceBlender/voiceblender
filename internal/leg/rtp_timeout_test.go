package leg

import (
	"log/slog"
	"testing"
	"time"

	"github.com/VoiceBlender/voiceblender/internal/codec"
)

// Phones often send no RTP before the answer, so only silence after it counts.
func TestReadLoopTimeoutStartsAtAnswer(t *testing.T) {
	_, local := newRTPPair(t)
	l := newTestSIPLeg(codec.CodecPCMU)
	t.Cleanup(l.cancel)
	l.log = slog.New(slog.DiscardHandler)
	l.rtpIdle = 100 * time.Millisecond
	timedOut := make(chan time.Time, 1)
	l.OnRTPTimeout(func() { timedOut <- time.Now() })
	s := l.prim
	s.rtpSess, s.rtpPT = local, 0
	s.primary = true
	enc, dec, err := l.buildCodecPair(s)
	if err != nil {
		t.Fatal(err)
	}
	s.liveCodec.Store(snapshotCodec(s, enc, dec))
	go l.readLoop(s)

	select {
	case <-timedOut:
		t.Fatal("timed out before the answer")
	case <-time.After(350 * time.Millisecond):
	}
	answered := time.Now()
	l.mu.Lock()
	l.answeredAt = answered
	l.mu.Unlock()
	select {
	case at := <-timedOut:
		if d := at.Sub(answered); d < l.rtpIdle {
			t.Fatalf("timed out %v after the answer, want at least %v", d, l.rtpIdle)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("silence after the answer did not time out")
	}
}
