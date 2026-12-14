//go:build integration

package integration

import (
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"

	"github.com/VoiceBlender/voiceblender/internal/config"
	"github.com/VoiceBlender/voiceblender/internal/events"
	"github.com/VoiceBlender/voiceblender/internal/providercfg"
	"github.com/gobwas/ws"
	"github.com/gobwas/ws/wsutil"
)

// elAgentMock is an ElevenLabs Agents stand-in that announces the given audio
// formats and records every client text frame.
type elAgentMock struct {
	url string

	mu     sync.Mutex
	frames []map[string]any
}

func newELAgentMock(t *testing.T, inFormat, outFormat string) *elAgentMock {
	t.Helper()
	m := &elAgentMock{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, _, _, err := ws.UpgradeHTTP(r, w)
		if err != nil {
			return
		}
		defer conn.Close()
		meta := fmt.Sprintf(`{"type":"conversation_initiation_metadata","conversation_initiation_metadata_event":{"conversation_id":"conv-el-it","user_input_audio_format":%q,"agent_output_audio_format":%q}}`, inFormat, outFormat)
		first := true
		for {
			data, op, err := wsutil.ReadClientData(conn)
			if err != nil {
				return
			}
			if op != ws.OpText {
				continue
			}
			var f map[string]any
			if json.Unmarshal(data, &f) == nil {
				m.mu.Lock()
				m.frames = append(m.frames, f)
				m.mu.Unlock()
			}
			if first {
				first = false
				if err := wsutil.WriteServerText(conn, []byte(meta)); err != nil {
					return
				}
			}
		}
	}))
	t.Cleanup(srv.Close)
	m.url = srv.URL
	return m
}

func (m *elAgentMock) find(match func(map[string]any) bool) []map[string]any {
	m.mu.Lock()
	defer m.mu.Unlock()
	var out []map[string]any
	for _, f := range m.frames {
		if match(f) {
			out = append(out, f)
		}
	}
	return out
}

func startELAgentCall(t *testing.T, name, inFormat, outFormat string) (legURL, legID string, instA *testInstance, mock *elAgentMock) {
	t.Helper()
	mock = newELAgentMock(t, inFormat, outFormat)
	instA = newTestInstanceWithOpts(t, name+"-a", func(c *config.Config) {
		c.ElevenLabsAPIKey = "el-test-key"
		c.ElevenLabs = providercfg.ElevenLabs{BaseURL: mock.url}
	})
	instB := newTestInstance(t, name+"-b")
	legID, _ = establishCall(t, instA, instB)
	legURL = fmt.Sprintf("%s/v1/legs/%s", instA.baseURL(), legID)

	resp := httpPost(t, legURL+"/agent/elevenlabs", map[string]any{"agent_id": "agent-it", "language": "pl"})
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("attach agent: status %d", resp.StatusCode)
	}
	return legURL, legID, instA, mock
}

// TestAgent_ElevenLabsConnectedAndMessage: agent.connected carries the
// conversation ID from the nested metadata event, and /agent/message reaches
// the agent as a contextual_update.
func TestAgent_ElevenLabsConnectedAndMessage(t *testing.T) {
	legURL, legID, instA, mock := startELAgentCall(t, "el-msg", "pcm_16000", "pcm_16000")

	ev := instA.collector.waitForMatch(t, events.AgentConnected, forLeg(legID), 5*time.Second)
	if d, ok := ev.Data.(*events.AgentConnectedData); !ok || d.ConversationID != "conv-el-it" {
		t.Fatalf("agent.connected data = %#v", ev.Data)
	}

	initFrames := mock.find(func(f map[string]any) bool { return f["type"] == "conversation_initiation_client_data" })
	if len(initFrames) != 1 {
		t.Fatalf("got %d initiation frames, want 1", len(initFrames))
	}
	override, _ := initFrames[0]["conversation_config_override"].(map[string]any)
	if agent, _ := override["agent"].(map[string]any); agent["language"] != "pl" {
		t.Errorf("language override = %v, want under conversation_config_override.agent", override)
	}

	resp := httpPost(t, legURL+"/agent/message", map[string]any{"message": "order 12345"})
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("agent message: status %d", resp.StatusCode)
	}
	waitForCond(t, 5*time.Second, "contextual_update at the agent", func() bool {
		return len(mock.find(func(f map[string]any) bool {
			return f["type"] == "contextual_update" && f["text"] == "order 12345"
		})) == 1
	})

	httpDelete(t, legURL+"/agent").Body.Close()
}

// TestAgent_ElevenLabsUlawInput: an agent configured for ulaw_8000 input gets
// μ-law at 8 kHz (160 bytes per 20 ms), not 16 kHz PCM.
func TestAgent_ElevenLabsUlawInput(t *testing.T) {
	legURL, _, _, mock := startELAgentCall(t, "el-ulaw", "ulaw_8000", "pcm_16000")

	isChunk := func(f map[string]any) bool { _, ok := f["user_audio_chunk"]; return ok }
	waitForCond(t, 5*time.Second, "uplink audio", func() bool { return len(mock.find(isChunk)) >= 25 })

	chunks := mock.find(isChunk)
	total := 0
	for _, f := range chunks {
		b, err := base64.StdEncoding.DecodeString(f["user_audio_chunk"].(string))
		if err != nil {
			t.Fatal(err)
		}
		total += len(b)
	}
	if avg := float64(total) / float64(len(chunks)); avg < 150 || avg > 170 {
		t.Fatalf("average uplink chunk = %.1f bytes, want ~160 (ulaw_8000, 20 ms)", avg)
	}

	httpDelete(t, legURL+"/agent").Body.Close()
}
