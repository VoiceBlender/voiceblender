package agent

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/VoiceBlender/voiceblender/internal/mixer"
	"github.com/VoiceBlender/voiceblender/internal/providercfg"
	"github.com/VoiceBlender/voiceblender/internal/wsutilx"
	"github.com/gobwas/ws"
	"github.com/gobwas/ws/wsutil"
	"github.com/zaf/g711"
)

const (
	frameBytes = 640 // 320 samples × 2 bytes (16-bit PCM at 16kHz, 20ms)

	// elMetadataWait bounds how long uplink audio is dropped while waiting for
	// the server to announce its audio formats.
	elMetadataWait = 2 * time.Second
)

var errAgentNotRunning = errors.New("agent session not running")

// elFormat is an ElevenLabs Agents audio format such as pcm_16000 or ulaw_8000.
type elFormat struct {
	rate int
	ulaw bool
}

var elDefaultFormat = elFormat{rate: 16000}

func parseELFormat(s string) (elFormat, bool) {
	if s == "ulaw_8000" {
		return elFormat{rate: 8000, ulaw: true}, true
	}
	if rest, ok := strings.CutPrefix(s, "pcm_"); ok {
		if n, err := strconv.Atoi(rest); err == nil && n >= 8000 && n <= 48000 {
			return elFormat{rate: n}, true
		}
	}
	return elFormat{}, false
}

func (s *ElevenLabsSession) resolveFormat(name, dir string) elFormat {
	if name == "" {
		return elDefaultFormat
	}
	f, ok := parseELFormat(name)
	if !ok {
		s.log.Warn("agent unsupported audio format, assuming pcm_16000", "direction", dir, "format", name)
		return elDefaultFormat
	}
	return f
}

// ulawEncodeInPlace encodes s16le PCM to μ-law within the same buffer.
func ulawEncodeInPlace(pcm []byte) []byte {
	n := len(pcm) / 2
	for i := 0; i < n; i++ {
		pcm[i] = g711.EncodeUlawFrame(int16(binary.LittleEndian.Uint16(pcm[i*2:])))
	}
	return pcm[:n]
}

// fromELDownlink converts agent audio in format f to 16 kHz s16le PCM.
func fromELDownlink(rs *mixer.PCMResampler, f elFormat, data []byte) []byte {
	if f.ulaw {
		pcm := make([]byte, len(data)*2)
		for i, b := range data {
			binary.LittleEndian.PutUint16(pcm[i*2:], uint16(g711.DecodeUlawFrame(b)))
		}
		data = pcm
	}
	return rs.ResampleBytes(data)
}

// ElevenLabsSession manages a WebSocket connection to the ElevenLabs ConvAI API.
type ElevenLabsSession struct {
	mu             sync.Mutex
	running        bool
	cancel         context.CancelFunc
	conversationID string
	lw             *wsutilx.LockedWriter
	cfg            providercfg.ElevenLabs
	log            *slog.Logger
}

func NewElevenLabs(cfg providercfg.ElevenLabs, log *slog.Logger) *ElevenLabsSession {
	return &ElevenLabsSession{cfg: cfg, log: log}
}

// Start dials the ElevenLabs ConvAI WebSocket and streams audio bidirectionally.
// reader provides 16kHz 16-bit PCM mono (what humans say).
// writer receives 16kHz 16-bit PCM mono (agent's spoken audio).
// Blocks until the context is cancelled or an error occurs.
func (s *ElevenLabsSession) Start(ctx context.Context, reader io.Reader, writer io.Writer, apiKey string, opts Options, cb Callbacks) error {
	s.mu.Lock()
	if s.running {
		s.mu.Unlock()
		return nil
	}
	ctx, cancel := context.WithCancel(ctx)
	s.cancel = cancel
	s.running = true
	s.mu.Unlock()

	defer func() {
		s.mu.Lock()
		s.running = false
		s.cancel = nil
		s.lw = nil
		s.mu.Unlock()
		if cb.OnDisconnected != nil {
			cb.OnDisconnected()
		}
	}()

	dialer := ws.Dialer{
		Header: ws.HandshakeHeaderHTTP{
			"xi-api-key": []string{apiKey},
		},
	}

	u := s.cfg.WSBase() + "/v1/convai/conversation?agent_id=" + url.QueryEscape(opts.AgentID)
	if s.cfg.DisableLogging {
		u += "&enable_logging=false"
	}
	s.log.Info("agent dialing", "url", u)
	conn, br, _, err := dialer.Dial(ctx, u)
	if err != nil {
		s.log.Error("agent dial failed", "error", err)
		return err
	}
	conn = wsutilx.WithBuffered(conn, br)
	s.log.Info("agent websocket connected")
	defer conn.Close()

	lw := wsutilx.NewLockedWriter(conn)

	if err := s.sendInitiation(lw, opts); err != nil {
		s.log.Error("agent send initiation failed", "error", err)
		return err
	}

	s.mu.Lock()
	s.lw = lw
	s.mu.Unlock()

	inFmt := make(chan elFormat, 1)

	var wg sync.WaitGroup
	wg.Add(2)

	// Either loop exiting cancels the other: a write that fails on its
	// deadline must not leave Start waiting out the recv read timeout.
	go func() {
		defer wg.Done()
		defer cancel()
		s.sendLoop(ctx, reader, lw, inFmt)
	}()

	go func() {
		defer wg.Done()
		defer cancel()
		s.recvLoop(ctx, conn, lw, writer, cb, inFmt)
	}()

	wg.Wait()
	return nil
}

// Stop cancels the running agent session.
func (s *ElevenLabsSession) Stop() {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.cancel != nil {
		s.cancel()
	}
}

// Running returns whether the session is active.
func (s *ElevenLabsSession) Running() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.running
}

// ConversationID returns the conversation ID assigned by ElevenLabs.
func (s *ElevenLabsSession) ConversationID() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.conversationID
}

func (s *ElevenLabsSession) sendInitiation(lw *wsutilx.LockedWriter, opts Options) error {
	msg := map[string]any{
		"type": "conversation_initiation_client_data",
	}

	agentOverride := map[string]any{}
	if opts.FirstMessage != "" {
		agentOverride["first_message"] = opts.FirstMessage
	}
	if opts.Language != "" {
		agentOverride["language"] = opts.Language
	}
	if len(agentOverride) > 0 {
		msg["conversation_config_override"] = map[string]any{"agent": agentOverride}
	}
	if len(opts.DynamicVariables) > 0 {
		msg["dynamic_variables"] = opts.DynamicVariables
	}

	data, err := json.Marshal(msg)
	if err != nil {
		return err
	}
	s.log.Debug("agent sending initiation", "data", string(data))
	return lw.WriteText(data)
}

type audioChunkMsg struct {
	UserAudioChunk string `json:"user_audio_chunk"`
}

func (s *ElevenLabsSession) sendLoop(ctx context.Context, reader io.Reader, lw *wsutilx.LockedWriter, inFmt <-chan elFormat) {
	buf := make([]byte, frameBytes)
	var (
		sendCount int
		format    elFormat
		known     bool
		rs        *mixer.PCMResampler
		scratch   []byte
		deadline  = time.Now().Add(elMetadataWait)
	)
	for {
		select {
		case <-ctx.Done():
			s.log.Debug("agent sendLoop context done", "sent_frames", sendCount)
			return
		default:
		}

		n, err := reader.Read(buf)
		if err != nil {
			s.log.Info("agent sendLoop reader closed", "error", err, "sent_frames", sendCount)
			return
		}
		if n == 0 {
			continue
		}

		if !known {
			select {
			case format = <-inFmt:
			default:
				if time.Now().Before(deadline) {
					continue // the agent is not listening yet
				}
				s.log.Warn("agent sent no audio format, assuming pcm_16000")
				format = elDefaultFormat
			}
			known = true
			rs = mixer.NewPCMResampler(16000, format.rate)
		}

		if sendCount == 0 {
			s.log.Info("agent sendLoop first audio read", "bytes", n, "rate", format.rate, "ulaw", format.ulaw)
		}

		payload := buf[:n]
		if rs != nil {
			scratch = rs.ResampleBytesInto(scratch, payload)
			payload = scratch
		}
		if format.ulaw {
			payload = ulawEncodeInPlace(payload)
		}
		msg := audioChunkMsg{
			UserAudioChunk: base64.StdEncoding.EncodeToString(payload),
		}
		data, _ := json.Marshal(msg)

		if err := lw.WriteText(data); err != nil {
			s.log.Debug("agent send error", "error", err, "sent_frames", sendCount)
			return
		}
		sendCount++
		if sendCount%250 == 0 {
			s.log.Debug("agent sendLoop progress", "sent_frames", sendCount)
		}
	}
}

// convaiResponse is a generic envelope for all server messages.
type convaiResponse struct {
	Type string `json:"type"`
}

type audioEvent struct {
	AudioBase64 string `json:"audio_base_64"`
	EventID     int64  `json:"event_id"`
}

type audioMessage struct {
	AudioEvent audioEvent `json:"audio_event"`
}

type initiationMetadataMessage struct {
	Event struct {
		ConversationID    string `json:"conversation_id"`
		AgentOutputFormat string `json:"agent_output_audio_format"`
		UserInputFormat   string `json:"user_input_audio_format"`
	} `json:"conversation_initiation_metadata_event"`
}

type userTranscriptMessage struct {
	UserTranscript struct {
		Text string `json:"user_transcript"`
	} `json:"user_transcription_event"`
}

// agentResponseEvent wraps the agent_response server message.
type agentResponseEvent struct {
	AgentResponseEvent struct {
		Text string `json:"agent_response"`
	} `json:"agent_response_event"`
}

type interruptionMessage struct {
	InterruptionEvent struct {
		EventID int64 `json:"event_id"`
	} `json:"interruption_event"`
}

type pingMessage struct {
	PingEvent struct {
		EventID int64 `json:"event_id"`
	} `json:"ping_event"`
}

type clientToolCallMessage struct {
	ClientToolCall struct {
		ToolName        string `json:"tool_name"`
		ToolCallID      string `json:"tool_call_id"`
		ExpectsResponse *bool  `json:"expects_response"`
	} `json:"client_tool_call"`
}

type clientErrorMessage struct {
	Event struct {
		Code json.RawMessage `json:"code"`
		Name string          `json:"error_name"`
	} `json:"error_event"`
}

func (s *ElevenLabsSession) recvLoop(ctx context.Context, conn net.Conn, lw *wsutilx.LockedWriter, writer io.Writer, cb Callbacks, inFmt chan<- elFormat) {
	rd := &wsutil.Reader{
		Source: conn,
		State:  ws.StateClientSide,
		OnIntermediate: func(hdr ws.Header, r io.Reader) error {
			payload, err := io.ReadAll(r)
			if err != nil {
				return err
			}
			if hdr.OpCode == ws.OpPing {
				return lw.WriteControl(ws.OpPong, payload)
			}
			return nil
		},
	}

	// Cancel-watcher: when ctx fires, push the read deadline to the past so
	// any in-flight NextFrame returns immediately. Without this, a wedged
	// upstream WebSocket pins the goroutine until the kernel TCP timer
	// triggers — minutes to never.
	stopWatch := wsutilx.WatchCancel(ctx, conn)
	defer stopWatch()

	var (
		lastInterruptID int64
		outFmt          = elDefaultFormat
		outRS           *mixer.PCMResampler
	)
	for {
		select {
		case <-ctx.Done():
			return
		default:
		}

		// Idle deadline so a silent peer can't pin us beyond the timeout
		// even when ctx is alive. The watcher above handles ctx cancel; this
		// handles "no traffic, no cancel either".
		wsutilx.SetReadDeadline(conn, wsutilx.DefaultReadTimeout.Load())

		hdr, err := rd.NextFrame()
		if err != nil {
			select {
			case <-ctx.Done():
				s.log.Debug("agent recvLoop context done")
			default:
				s.log.Debug("agent recv error", "error", err)
			}
			return
		}

		if hdr.OpCode == ws.OpClose {
			payload, perr := io.ReadAll(rd)
			if perr != nil {
				s.log.Debug("agent close payload read error", "error", perr)
				return
			}
			code, reason := ws.ParseCloseFrameData(payload)
			s.log.Info("agent recv close frame", "code", int(code), "reason", reason)
			return
		}
		if hdr.OpCode != ws.OpText {
			if err := rd.Discard(); err != nil {
				s.log.Debug("agent discard error", "error", err)
				return
			}
			continue
		}

		var buf bytes.Buffer
		if _, err := buf.ReadFrom(rd); err != nil {
			s.log.Debug("agent read error", "error", err)
			return
		}

		raw := buf.Bytes()
		s.log.Debug("agent recv msg", "raw", string(raw[:min(len(raw), 300)]))

		var envelope convaiResponse
		if err := json.Unmarshal(raw, &envelope); err != nil {
			s.log.Debug("agent parse error", "error", err)
			continue
		}

		switch envelope.Type {
		case "conversation_initiation_metadata":
			var msg initiationMetadataMessage
			if err := json.Unmarshal(raw, &msg); err != nil {
				s.log.Debug("agent metadata parse error", "error", err)
				continue
			}
			ev := msg.Event
			outFmt = s.resolveFormat(ev.AgentOutputFormat, "output")
			outRS = mixer.NewPCMResampler(outFmt.rate, 16000)
			select {
			case inFmt <- s.resolveFormat(ev.UserInputFormat, "input"):
			default:
			}
			s.log.Info("agent conversation started", "conversation_id", ev.ConversationID,
				"input_format", ev.UserInputFormat, "output_format", ev.AgentOutputFormat)
			if ev.ConversationID != "" {
				s.mu.Lock()
				s.conversationID = ev.ConversationID
				s.mu.Unlock()
				if cb.OnConnected != nil {
					cb.OnConnected(ev.ConversationID)
				}
			}

		case "audio":
			var msg audioMessage
			if err := json.Unmarshal(raw, &msg); err != nil {
				s.log.Debug("agent audio parse error", "error", err)
				continue
			}
			// Audio from the interrupted response can still arrive after the
			// interruption event; it must not be played.
			if msg.AudioEvent.EventID != 0 && msg.AudioEvent.EventID <= lastInterruptID {
				continue
			}
			data, err := base64.StdEncoding.DecodeString(msg.AudioEvent.AudioBase64)
			if err != nil {
				s.log.Debug("agent audio base64 decode error", "error", err)
				continue
			}
			pcm := fromELDownlink(outRS, outFmt, data)
			if len(pcm) == 0 {
				continue
			}
			if _, err := writer.Write(pcm); err != nil {
				s.log.Debug("agent audio write error", "error", err)
			}

		case "user_transcript":
			var msg userTranscriptMessage
			if err := json.Unmarshal(raw, &msg); err == nil && msg.UserTranscript.Text != "" {
				s.log.Debug("agent user transcript", "text", msg.UserTranscript.Text)
				if cb.OnUserTranscript != nil {
					cb.OnUserTranscript(msg.UserTranscript.Text)
				}
			}

		case "agent_response":
			var msg agentResponseEvent
			if err := json.Unmarshal(raw, &msg); err == nil && msg.AgentResponseEvent.Text != "" {
				s.log.Debug("agent response", "text", msg.AgentResponseEvent.Text)
				if cb.OnAgentResponse != nil {
					cb.OnAgentResponse(msg.AgentResponseEvent.Text)
				}
			}

		case "ping":
			var msg pingMessage
			if err := json.Unmarshal(raw, &msg); err == nil {
				pong := map[string]interface{}{
					"type":     "pong",
					"event_id": msg.PingEvent.EventID,
				}
				data, _ := json.Marshal(pong)
				if err := lw.WriteText(data); err != nil {
					s.log.Debug("agent pong send error", "error", err)
				}
			}

		case "interruption":
			var msg interruptionMessage
			if err := json.Unmarshal(raw, &msg); err == nil && msg.InterruptionEvent.EventID > lastInterruptID {
				lastInterruptID = msg.InterruptionEvent.EventID
			}
			discardBuffered(writer)
			s.log.Info("agent interruption received", "event_id", lastInterruptID)

		case "client_tool_call":
			s.rejectClientTool(raw, lw)

		case "client_error":
			var msg clientErrorMessage
			_ = json.Unmarshal(raw, &msg)
			s.log.Warn("agent client error", "code", msg.Event.Code, "error_name", msg.Event.Name)
			s.log.Debug("agent client error detail", "raw", string(raw[:min(len(raw), 300)]))

		case "vad_score", "internal_tentative_agent_response", "agent_chat_response_part":

		default:
			s.log.Debug("agent unhandled message type", "type", envelope.Type)
		}
	}
}

// rejectClientTool answers a client tool call with an error so the agent does
// not wait out the tool timeout; server (webhook) tools need no client.
func (s *ElevenLabsSession) rejectClientTool(raw []byte, lw *wsutilx.LockedWriter) {
	var msg clientToolCallMessage
	if err := json.Unmarshal(raw, &msg); err != nil {
		s.log.Debug("agent client tool call parse error", "error", err)
		return
	}
	call := msg.ClientToolCall
	s.log.Warn("agent client tool calls are not supported; use server tools",
		"tool_name", call.ToolName, "tool_call_id", call.ToolCallID)
	if call.ToolCallID == "" || (call.ExpectsResponse != nil && !*call.ExpectsResponse) {
		return
	}
	data, _ := json.Marshal(map[string]any{
		"type":         "client_tool_result",
		"tool_call_id": call.ToolCallID,
		"result":       "client tools are not supported by this client",
		"is_error":     true,
	})
	if err := lw.WriteText(data); err != nil {
		s.log.Debug("agent client tool result send error", "error", err)
	}
}

// InjectMessage sends text as a contextual_update: background information the
// agent takes into account without it interrupting or triggering a reply.
func (s *ElevenLabsSession) InjectMessage(ctx context.Context, message string) error {
	s.mu.Lock()
	lw := s.lw
	s.mu.Unlock()
	if lw == nil {
		return errAgentNotRunning
	}
	data, err := json.Marshal(map[string]string{
		"type": "contextual_update",
		"text": message,
	})
	if err != nil {
		return err
	}
	return lw.WriteText(data)
}
