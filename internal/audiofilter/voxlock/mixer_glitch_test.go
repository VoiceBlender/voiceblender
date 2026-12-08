//go:build cuda

package voxlock

import (
	"io"
	"log/slog"
	"math/rand"
	"os"
	"strconv"
	"sync"
	"testing"
	"time"

	"github.com/VoiceBlender/voiceblender/internal/audiofilter"
	"github.com/VoiceBlender/voiceblender/internal/mixer"
)

// pacedSource delivers 20 ms of audio on its own real-time clock, as a network
// leg does. With fill set a Read blocks until p is full, as the WebSocket
// ingress buffer does; otherwise it returns at most what one frame has left.
type pacedSource struct {
	pcm   []byte
	off   int
	next  time.Time
	rest  []byte
	frame int
	fill  bool
	stop  <-chan struct{}
}

func (s *pacedSource) Read(p []byte) (int, error) {
	if !s.fill {
		return s.read(p)
	}
	n := 0
	for n < len(p) {
		m, err := s.read(p[n:])
		if err != nil {
			return n, err
		}
		n += m
	}
	return n, nil
}

func (s *pacedSource) read(p []byte) (int, error) {
	if len(s.rest) == 0 {
		if d := time.Until(s.next); d > 0 {
			select {
			case <-time.After(d):
			case <-s.stop:
				return 0, io.EOF
			}
		}
		s.next = s.next.Add(20 * time.Millisecond)
		if s.off+s.frame > len(s.pcm) {
			s.off = 0
		}
		s.rest = s.pcm[s.off : s.off+s.frame]
		s.off += s.frame
	}
	n := copy(p, s.rest)
	s.rest = s.rest[n:]
	return n, nil
}

func envIntOr(name string, def int) int {
	if v, err := strconv.Atoi(os.Getenv(name)); err == nil {
		return v
	}
	return def
}

// TestMixerGlitchesOnGPU runs calls through the real filter chain on the GPU
// into one mixer each, in real time, and counts the frames the mixer dropped or
// found missing once the filter has locked on. Each is a 20 ms skip or gap.
func TestMixerGlitchesOnGPU(t *testing.T) {
	if os.Getenv("VOXLOCK_GLITCH") == "" {
		t.Skip("set VOXLOCK_GLITCH=1 and VOXLOCK_MODEL to run")
	}
	calls := envIntOr("VOXLOCK_GLITCH_CALLS", 32)
	frameMs := envIntOr("VOXLOCK_GLITCH_FRAME_MS", 40)
	measure := time.Duration(envIntOr("VOXLOCK_GLITCH_SECONDS", 15)) * time.Second
	warm := 6 * time.Second
	fill := os.Getenv("VOXLOCK_GLITCH_SRC") != "frame"

	install(t, Config{Model: modelPath(t), Int8: true, FrameMs: frameMs, GPU: true, GPUMaxCalls: envIntOr("VOXLOCK_GLITCH_GPU_CALLS", 64)})
	t.Logf("backend: %s", Backend())

	in := talker(t)
	pcm := make([]byte, 2*len(in))
	for i, v := range in {
		pcm[2*i], pcm[2*i+1] = byte(v), byte(uint16(v)>>8)
	}

	stop := make(chan struct{})
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	type call struct {
		m *mixer.Mixer
		p *mixer.Participant
	}
	cs := make([]call, calls)
	r := rand.New(rand.NewSource(1))
	start := time.Now().Add(100 * time.Millisecond)
	for i := range cs {
		src := &pacedSource{
			pcm:   pcm,
			off:   r.Intn(len(in)/320) * 640,
			next:  start.Add(time.Duration(r.Intn(20000)) * time.Microsecond),
			frame: 640,
			fill:  fill,
			stop:  stop,
		}
		rd, err := audiofilter.Build(src, 16000, 16000, []audiofilter.Spec{{Type: Name}})
		if err != nil {
			t.Fatal(err)
		}
		m := mixer.New(log, 16000)
		cs[i] = call{m: m, p: m.AddParticipant("talker", rd, io.Discard)}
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

	time.Sleep(time.Until(start.Add(warm)))
	d0, s0 := make([]uint64, calls), make([]uint64, calls)
	for i, c := range cs {
		d0[i], s0[i] = c.p.Dropped(), c.p.Starved()
	}
	time.Sleep(measure)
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
	t.Logf("fill=%v calls=%d frame=%dms over %v: dropped=%d starved=%d (%.2f per call per 19 s), worst call %d, clean calls %d/%d, gpu streams %d",
		fill, calls, frameMs, measure, dropped, starved,
		float64(dropped+starved)/float64(calls)*19/measure.Seconds(), worst, clean, calls, st.GPUStreams)
	// A stray tick under full GPU load is tolerated; a call skipping
	// repeatedly is the fault.
	if worst > 1 {
		t.Errorf("a call lost %d frames to drops or starves (dropped %d, starved %d in all)", worst, dropped, starved)
	}
}
