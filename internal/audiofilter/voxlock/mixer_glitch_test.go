//go:build cuda

package voxlock

import (
	"io"
	"log/slog"
	"math/rand"
	"os"
	"slices"
	"strconv"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/VoiceBlender/voiceblender/internal/audiofilter"
	"github.com/VoiceBlender/voiceblender/internal/mixer"
)

const framePace = 20 * time.Millisecond

// wsSource stands in for the WebSocket ingress buffer. A 20 ms frame arrives
// on the producer's clock, at most a second's worth waits, and each Read
// returns one frame, paced as the buffer paces reads. With resync set it paces
// as the buffer once did, never letting a reader that stalled catch up.
type wsSource struct {
	pcm     []byte
	off     int
	t0      time.Time
	taken   int
	dropped atomic.Int64
	resync  bool
	stop    <-chan struct{}

	next       time.Time
	lastRead   time.Time
	catchingUp bool
}

const wsSourceCap = 50

func (s *wsSource) arrived(now time.Time) int {
	if now.Before(s.t0) {
		return 0
	}
	return int(now.Sub(s.t0)/framePace) + 1
}

func (s *wsSource) Read(p []byte) (int, error) {
	s.pace()
	if d := time.Until(s.t0.Add(time.Duration(s.taken) * framePace)); d > 0 {
		select {
		case <-time.After(d):
		case <-s.stop:
			return 0, io.EOF
		}
	}
	if over := s.arrived(time.Now()) - s.taken - wsSourceCap; over > 0 {
		s.dropped.Add(int64(over))
		s.taken += over
	}
	off := (s.off + s.taken*len(p)) % (len(s.pcm) - len(p))
	n := copy(p, s.pcm[off:off+len(p)])
	s.taken++
	s.lastRead = time.Now()
	return n, nil
}

// pace mirrors the buffer's awaitSlot.
func (s *wsSource) pace() {
	now := time.Now()
	backlog := time.Duration(max(s.arrived(now)-s.taken-1, 0)) * framePace
	switch {
	case s.next.IsZero():
		s.next = now
	case now.Before(s.next):
		s.catchingUp = false
		time.Sleep(s.next.Sub(now))
	case now.Sub(s.next) > framePace:
		if !s.resync && now.Sub(s.lastRead) > framePace {
			s.catchingUp = true
		}
		if !s.catchingUp || backlog == 0 {
			s.catchingUp = false
			s.next = now
		} else if from := now.Add(-backlog); from.After(s.next) {
			s.next = from
		}
	}
	s.next = s.next.Add(framePace)
}

func envIntOr(name string, def int) int {
	if v, err := strconv.Atoi(os.Getenv(name)); err == nil {
		return v
	}
	return def
}

// TestMixerGlitchesOnGPU runs calls, started together, through the real
// filter chain on the GPU into one mixer each, in real time, from a source
// that paces reads as the WebSocket ingress buffer does. It counts the frames
// the mixer dropped or found missing once the filter has locked on, each a
// 20 ms skip or gap, and follows each call's delay from arrival to the mix.
func TestMixerGlitchesOnGPU(t *testing.T) {
	if os.Getenv("VOXLOCK_GLITCH") == "" {
		t.Skip("set VOXLOCK_GLITCH=1 and VOXLOCK_MODEL to run")
	}
	calls := envIntOr("VOXLOCK_GLITCH_CALLS", 32)
	frameMs := envIntOr("VOXLOCK_GLITCH_FRAME_MS", 40)
	playoutMs := envIntOr("VOXLOCK_GLITCH_PLAYOUT_MS", 80)
	measure := time.Duration(envIntOr("VOXLOCK_GLITCH_SECONDS", 15)) * time.Second
	warm := 6 * time.Second
	resync := os.Getenv("VOXLOCK_GLITCH_SRC") == "resync"

	install(t, Config{Model: modelPath(t), Int8: true, FrameMs: frameMs, PlayoutMs: playoutMs, GPU: true,
		GPUMaxCalls: envIntOr("VOXLOCK_GLITCH_GPU_CALLS", 64)})
	t.Logf("backend: %s", Backend())

	in := talker(t)
	pcm := make([]byte, 2*len(in))
	for i, v := range in {
		pcm[2*i], pcm[2*i+1] = byte(v), byte(uint16(v)>>8)
	}

	stop := make(chan struct{})
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	type call struct {
		m   *mixer.Mixer
		p   *mixer.Participant
		src *wsSource
	}
	cs := make([]call, calls)
	r := rand.New(rand.NewSource(1))
	start := time.Now().Add(100 * time.Millisecond)
	for i := range cs {
		src := &wsSource{
			pcm:    pcm,
			off:    r.Intn(len(in)/320) * 640,
			t0:     start.Add(time.Duration(r.Intn(20000)) * time.Microsecond),
			resync: resync,
			stop:   stop,
		}
		rd, err := audiofilter.Build(src, 16000, 16000, []audiofilter.Spec{{Type: Name}})
		if err != nil {
			t.Fatal(err)
		}
		m := mixer.New(log, 16000)
		cs[i] = call{m: m, p: m.AddParticipant("talker", rd, io.Discard), src: src}
		m.Start()
	}
	var once sync.Once
	cleanup := func() {
		once.Do(func() {
			close(stop)
			for _, c := range cs {
				c.m.Stop()
				c.m.RemoveParticipant("talker")
			}
		})
	}
	defer cleanup()

	// A call's delay is the audio that has arrived but not yet been mixed.
	delays := func() []time.Duration {
		now := time.Now()
		out := make([]time.Duration, calls)
		for i, c := range cs {
			read, _, _, _ := c.m.ParticipantFeed("talker")
			waiting := c.src.arrived(now) - int(c.src.dropped.Load()) - (int(read) - c.p.Queued())
			out[i] = time.Duration(waiting) * framePace
		}
		slices.Sort(out)
		return out
	}
	var d0, s0 []uint64
	var last []time.Duration
	for sec := 1; time.Until(start.Add(warm+measure)) > 0; sec++ {
		time.Sleep(time.Until(start.Add(time.Duration(sec) * time.Second)))
		last = delays()
		var lost, trimmed uint64
		for _, c := range cs {
			lost += c.p.Dropped() + c.p.Starved()
			trimmed += c.p.Trimmed()
		}
		t.Logf("%2ds: delay median %v, worst %v; so far %d frames dropped or missed, %d quiet ones trimmed",
			sec, last[calls/2], last[calls-1], lost, trimmed)
		if d0 == nil && time.Since(start) >= warm {
			d0, s0 = make([]uint64, calls), make([]uint64, calls)
			for i, c := range cs {
				d0[i], s0[i] = c.p.Dropped(), c.p.Starved()
			}
		}
	}
	var dropped, starved uint64
	worst, clean := uint64(0), 0
	for i, c := range cs {
		d, s := c.p.Dropped()-d0[i], c.p.Starved()-s0[i]
		dropped += d
		starved += s
		worst = max(worst, d+s)
		if d+s == 0 {
			clean++
		}
	}
	cleanup()
	st := CurrentStats()
	t.Logf("resync=%v calls=%d frame=%dms playout=%dms over %v: dropped=%d starved=%d (%.2f per call per 19 s), worst call %d, clean calls %d/%d, gpu streams %d",
		resync, calls, frameMs, playoutMs, measure, dropped, starved,
		float64(dropped+starved)/float64(calls)*19/measure.Seconds(), worst, clean, calls, st.GPUStreams)
	// A stray tick under full GPU load is tolerated; a call skipping
	// repeatedly is the fault.
	if worst > 1 {
		t.Errorf("a call lost %d frames to drops or starves (dropped %d, starved %d in all)", worst, dropped, starved)
	}
	if limit := time.Duration(playoutMs)*time.Millisecond + 300*time.Millisecond; last[calls-1] > limit {
		t.Errorf("a call's delay reached %v by the end, over %v", last[calls-1], limit)
	}
}
