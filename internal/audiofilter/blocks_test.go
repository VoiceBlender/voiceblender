package audiofilter

import (
	"io"
	"testing"
)

// fillSource behaves like the WebSocket ingress buffer: a Read blocks until p
// is full. waiting fires each time it has run out and needs the next frame.
type fillSource struct {
	in      chan []byte
	waiting chan struct{}
	rest    []byte
}

func (s *fillSource) Read(p []byte) (int, error) {
	n := 0
	for n < len(p) {
		if len(s.rest) == 0 {
			s.waiting <- struct{}{}
			b, ok := <-s.in
			if !ok {
				if n > 0 {
					return n, nil
				}
				return 0, io.EOF
			}
			s.rest = b
		}
		m := copy(p[n:], s.rest)
		s.rest = s.rest[m:]
		n += m
	}
	return n, nil
}

// TestReaderReleasesEachBlockOnTime: a 40 ms block is released as soon as its
// second 20 ms frame arrives, never held back for part of a third. Holding it
// back made a source that fills its buffer release two blocks at once now and
// then, which the mixer cut down to its queue depth.
func TestReaderReleasesEachBlockOnTime(t *testing.T) {
	const frame = 320 // 20 ms at 16 kHz
	Register("block40", Descriptor{RequiredRate: 16000, FrameSamples: 2 * frame,
		New: func(int, Params) (Stage, error) { return &gainStage{gain: 1}, nil }})
	defer Unregister("block40")

	src := &fillSource{in: make(chan []byte), waiting: make(chan struct{})}
	r, err := Build(src, 16000, 16000, []Spec{{Type: "block40"}})
	if err != nil {
		t.Fatal(err)
	}
	if got := r.BlockMs(); got != 40 {
		t.Fatalf("BlockMs = %d, want 40", got)
	}

	got := make(chan int, 1)
	go func() {
		total := 0
		buf := make([]byte, 2*frame)
		for {
			n, err := r.Read(buf)
			total += n
			select {
			case <-got:
			default:
			}
			got <- total
			if err != nil {
				return
			}
		}
	}()

	frameBytes := make([]byte, 2*frame)
	released := 0
	for k := 0; k < 200; k++ {
		<-src.waiting
		select {
		case released = <-got:
		default:
		}
		if want := (k / 2) * 4 * frame; released != want {
			t.Fatalf("after %d frames in, %d bytes out, want %d", k, released, want)
		}
		src.in <- frameBytes
	}
	close(src.in)
}

func TestReaderBlockMsFollowsTheChain(t *testing.T) {
	Register("block80", Descriptor{RequiredRate: 16000, FrameSamples: 1280,
		New: func(int, Params) (Stage, error) { return &gainStage{gain: 1}, nil }})
	defer Unregister("block80")

	src := &chunkSource{data: toBytes(tone(32000, 16000, 440, 8000)), n: 640}
	r, err := Build(src, 16000, 16000, nil)
	if err != nil {
		t.Fatal(err)
	}
	if got := r.BlockMs(); got != 20 {
		t.Fatalf("empty chain BlockMs = %d, want 20", got)
	}
	if err := r.SetFilters([]Spec{{Type: "block80"}}); err != nil {
		t.Fatal(err)
	}
	readAll(t, r, 640)
	if got := r.BlockMs(); got != 80 {
		t.Errorf("BlockMs after the change = %d, want 80", got)
	}
}

type playoutStage struct {
	gainStage
	ms int
}

func (s *playoutStage) PlayoutMs() int { return s.ms }

// TestReaderPlayoutMsFollowsTheChain: the Reader reports the largest lead any
// stage asks for, and follows a mid-call chain change.
func TestReaderPlayoutMsFollowsTheChain(t *testing.T) {
	for name, ms := range map[string]int{"lead40": 40, "lead80": 80} {
		Register(name, Descriptor{New: func(int, Params) (Stage, error) {
			return &playoutStage{gainStage: gainStage{gain: 1}, ms: ms}, nil
		}})
		defer Unregister(name)
	}

	src := &chunkSource{data: toBytes(tone(32000, 16000, 440, 8000)), n: 640}
	r, err := Build(src, 16000, 16000, []Spec{{Type: "lead40"}})
	if err != nil {
		t.Fatal(err)
	}
	if got := r.PlayoutMs(); got != 40 {
		t.Fatalf("PlayoutMs = %d, want 40", got)
	}
	if err := r.SetFilters([]Spec{{Type: "lead80"}, {Type: "lead40"}}); err != nil {
		t.Fatal(err)
	}
	readAll(t, r, 640)
	if got := r.PlayoutMs(); got != 80 {
		t.Errorf("PlayoutMs after the change = %d, want 80", got)
	}
}
