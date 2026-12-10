//go:build integration

package integration

import (
	"context"
	"encoding/binary"
	"fmt"
	"net"
	"net/http"
	"sort"
	"sync"
	"testing"
	"time"

	"github.com/VoiceBlender/voiceblender/internal/audiofilter"
	"github.com/VoiceBlender/voiceblender/internal/events"
	"github.com/gobwas/ws"
	"github.com/gobwas/ws/wsutil"
)

type passStage struct{}

func (passStage) Process([]int16) {}
func (passStage) Close() error    { return nil }

// TestAudioFilters_BlockFilterKeepsWSAudioWhole runs a WebSocket leg through a
// filter with 40 ms blocks, as voxlock uses, and checks the mixer neither
// drops nor misses a frame of it. The chain once read the WS ingress buffer
// in reads longer than a block, which released two blocks at once every
// couple of seconds: a 20 ms skip and a 20 ms gap each time.
func TestAudioFilters_BlockFilterKeepsWSAudioWhole(t *testing.T) {
	audiofilter.Register("block40", audiofilter.Descriptor{
		Unique: true, Rates: []int{16000}, FrameSamples: 640,
		New: func(int, audiofilter.Params) (audiofilter.Stage, error) { return passStage{}, nil },
	})
	t.Cleanup(func() { audiofilter.Unregister("block40") })

	inst := newTestInstance(t, "block-filter")
	const roomID = "block-filter-room"
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	conn, err := wsDial(ctx, "ws://"+inst.httpAddr+"/v1/legs/websocket?sample_rate=16000&wire_format=binary&room_id="+roomID)
	if err != nil {
		t.Fatalf("dial: %v", err)
	}
	defer conn.Close()

	legID := inst.collector.waitForMatch(t, events.LegRinging, nil, 2*time.Second).Data.GetLegID()
	inst.collector.waitForMatch(t, events.LegJoinedRoom, func(e events.Event) bool {
		return e.Data.GetLegID() == legID
	}, 2*time.Second)

	stop := make(chan struct{})
	defer close(stop)
	go func() {
		frame := make([]byte, 640)
		for i := 0; i < 320; i++ {
			binary.LittleEndian.PutUint16(frame[i*2:], uint16(int16(6000)))
		}
		ticker := time.NewTicker(20 * time.Millisecond)
		defer ticker.Stop()
		for {
			select {
			case <-stop:
				return
			case <-ticker.C:
			}
			if err := wsutil.WriteClientBinary(conn, frame); err != nil {
				return
			}
		}
	}()

	put := httpPut(t, fmt.Sprintf("%s/v1/legs/%s/filters", inst.baseURL(), legID),
		map[string]any{"filters": []map[string]any{{"type": "block40"}}})
	if put.StatusCode != http.StatusOK {
		t.Fatalf("set filters: status %d", put.StatusCode)
	}
	time.Sleep(time.Second)

	rm, ok := inst.roomMgr.Get(roomID)
	if !ok {
		t.Fatalf("room %s not found", roomID)
	}
	feed := func() (uint64, uint64) {
		_, starved, _, ok := rm.Mixer().ParticipantFeed(legID)
		dropped, ok2 := rm.Mixer().ParticipantDropped(legID)
		if !ok || !ok2 {
			t.Fatalf("leg %s is not a mixer participant", legID)
		}
		return starved, dropped
	}
	s0, d0 := feed()
	time.Sleep(8 * time.Second)
	s1, d1 := feed()
	starved, dropped := s1-s0, d1-d0
	t.Logf("over 8 s (400 ticks): %d starved, %d dropped", starved, dropped)
	// One tick of slack for scheduling noise on a loaded machine.
	if starved+dropped > 1 {
		t.Errorf("mixer starved %d and dropped %d frames of a 40 ms block filter", starved, dropped)
	}
}

// stallStage holds every 50th 20 ms block up for 100 ms, as a filter waiting on
// a busy GPU now and then does, and asks for a 120 ms playout lead.
type stallStage struct{ n int }

func (s *stallStage) Process([]int16) {
	if s.n++; s.n%50 == 0 {
		time.Sleep(100 * time.Millisecond)
	}
}
func (*stallStage) Close() error   { return nil }
func (*stallStage) PlayoutMs() int { return 120 }

// TestAudioFilters_StallingFilterKeepsLatencyFlat measures, as a voicebot
// would, how long a WebSocket leg's speech takes to reach another leg in the
// room while its filter stalls for 100 ms every second. Each stall once stayed
// on as latency, which climbed by 100 ms a second up to the ingress buffer's
// second. Now the leg reads through its backlog after a stall and the mixer
// plays it a lead behind, so the delay holds still and nothing is lost.
func TestAudioFilters_StallingFilterKeepsLatencyFlat(t *testing.T) {
	audiofilter.Register("stall100", audiofilter.Descriptor{
		Unique: true, Rates: []int{16000}, FrameSamples: 320,
		New: func(int, audiofilter.Params) (audiofilter.Stage, error) { return &stallStage{}, nil },
	})
	t.Cleanup(func() { audiofilter.Unregister("stall100") })

	inst := newTestInstance(t, "stall-filter")
	const roomID = "stall-filter-room"
	dial := func(other string) (net.Conn, string) {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		conn, err := wsDial(ctx, "ws://"+inst.httpAddr+"/v1/legs/websocket?sample_rate=16000&wire_format=binary&room_id="+roomID)
		if err != nil {
			t.Fatalf("dial: %v", err)
		}
		t.Cleanup(func() { conn.Close() })
		legID := inst.collector.waitForMatch(t, events.LegJoinedRoom, func(e events.Event) bool {
			return e.Data.GetLegID() != other
		}, 2*time.Second).Data.GetLegID()
		return conn, legID
	}
	talker, talkerID := dial("")
	listener, _ := dial(talkerID)

	put := httpPut(t, fmt.Sprintf("%s/v1/legs/%s/filters", inst.baseURL(), talkerID),
		map[string]any{"filters": []map[string]any{{"type": "stall100"}}})
	if put.StatusCode != http.StatusOK {
		t.Fatalf("set filters: status %d", put.StatusCode)
	}

	// The talker sends silence with a loud frame every 500 ms; the listener
	// times each one's arrival.
	var mu sync.Mutex
	var sent []time.Time
	stop := make(chan struct{})
	defer close(stop)
	go func() {
		quiet := make([]byte, 640)
		loud := make([]byte, 640)
		for i := 0; i < 320; i++ {
			binary.LittleEndian.PutUint16(loud[i*2:], uint16(int16(12000)))
		}
		silent := make([]byte, 640)
		go func() {
			tk := time.NewTicker(20 * time.Millisecond)
			defer tk.Stop()
			for {
				select {
				case <-stop:
					return
				case <-tk.C:
				}
				if wsutil.WriteClientBinary(listener, silent) != nil {
					return
				}
			}
		}()
		tk := time.NewTicker(20 * time.Millisecond)
		defer tk.Stop()
		for i := 1; ; i++ {
			select {
			case <-stop:
				return
			case <-tk.C:
			}
			frame := quiet
			if i%25 == 0 {
				frame = loud
				mu.Lock()
				sent = append(sent, time.Now())
				mu.Unlock()
			}
			if wsutil.WriteClientBinary(talker, frame) != nil {
				return
			}
		}
	}()

	rm, ok := inst.roomMgr.Get(roomID)
	if !ok {
		t.Fatalf("room %s not found", roomID)
	}
	lost := func() uint64 {
		_, starved, _, ok := rm.Mixer().ParticipantFeed(talkerID)
		dropped, ok2 := rm.Mixer().ParticipantDropped(talkerID)
		if !ok || !ok2 {
			t.Fatalf("leg %s is not a mixer participant", talkerID)
		}
		return starved + dropped
	}
	var lost0 uint64
	var delays []time.Duration
	heard := 0
	deadline := time.Now().Add(14 * time.Second)
	inMarker := false
	for time.Now().Before(deadline) {
		listener.SetReadDeadline(time.Now().Add(time.Second))
		data, op, err := wsutil.ReadServerData(listener)
		if err != nil {
			t.Fatalf("listener read: %v", err)
		}
		if op != ws.OpBinary {
			continue
		}
		at := time.Now()
		loud := false
		for i := 0; i+1 < len(data); i += 2 {
			if v := int16(binary.LittleEndian.Uint16(data[i:])); v > 6000 || v < -6000 {
				loud = true
				break
			}
		}
		if loud && !inMarker {
			mu.Lock()
			if heard < len(sent) {
				delays = append(delays, at.Sub(sent[heard]))
			}
			mu.Unlock()
			heard++
			if heard == 5 {
				lost0 = lost()
			}
		}
		inMarker = loud
	}

	// The first seconds cover the filter change and the lead building up.
	if len(delays) < 20 {
		t.Fatalf("heard %d markers, want at least 20", len(delays))
	}
	early, late := append([]time.Duration(nil), delays[4:9]...), append([]time.Duration(nil), delays[len(delays)-5:]...)
	sort.Slice(early, func(i, j int) bool { return early[i] < early[j] })
	sort.Slice(late, func(i, j int) bool { return late[i] < late[j] })
	t.Logf("delays: %v", delays)
	t.Logf("median delay after the lead is built %v, at the end %v", early[2], late[2])
	if late[2]-early[2] > 60*time.Millisecond {
		t.Errorf("the delay climbed from %v to %v while the filter stalled", early[2], late[2])
	}
	if late[2] > 400*time.Millisecond {
		t.Errorf("delay at the end %v, want it near the 120 ms lead", late[2])
	}
	if n := lost() - lost0; n > 1 {
		t.Errorf("the mixer dropped or missed %d frames of the talker while the filter stalled", n)
	}
}
