package agent

import (
	"context"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"math"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/VoiceBlender/voiceblender/internal/providercfg"
	"github.com/gobwas/ws"
	"github.com/gobwas/ws/wsutil"
)

// elMock is an ElevenLabs Agents stand-in. After the client's initiation
// frame it sends opening, then forwards every later client text frame on
// frames until the client hangs up.
type elMock struct {
	url    string
	uri    chan string
	init   chan map[string]any
	frames chan map[string]any
	send   chan string
}

func newELMock(t *testing.T, opening ...string) *elMock {
	t.Helper()
	m := &elMock{
		uri:    make(chan string, 1),
		init:   make(chan map[string]any, 1),
		frames: make(chan map[string]any, 1024),
		send:   make(chan string, 16),
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		m.uri <- r.URL.RequestURI()
		conn, _, _, err := ws.UpgradeHTTP(r, w)
		if err != nil {
			return
		}
		defer conn.Close()
		data, _, err := wsutil.ReadClientData(conn)
		if err != nil {
			return
		}
		var first map[string]any
		_ = json.Unmarshal(data, &first)
		m.init <- first
		for _, msg := range opening {
			if err := wsutil.WriteServerText(conn, []byte(msg)); err != nil {
				return
			}
		}
		go func() {
			for msg := range m.send {
				if wsutil.WriteServerText(conn, []byte(msg)) != nil {
					return
				}
			}
		}()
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
				select {
				case m.frames <- f:
				default:
				}
			}
		}
	}))
	t.Cleanup(srv.Close)
	m.url = srv.URL
	return m
}

func (m *elMock) waitFrame(t *testing.T, match func(map[string]any) bool) map[string]any {
	t.Helper()
	deadline := time.After(3 * time.Second)
	for {
		select {
		case f := <-m.frames:
			if match(f) {
				return f
			}
		case <-deadline:
			t.Fatal("expected client frame not received")
			return nil
		}
	}
}

func elMetadata(conv, in, out string) string {
	return fmt.Sprintf(`{"type":"conversation_initiation_metadata","conversation_initiation_metadata_event":{"conversation_id":%q,"user_input_audio_format":%q,"agent_output_audio_format":%q}}`, conv, in, out)
}

func quietLog() *slog.Logger { return slog.New(slog.NewTextHandler(io.Discard, nil)) }

func startEL(t *testing.T, cfg providercfg.ElevenLabs, w io.Writer, opts Options, cb Callbacks) (*ElevenLabsSession, context.CancelFunc) {
	t.Helper()
	s := NewElevenLabs(cfg, quietLog())
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	done := make(chan struct{})
	go func() {
		defer close(done)
		_ = s.Start(ctx, silenceReader{}, w, "key", opts, cb)
	}()
	t.Cleanup(func() {
		cancel()
		<-done
	})
	return s, cancel
}

func TestElevenLabsInitiationPutsOverridesUnderAgent(t *testing.T) {
	m := newELMock(t)
	startEL(t, providercfg.ElevenLabs{BaseURL: m.url}, io.Discard, Options{
		AgentID:          "a",
		FirstMessage:     "Hi there",
		Language:         "es",
		DynamicVariables: map[string]string{"leg_id": "L1"},
	}, Callbacks{})

	var got map[string]any
	select {
	case got = <-m.init:
	case <-time.After(3 * time.Second):
		t.Fatal("no initiation frame")
	}
	if got["type"] != "conversation_initiation_client_data" {
		t.Fatalf("first frame type = %v", got["type"])
	}
	override, _ := got["conversation_config_override"].(map[string]any)
	if _, ok := override["language"]; ok {
		t.Errorf("language must not be a top-level override: %v", override)
	}
	agent, _ := override["agent"].(map[string]any)
	if agent["first_message"] != "Hi there" || agent["language"] != "es" {
		t.Errorf("agent override = %v", agent)
	}
	dv, _ := got["dynamic_variables"].(map[string]any)
	if dv["leg_id"] != "L1" {
		t.Errorf("dynamic_variables = %v", dv)
	}
}

func TestElevenLabsInitiationSentWithoutOverrides(t *testing.T) {
	m := newELMock(t)
	startEL(t, providercfg.ElevenLabs{BaseURL: m.url}, io.Discard, Options{AgentID: "a"}, Callbacks{})
	select {
	case got := <-m.init:
		if got["type"] != "conversation_initiation_client_data" {
			t.Fatalf("first frame = %v, want conversation_initiation_client_data", got)
		}
		if _, ok := got["conversation_config_override"]; ok {
			t.Errorf("unexpected override: %v", got)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("no initiation frame")
	}
}

func TestElevenLabsURLHonoursDisableLogging(t *testing.T) {
	m := newELMock(t)
	startEL(t, providercfg.ElevenLabs{BaseURL: m.url, DisableLogging: true}, io.Discard, Options{AgentID: "agent 1"}, Callbacks{})
	select {
	case u := <-m.uri:
		if !strings.Contains(u, "agent_id=agent+1") || !strings.Contains(u, "enable_logging=false") {
			t.Errorf("URI = %q", u)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("no request")
	}
}

func TestElevenLabsMetadataReportsConversationID(t *testing.T) {
	m := newELMock(t, elMetadata("conv-42", "pcm_16000", "pcm_16000"))
	got := make(chan string, 1)
	s, _ := startEL(t, providercfg.ElevenLabs{BaseURL: m.url}, io.Discard, Options{AgentID: "a"},
		Callbacks{OnConnected: func(id string) { got <- id }})
	select {
	case id := <-got:
		if id != "conv-42" {
			t.Fatalf("OnConnected(%q), want conv-42", id)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("OnConnected not called")
	}
	if s.ConversationID() != "conv-42" {
		t.Errorf("ConversationID() = %q", s.ConversationID())
	}
}

func TestElevenLabsKeepsFrameSentWithHandshake(t *testing.T) {
	url := speakFirstServer(t, ws.OpText, []byte(elMetadata("conv-first", "pcm_16000", "pcm_16000")))
	got := make(chan string, 1)
	cb := Callbacks{OnConnected: func(s string) { got <- s }}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	go NewElevenLabs(providercfg.ElevenLabs{BaseURL: strings.Replace(url, "ws://", "http://", 1)}, quietLog()).
		Start(ctx, silenceReader{}, io.Discard, "key", Options{AgentID: "a"}, cb)
	waitText(t, got, "conv-first")
}

// pcmSink collects written PCM.
type pcmSink struct {
	mu  sync.Mutex
	buf []byte
}

func (p *pcmSink) Write(b []byte) (int, error) {
	p.mu.Lock()
	p.buf = append(p.buf, b...)
	p.mu.Unlock()
	return len(b), nil
}

func (p *pcmSink) Len() int {
	p.mu.Lock()
	defer p.mu.Unlock()
	return len(p.buf)
}

func tonePCM(rate int, d time.Duration) []byte {
	n := int(int64(rate) * int64(d) / int64(time.Second))
	out := make([]byte, n*2)
	for i := 0; i < n; i++ {
		v := 0.3 * math.Sin(2*math.Pi*440*float64(i)/float64(rate))
		binary.LittleEndian.PutUint16(out[i*2:], uint16(int16(v*32767)))
	}
	return out
}

func TestElevenLabsDownlinkConvertsToPCM16k(t *testing.T) {
	const speech = 500 * time.Millisecond
	cases := []struct {
		format string
		data   func() []byte
	}{
		{"pcm_16000", func() []byte { return tonePCM(16000, speech) }},
		{"pcm_44100", func() []byte { return tonePCM(44100, speech) }},
		{"pcm_24000", func() []byte { return tonePCM(24000, speech) }},
		{"ulaw_8000", func() []byte {
			return ulawEncodeInPlace(tonePCM(8000, speech))
		}},
	}
	for _, tc := range cases {
		t.Run(tc.format, func(t *testing.T) {
			audio := fmt.Sprintf(`{"type":"audio","audio_event":{"audio_base_64":%q,"event_id":1}}`,
				base64.StdEncoding.EncodeToString(tc.data()))
			m := newELMock(t, elMetadata("c", "pcm_16000", tc.format), audio)
			sink := &pcmSink{}
			startEL(t, providercfg.ElevenLabs{BaseURL: m.url}, sink, Options{AgentID: "a"}, Callbacks{})

			want := int(16000*speech/time.Second) * 2
			deadline := time.Now().Add(3 * time.Second)
			for sink.Len() < want*95/100 && time.Now().Before(deadline) {
				time.Sleep(10 * time.Millisecond)
			}
			time.Sleep(50 * time.Millisecond)
			if got := sink.Len(); math.Abs(float64(got-want)) > float64(want)*0.05 {
				t.Fatalf("wrote %d bytes of 16 kHz PCM, want ~%d", got, want)
			}
		})
	}
}

func TestElevenLabsUplinkMatchesInputFormat(t *testing.T) {
	cases := []struct {
		format     string
		frameBytes int // per 20 ms of 16 kHz input
	}{
		{"pcm_16000", 640},
		{"pcm_8000", 320},
		{"pcm_44100", 1764},
		{"ulaw_8000", 160},
	}
	for _, tc := range cases {
		t.Run(tc.format, func(t *testing.T) {
			m := newELMock(t, elMetadata("c", tc.format, "pcm_16000"))
			startEL(t, providercfg.ElevenLabs{BaseURL: m.url}, io.Discard, Options{AgentID: "a"}, Callbacks{})

			const frames = 10
			total := 0
			for i := 0; i < frames; i++ {
				f := m.waitFrame(t, func(f map[string]any) bool { _, ok := f["user_audio_chunk"]; return ok })
				b, err := base64.StdEncoding.DecodeString(f["user_audio_chunk"].(string))
				if err != nil {
					t.Fatal(err)
				}
				total += len(b)
			}
			want := frames * tc.frameBytes
			if math.Abs(float64(total-want)) > float64(want)*0.05 {
				t.Fatalf("sent %d bytes over %d frames, want ~%d", total, frames, want)
			}
		})
	}
}

func TestElevenLabsInjectMessageSendsContextualUpdate(t *testing.T) {
	m := newELMock(t, elMetadata("c", "pcm_16000", "pcm_16000"))
	connected := make(chan struct{}, 1)
	s, _ := startEL(t, providercfg.ElevenLabs{BaseURL: m.url}, io.Discard, Options{AgentID: "a"},
		Callbacks{OnConnected: func(string) { connected <- struct{}{} }})
	select {
	case <-connected:
	case <-time.After(3 * time.Second):
		t.Fatal("not connected")
	}
	if err := s.InjectMessage(context.Background(), "order 12345"); err != nil {
		t.Fatalf("InjectMessage: %v", err)
	}
	f := m.waitFrame(t, func(f map[string]any) bool { return f["type"] == "contextual_update" })
	if f["text"] != "order 12345" {
		t.Errorf("contextual_update = %v", f)
	}
}

func TestElevenLabsInjectMessageWhenStopped(t *testing.T) {
	s := NewElevenLabs(providercfg.ElevenLabs{}, quietLog())
	if err := s.InjectMessage(context.Background(), "x"); err == nil || err == ErrNotSupported {
		t.Fatalf("InjectMessage on idle session = %v, want not-running error", err)
	}
}

func TestElevenLabsRejectsClientToolCalls(t *testing.T) {
	m := newELMock(t,
		elMetadata("c", "pcm_16000", "pcm_16000"),
		`{"type":"client_tool_call","client_tool_call":{"tool_name":"silent","tool_call_id":"t0","parameters":{},"expects_response":false}}`,
		`{"type":"client_tool_call","client_tool_call":{"tool_name":"lookup","tool_call_id":"t1","parameters":{},"expects_response":true}}`,
	)
	startEL(t, providercfg.ElevenLabs{BaseURL: m.url}, io.Discard, Options{AgentID: "a"}, Callbacks{})
	f := m.waitFrame(t, func(f map[string]any) bool { return f["type"] == "client_tool_result" })
	if f["tool_call_id"] != "t1" || f["is_error"] != true {
		t.Errorf("client_tool_result = %v", f)
	}
}
