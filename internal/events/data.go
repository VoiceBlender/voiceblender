package events

import (
	"github.com/VoiceBlender/voiceblender/internal/recording"
	"github.com/VoiceBlender/voiceblender/internal/siprec"
)

// EventData is the interface all typed event data structs must implement.
type EventData interface {
	GetLegID() string
	GetRoomID() string
	GetAppID() string
}

// LegScope embeds in events scoped to a single leg.
type LegScope struct {
	LegID string `json:"leg_id"`
	AppID string `json:"app_id,omitempty"`
}

func (b LegScope) GetLegID() string  { return b.LegID }
func (b LegScope) GetRoomID() string { return "" }
func (b LegScope) GetAppID() string  { return b.AppID }

// RoomScope embeds in events scoped to a single room.
type RoomScope struct {
	RoomID string `json:"room_id"`
	AppID  string `json:"app_id,omitempty"`
}

func (b RoomScope) GetLegID() string  { return "" }
func (b RoomScope) GetRoomID() string { return b.RoomID }
func (b RoomScope) GetAppID() string  { return b.AppID }

// LegRoomScope embeds in events that may target a leg, a room, or both.
type LegRoomScope struct {
	LegID  string `json:"leg_id,omitempty"`
	RoomID string `json:"room_id,omitempty"`
	AppID  string `json:"app_id,omitempty"`
}

func (b LegRoomScope) GetLegID() string  { return b.LegID }
func (b LegRoomScope) GetRoomID() string { return b.RoomID }
func (b LegRoomScope) GetAppID() string  { return b.AppID }

// --- Leg lifecycle events ---

type LegRingingData struct {
	LegScope
	LegType       string            `json:"leg_type,omitempty"`
	URI           string            `json:"uri,omitempty"`
	From          string            `json:"from,omitempty"`
	To            string            `json:"to,omitempty"`
	SIPHeaders    map[string]string `json:"sip_headers,omitempty"`
	OfferedCodecs []OfferedCodec    `json:"offered_codecs,omitempty"`
	// TrunkID identifies the SIP trunk carrying the call. Set on inbound
	// INVITEs whose source matches a trunk's upstream (narrowed by Request-URI
	// user and To when several share it), and on outbound legs placed through
	// a trunk, selected by trunk_id or by a From matching its AOR. Empty
	// otherwise.
	TrunkID string `json:"trunk_id,omitempty"`
	// SourceAddress is the host:port the INVITE actually arrived on
	// (inbound legs only). Useful for diagnostics when the peer's Via /
	// Contact differs from the transport-layer source, e.g. behind NAT.
	SourceAddress string `json:"source_address,omitempty"`
	// Authenticated is true when this inbound INVITE carried digest
	// credentials that VoiceBlender verified against a prior challenge.
	Authenticated bool `json:"authenticated,omitempty"`
	// AuthUsername is the username from the verified digest credentials
	// (set only when Authenticated is true).
	AuthUsername string `json:"auth_username,omitempty"`
	// SIPCallID is the Call-ID of the INVITE. VoiceBlender's own outbound
	// INVITEs use the leg ID, shared by every forked branch.
	SIPCallID string `json:"sip_call_id,omitempty"`
}

// OfferedCodec describes one codec from a remote SIP offer SDP.
// Priority is 1-based and reflects the order the codec appeared in the m= line.
type OfferedCodec struct {
	Name        string `json:"name"`
	PayloadType uint8  `json:"payload_type"`
	ClockRate   int    `json:"clock_rate"`
	Priority    int    `json:"priority"`
}

type LegConnectedData struct {
	LegScope
	LegType string `json:"leg_type"`
}

type LegEarlyMediaData struct {
	LegScope
	LegType string `json:"leg_type"`
}

type LegMutedData struct {
	LegScope
}

type LegUnmutedData struct {
	LegScope
}

type LegDeafData struct {
	LegScope
}

type LegUndeafData struct {
	LegScope
}

type LegHoldData struct {
	LegScope
	LegType string `json:"leg_type"`
}

type LegUnholdData struct {
	LegScope
	LegType string `json:"leg_type"`
}

// LegICEInterruptedData is emitted when a leg loses ICE connectivity but is
// kept alive so the peer can restart ICE.
type LegICEInterruptedData struct {
	LegScope
	LegType string `json:"leg_type"`
}

// LegICERestoredData is emitted when ICE connectivity returns after a
// leg.ice_interrupted, with or without an ICE restart.
type LegICERestoredData struct {
	LegScope
	LegType string `json:"leg_type"`
}

// LegCommandFailedData is emitted when an asynchronous leg command (one that
// runs on a goroutine after the HTTP handler has returned 202) fails. The
// command field identifies the action that failed, e.g. "hold", "transfer",
// "ring", "early_media", "hangup".
type LegCommandFailedData struct {
	LegScope
	Command string `json:"command"`
	Error   string `json:"error"`
}

// LegStreamData describes one of a leg's additional audio streams (one m=audio
// section beyond the primary). Reason is set only on the rejected and failed
// events; RoomID and Role only on room changes.
type LegStreamData struct {
	LegScope
	StreamID  string `json:"stream_id,omitempty"`
	MID       string `json:"mid,omitempty"`
	Direction string `json:"direction,omitempty"`
	Lang      string `json:"lang,omitempty"`
	RoomID    string `json:"room_id,omitempty"`
	Role      string `json:"role,omitempty"`
	Reason    string `json:"reason,omitempty"`
}

// --- Transfer (SIP REFER) ---

// LegTransferInitiatedData fires after we successfully send a REFER request
// to a leg's peer (202 Accepted received).
type LegTransferInitiatedData struct {
	LegScope
	Kind          string `json:"kind"` // "blind" or "attended"
	Target        string `json:"target"`
	ReplacesLegID string `json:"replaces_leg_id,omitempty"`
}

// LegTransferRequestedData fires when a peer sends us a REFER targeting one of
// our legs. In the default app-driven model (SIP_REFER_AUTO_DIAL=false) this is
// a decision request: the REFER is parked and the app responds via
// accept_transfer / decline_transfer (then progress_transfer / complete_transfer)
// keyed by LegID; the actual outcome flows through leg.transfer_completed /
// leg.transfer_failed. With SIP_REFER_AUTO_DIAL=true the server accepts and
// originates the target itself. Declined is vestigial (always false) and
// retained only for wire compatibility.
type LegTransferRequestedData struct {
	LegScope
	Kind           string `json:"kind"`
	Target         string `json:"target"`
	ReplacesCallID string `json:"replaces_call_id,omitempty"`
	Declined       bool   `json:"declined"`
}

// LegTransferProgressData fires for each NOTIFY sipfrag we receive from the
// transferee while it executes a transfer we initiated.
type LegTransferProgressData struct {
	LegScope
	StatusCode int    `json:"status_code"`
	Reason     string `json:"reason,omitempty"`
}

// LegTransferCompletedData fires once a transfer reaches a terminal 2xx state.
type LegTransferCompletedData struct {
	LegScope
	StatusCode int    `json:"status_code"`
	Reason     string `json:"reason,omitempty"`
}

// LegTransferFailedData fires when a transfer ends in a non-2xx terminal
// state, when the REFER itself is rejected, or when the implicit
// subscription expires without a final NOTIFY.
type LegTransferFailedData struct {
	LegScope
	StatusCode int    `json:"status_code,omitempty"`
	Reason     string `json:"reason,omitempty"`
	Error      string `json:"error,omitempty"`
}

// --- leg.disconnected with CDR-style nesting ---

type LegDisconnectedData struct {
	LegScope
	SIPCallID string       `json:"sip_call_id,omitempty"`
	CDR       CallCDR      `json:"cdr"`
	Quality   *CallQuality `json:"quality,omitempty"`
}

type CallCDR struct {
	Reason           string  `json:"reason"`
	DurationTotal    float64 `json:"duration_total"`
	DurationAnswered float64 `json:"duration_answered"`
}

type CallQuality struct {
	MOSScore        float64 `json:"mos_score"`
	PacketsReceived uint32  `json:"rtp_packets_received"`
	PacketsLost     uint32  `json:"rtp_packets_lost"`
	JitterMs        float64 `json:"rtp_jitter_ms"`
	// Outbound is present once the peer has sent an RTCP report on our audio.
	Outbound *OutboundQuality `json:"outbound,omitempty"`
}

type OutboundQuality struct {
	PacketsSent uint32  `json:"rtp_packets_sent"`
	PacketsLost uint32  `json:"rtp_packets_lost"`
	JitterMs    float64 `json:"rtp_jitter_ms"`
	RTTMs       float64 `json:"rtt_ms,omitempty"`
}

// --- Room lifecycle events ---

type RoomCreatedData struct {
	RoomScope
}

type RoomDeletedData struct {
	RoomScope
}

// BridgeScope embeds in events scoped to a bridge joining two rooms.
// GetRoomID returns RoomAID so existing room-scoped event filtering still
// matches one side of the bridge; both room IDs are always present.
type BridgeScope struct {
	BridgeID string `json:"bridge_id"`
	RoomAID  string `json:"room_a_id"`
	RoomBID  string `json:"room_b_id"`
	AppID    string `json:"app_id,omitempty"`
}

func (b BridgeScope) GetLegID() string  { return "" }
func (b BridgeScope) GetRoomID() string { return b.RoomAID }
func (b BridgeScope) GetAppID() string  { return b.AppID }

// RoomBridgedData fires when two rooms' mixers are joined. Direction is
// canonical relative to room_a_id: bidirectional | a_to_b | b_to_a | none.
type RoomBridgedData struct {
	BridgeScope
	Direction string `json:"direction"`
}

type RoomBridgeUpdatedData struct {
	BridgeScope
	Direction string `json:"direction"`
}

// RoomUnbridgedData fires when a bridge is torn down. Reason is empty for an
// explicit delete, or "room_deleted" when triggered by deleting a room.
type RoomUnbridgedData struct {
	BridgeScope
	Reason string `json:"reason,omitempty"`
}

// RoomRoutingChangedData fires whenever the room's audio routing matrix
// changes. Matrix is the full post-change matrix (listener role → source
// roles). Reason narrows the trigger: "set", "update", "leg_joined",
// "leg_left", "leg_role_changed".
type RoomRoutingChangedData struct {
	RoomScope
	Matrix map[string][]string `json:"matrix"`
	Reason string              `json:"reason"`
}

// LegRoleChangedData fires when a leg's routing role changes. RoomID is
// empty when the leg is not in a room.
type LegRoleChangedData struct {
	LegRoomScope
	OldRole string `json:"old_role"`
	NewRole string `json:"new_role"`
}

type LegJoinedRoomData struct {
	LegRoomScope
}

type LegLeftRoomData struct {
	LegRoomScope
}

type SpeakingData struct {
	LegRoomScope
}

// --- DTMF ---

type DTMFReceivedData struct {
	LegScope
	Digit string `json:"digit"`
	Seq   uint64 `json:"seq"`
}

// --- RTT (Real-Time Text, ITU-T T.140 / RFC 4103) ---

// RTTReceivedData is emitted whenever a SIP leg receives a chunk of T.140
// text from the remote UA. Text may be an arbitrary UTF-8 string (single
// character, several characters, or control codes such as backspace).
// LossMarker is true when a U+FFFD has been prepended to indicate that
// preceding text was lost beyond what RFC 2198 redundancy could recover.
type RTTReceivedData struct {
	LegScope
	Text       string `json:"text"`
	Seq        uint64 `json:"seq"`
	LossMarker bool   `json:"loss_marker,omitempty"`
}

// --- Playback ---

type PlaybackStartedData struct {
	LegRoomScope
	PlaybackID string `json:"playback_id"`
}

type PlaybackFinishedData struct {
	LegRoomScope
	PlaybackID string `json:"playback_id"`
	// Reason is "completed" when the audio reached its end, or "stopped" when it
	// did not — for any reason, including an app-initiated stop, a barge-in, or a
	// leg teardown. Use the co-emitted leg.disconnected event to tell those apart.
	Reason string `json:"reason"`
	// PlayedMs is how much audio was actually written to the leg or room, in
	// milliseconds. It counts output frames, so a repeated playback accumulates
	// across iterations and this is not the source file's duration.
	PlayedMs int `json:"played_ms"`
}

type PlaybackErrorData struct {
	LegRoomScope
	PlaybackID string `json:"playback_id"`
	Error      string `json:"error"`
}

// --- TTS ---

type TTSStartedData struct {
	LegRoomScope
	TTSID string `json:"tts_id"`
}

type TTSFinishedData struct {
	LegRoomScope
	TTSID string `json:"tts_id"`
	// Reason is "completed" when the utterance reached its end, or "stopped" when
	// it did not — for any reason, including an app-initiated stop, a barge-in, or
	// a leg teardown. Use the co-emitted leg.disconnected event to tell those apart.
	Reason string `json:"reason"`
	// PlayedMs is how much audio was actually written to the leg or room, in
	// milliseconds. It counts output frames, not the synthesized audio's duration.
	PlayedMs int `json:"played_ms"`
}

type TTSErrorData struct {
	LegRoomScope
	TTSID string `json:"tts_id"`
	Error string `json:"error"`
	// Category is the tts.Category the failure was classified as. Always
	// set — no omitempty — so a path that forgets it emits a loud "" rather
	// than a silently absent key. The value set is open.
	Category string `json:"category"`
}

// TTSStagedData reports that a preflight utterance has finished synthesizing
// and is held in memory, so committing it will start playback immediately.
type TTSStagedData struct {
	LegRoomScope
	TTSID string `json:"tts_id"`
	// Bytes is the size of the buffered audio.
	Bytes int `json:"bytes"`
	// DurationMs is how long the buffered audio will play for.
	DurationMs int `json:"duration_ms"`
}

// TTSDiscardedData reports that a staged utterance was dropped without ever
// being played.
type TTSDiscardedData struct {
	LegRoomScope
	TTSID string `json:"tts_id"`
	// Reason is "app" (explicitly discarded), "expired" (staging TTL elapsed)
	// or "leg_gone" (the leg ended while the utterance was staged).
	Reason string `json:"reason"`
}

// --- SIPREC (RFC 7865 / RFC 7866) ---

// SIPRECStream is one recorded media stream as exposed on an event: the SDP
// label that identifies it on the wire, the leg stream carrying it, and the
// participant whose audio it is.
type SIPRECStream struct {
	Label           string `json:"label,omitempty"`
	LegStreamID     string `json:"leg_stream_id,omitempty"`
	ParticipantID   string `json:"participant_id,omitempty"`
	ParticipantAOR  string `json:"participant_aor,omitempty"`
	ParticipantName string `json:"participant_name,omitempty"`
}

type SIPRECSessionStartedData struct {
	LegScope
	SessionID    string                   `json:"session_id,omitempty"`
	DataMode     string                   `json:"data_mode,omitempty"`
	Participants []siprec.ParticipantInfo `json:"participants"`
	Streams      []SIPRECStream           `json:"streams"`
}

type SIPRECSessionEndedData struct {
	LegScope
	SessionID string `json:"session_id,omitempty"`
	Reason    string `json:"reason,omitempty"`
}

type SIPRECMetadataUpdatedData struct {
	LegScope
	SessionID          string         `json:"session_id,omitempty"`
	DataMode           string         `json:"data_mode,omitempty"`
	ParticipantsJoined []string       `json:"participants_joined,omitempty"`
	ParticipantsLeft   []string       `json:"participants_left,omitempty"`
	StreamsAdded       []string       `json:"streams_added,omitempty"`
	StreamsRemoved     []string       `json:"streams_removed,omitempty"`
	Streams            []SIPRECStream `json:"streams"`
}

type SIPRECParticipantJoinedData struct {
	LegScope
	SessionID string `json:"session_id,omitempty"`
	SIPRECStream
}

type SIPRECParticipantLeftData struct {
	LegScope
	SessionID string `json:"session_id,omitempty"`
	SIPRECStream
}

// --- Recording ---

type RecordingStartedData struct {
	LegRoomScope
	File string `json:"file"`
}

type RecordingFinishedData struct {
	LegRoomScope
	File             string                           `json:"file"`
	MultiChannelFile string                           `json:"multi_channel_file,omitempty"`
	Channels         map[string]recording.ChannelInfo `json:"channels,omitempty"`
	// OmittedLegs names participants whose audio is missing from the merged
	// file because their capture failed. Absent when the recording is complete.
	OmittedLegs []string `json:"omitted_legs,omitempty"`
}

type RecordingPausedData struct {
	LegRoomScope
	File string `json:"file"`
}

type RecordingResumedData struct {
	LegRoomScope
	File string `json:"file"`
}

// --- STT ---

type STTTextData struct {
	LegRoomScope
	// StreamID names the leg's audio stream this text came from, empty when the
	// leg's audio is the call itself. On a recording session it is what tells
	// the parties apart; resolve it through GET /v1/legs/{id}/siprec.
	StreamID string `json:"stream_id,omitempty"`
	Text     string `json:"text"`
	IsFinal  bool   `json:"is_final"`
	// SpeechFinal distinguishes "the speaker stopped talking" from IsFinal's
	// "this segment will not change again". Always false for providers that
	// do not report it (ElevenLabs, Azure).
	SpeechFinal bool `json:"speech_final"`
	// AudioStartMs and AudioEndMs are where in the stream this was said, in
	// milliseconds from the first audio the transcriber was given, absent when
	// the provider reports no timing. Not the arrival time: a turn detector
	// reports a turn when it ends, so arrival lands after the words.
	AudioStartMs int `json:"audio_start_ms,omitempty"`
	AudioEndMs   int `json:"audio_end_ms,omitempty"`
}

// STTTurnData is a turn-boundary signal from a provider that models
// conversational turns. Deepgram Flux emits the full state machine; Deepgram
// v1 emits only "utterance_end" (and only when utterance_end_ms is set);
// Speechmatics emits only "end_of_turn".
type STTTurnData struct {
	LegRoomScope
	// StreamID names the leg's audio stream this turn belongs to, empty when the
	// leg's audio is the call itself. See STTTextData.StreamID.
	StreamID string `json:"stream_id,omitempty"`
	// Event is "start_of_turn", "update", "eager_end_of_turn", "turn_resumed",
	// "end_of_turn" or "utterance_end".
	Event string `json:"event"`
	// TurnIndex counts turns within the session, incrementing after end_of_turn.
	TurnIndex int `json:"turn_index,omitempty"`
	// Text is the transcript of the turn so far. Empty on utterance_end.
	Text string `json:"text,omitempty"`
	// EndOfTurnConfidence is how sure the model is that the turn has ended.
	EndOfTurnConfidence float64   `json:"end_of_turn_confidence,omitempty"`
	AudioWindowStartMs  int       `json:"audio_window_start_ms,omitempty"`
	AudioWindowEndMs    int       `json:"audio_window_end_ms,omitempty"`
	LastWordEndMs       int       `json:"last_word_end_ms,omitempty"`
	Words               []STTWord `json:"words,omitempty"`
	Languages           []string  `json:"languages,omitempty"`
}

// STTWord is one word of a turn transcript with its timing and confidence.
type STTWord struct {
	Word       string  `json:"word"`
	Confidence float64 `json:"confidence"`
	StartMs    int     `json:"start_ms"`
	EndMs      int     `json:"end_ms"`
}

// --- Agent ---

type AgentConnectedData struct {
	LegRoomScope
	ConversationID string `json:"conversation_id"`
}

type AgentDisconnectedData struct {
	LegRoomScope
}

type AgentTranscriptData struct {
	LegRoomScope
	Text string `json:"text"`
}

type AgentResponseData struct {
	LegRoomScope
	Text string `json:"text"`
}

// AMDResultData is emitted when answering machine detection completes on an
// outbound call. Sent immediately when a determination is made.
type AMDResultData struct {
	LegScope
	Result             string `json:"result"`               // human, machine, no_speech, not_sure
	InitialSilenceMs   int    `json:"initial_silence_ms"`   // ms of silence before first speech
	GreetingDurationMs int    `json:"greeting_duration_ms"` // ms of speech in the greeting
	TotalAnalysisMs    int    `json:"total_analysis_ms"`    // total ms of analysis
}

// AMDBeepData is emitted when the voicemail beep tone is detected after a
// "machine" classification. Only sent when beep_timeout is configured.
type AMDBeepData struct {
	LegScope
	BeepMs int `json:"beep_ms"` // ms from machine detection to beep
}

// --- SIP registrations ---

// SIPRegistrationScope embeds in SIP registration events. Registrations are
// not scoped to a leg or room; AppID is optional and propagated from the
// most recent REGISTER context.
type SIPRegistrationScope struct {
	AppID string `json:"app_id,omitempty"`
}

func (s SIPRegistrationScope) GetLegID() string  { return "" }
func (s SIPRegistrationScope) GetRoomID() string { return "" }
func (s SIPRegistrationScope) GetAppID() string  { return s.AppID }

// SIPRegistrationAttemptData fires when an inbound REGISTER that would create
// or remove a binding is surfaced to the decision callback. A VSI/REST client
// may respond by challenging (401), accepting, or rejecting the attempt,
// referencing it by AttemptID. If no decision arrives before the consult
// timeout the REGISTER is auto-accepted.
type SIPRegistrationAttemptData struct {
	SIPRegistrationScope
	AttemptID        string `json:"attempt_id"`
	AOR              string `json:"aor"`
	Contact          string `json:"contact,omitempty"`
	SourceAddress    string `json:"source_address,omitempty"`
	Transport        string `json:"transport,omitempty"`
	UserAgent        string `json:"user_agent,omitempty"`
	CallID           string `json:"call_id,omitempty"`
	HasAuthorization bool   `json:"has_authorization,omitempty"`
}

// SIPRegistrationActiveData fires when a new AOR binding is added or an
// existing one is refreshed by a REGISTER request.
type SIPRegistrationActiveData struct {
	SIPRegistrationScope
	AOR                   string `json:"aor"`
	Contact               string `json:"contact"`
	Socket                string `json:"socket"`
	Transport             string `json:"transport"`
	UserAgent             string `json:"user_agent,omitempty"`
	CallID                string `json:"call_id,omitempty"`
	GrantedExpiresSeconds int    `json:"granted_expires_seconds"`
	ExpiresAt             string `json:"expires_at"`
}

// SIPRegistrationExpiredData fires when an AOR binding is removed. Reason
// is one of: "ttl" (TTL sweep), "unregistered" (explicit de-register from
// the UA), "forced" (operator DELETE), "replaced" (single-binding mode
// replaced a prior Contact).
type SIPRegistrationExpiredData struct {
	SIPRegistrationScope
	AOR     string `json:"aor"`
	Contact string `json:"contact"`
	Socket  string `json:"socket,omitempty"`
	Reason  string `json:"reason"`
}

// --- SIP outbound registrations (trunks) ---

// SIPOutboundRegistrationActiveData fires when a sip_register trunk
// successfully (re)registers with its upstream registrar. Re-emitted on every
// refresh so observers can see liveness.
type SIPOutboundRegistrationActiveData struct {
	SIPRegistrationScope
	TrunkID               string `json:"trunk_id"`
	AOR                   string `json:"aor"`
	Registrar             string `json:"registrar"`
	Contact               string `json:"contact"`
	GrantedExpiresSeconds int    `json:"granted_expires_seconds"`
	ExpiresAt             string `json:"expires_at"`
	CallID                string `json:"call_id,omitempty"`
	// SourceAddress is the actual host:port the 2xx response came from
	// (may differ from Registrar when DNS / a load balancer fronts it).
	SourceAddress string `json:"source_address,omitempty"`
}

// SIPOutboundRegistrationFailedData fires when a REGISTER attempt receives a
// non-2xx final response (after digest retry) or fails at the transport
// layer. The trunk is not removed; refresh continues with backoff.
type SIPOutboundRegistrationFailedData struct {
	SIPRegistrationScope
	TrunkID    string `json:"trunk_id"`
	AOR        string `json:"aor"`
	Registrar  string `json:"registrar"`
	StatusCode int    `json:"status_code,omitempty"`
	Reason     string `json:"reason,omitempty"`
	Error      string `json:"error,omitempty"`
}

// SIPOutboundRegistrationExpiredData fires when a trunk is removed (DELETE
// or shutdown) or when refresh failed past the previously granted lifetime.
// Reason is one of: "unregistered", "refresh_failed", "shutdown", "drain".
type SIPOutboundRegistrationExpiredData struct {
	SIPRegistrationScope
	TrunkID   string `json:"trunk_id"`
	AOR       string `json:"aor"`
	Registrar string `json:"registrar"`
	Reason    string `json:"reason"`
}

// --- SIP trunk health ---

// SIPTrunkScope embeds in trunk events that are not registration-specific.
type SIPTrunkScope struct {
	AppID string `json:"app_id,omitempty"`
}

func (s SIPTrunkScope) GetLegID() string  { return "" }
func (s SIPTrunkScope) GetRoomID() string { return "" }
func (s SIPTrunkScope) GetAppID() string  { return s.AppID }

// SIPTrunkStatusData is shared by sip.trunk_up and sip.trunk_down, which fire
// when a trunk's OPTIONS health check changes outcome. StatusCode is 0 when no
// response arrived; Reason is then "timeout" or the transport error.
type SIPTrunkStatusData struct {
	SIPTrunkScope
	TrunkID    string `json:"trunk_id"`
	TrunkType  string `json:"trunk_type"`
	PeerURI    string `json:"peer_uri"`
	StatusCode int    `json:"status_code,omitempty"`
	Reason     string `json:"reason,omitempty"`
}

// --- Instance lifecycle ---

// InstanceScope embeds in instance-wide events, which belong to no leg, room
// or app.
type InstanceScope struct{}

func (InstanceScope) GetLegID() string  { return "" }
func (InstanceScope) GetRoomID() string { return "" }
func (InstanceScope) GetAppID() string  { return "" }

// InstanceStatusChangedData fires on every instance status change (starting,
// ready, draining, drained, stopping).
type InstanceStatusChangedData struct {
	InstanceScope
	From            string `json:"from"`
	To              string `json:"to"`
	Legs            int    `json:"legs"`
	Rooms           int    `json:"rooms"`
	DrainSource     string `json:"drain_source,omitempty"`
	ExitWhenDrained bool   `json:"exit_when_drained"`
	DrainDeadline   string `json:"drain_deadline,omitempty"`
}

// LiveKit (Model B): no special event types. Remote LK participants
// surface as LiveKitParticipantLeg entries in the umbrella's VB room, so
// their lifecycle is reported via the standard leg.connected /
// leg.disconnected / speaking.started / speaking.stopped events.
