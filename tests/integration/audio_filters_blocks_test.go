//go:build integration

package integration

import (
	"context"
	"encoding/binary"
	"fmt"
	"net/http"
	"testing"
	"time"

	"github.com/VoiceBlender/voiceblender/internal/audiofilter"
	"github.com/VoiceBlender/voiceblender/internal/events"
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
