package api

import (
	"fmt"
	"maps"
	"slices"
	"strings"

	sipmod "github.com/VoiceBlender/voiceblender/internal/sip"
)

// RouteMeta describes a single API endpoint for OpenAPI generation.
type RouteMeta struct {
	Method       string
	Path         string
	OperationID  string
	Summary      string
	Description  string
	Tags         []string
	Section      string      // sub-group within Tags[0]; required when TagSections lists that tag
	RequestType  interface{} // nil or Go type instance (e.g. CreateLegRequest{})
	OptionalBody bool        // when true, requestBody is not marked required
	Responses    map[int]ResponseMeta
}

// ResponseMeta describes a single HTTP response for an endpoint.
type ResponseMeta struct {
	Description string
	Type        interface{} // nil, or Go type instance
	// NoBody suppresses the generator's default content schema for 2xx
	// responses that have no payload (e.g. protocol upgrades like
	// WebTransport extended-CONNECT, where the response is the upgraded
	// session rather than a JSON document).
	NoBody bool
}

// WebhookFieldDescriptions maps "event_type.field_name" → description for
// inline properties in webhooks entries.
func WebhookFieldDescriptions() map[string]string {
	return map[string]string{
		// leg.ringing
		"leg.ringing.leg_id":      "Leg identifier",
		"leg.ringing.leg_type":    "Leg type (e.g. sip_inbound, sip_outbound)",
		"leg.ringing.uri":         "Dialed SIP URI (outbound only)",
		"leg.ringing.from":        "Caller URI (inbound) or From header value (outbound, if set)",
		"leg.ringing.to":          "Callee URI (inbound only)",
		"leg.ringing.sip_headers": "X-/P- custom SIP headers (matched in any case, keyed as received), if present",
		"leg.ringing.sip_call_id": "SIP Call-ID of the INVITE. On SIP and WhatsApp legs VoiceBlender dials, it equals `leg_id`",

		// leg.early_media
		"leg.early_media.leg_id":   "Leg identifier",
		"leg.early_media.leg_type": "Leg type (e.g. sip_outbound)",

		// leg.connected
		"leg.connected.leg_id":   "Leg identifier",
		"leg.connected.leg_type": "Leg type (e.g. sip_inbound, sip_outbound, webrtc)",

		// leg.disconnected
		"leg.disconnected.leg_id":      "Leg identifier",
		"leg.disconnected.sip_call_id": "SIP Call-ID of the leg's INVITE, present on SIP, inbound SIPREC and WhatsApp legs. On the SIP and WhatsApp legs VoiceBlender dials it equals `leg_id`",

		// leg.joined_room / left_room
		"leg.joined_room.leg_id":  "Leg identifier",
		"leg.joined_room.room_id": "Room identifier",
		"leg.left_room.leg_id":    "Leg identifier",
		"leg.left_room.room_id":   "Room identifier",

		// leg.muted / unmuted
		"leg.muted.leg_id":   "Leg identifier",
		"leg.unmuted.leg_id": "Leg identifier",

		// leg.hold / unhold
		"leg.hold.leg_id":     "Leg identifier",
		"leg.hold.leg_type":   `Hold direction: "local" (we put them on hold) or "remote" (they put us on hold)`,
		"leg.unhold.leg_id":   "Leg identifier",
		"leg.unhold.leg_type": `Hold direction: "local" or "remote"`,

		// leg.ice_interrupted / ice_restored
		"leg.ice_interrupted.leg_id":   "Leg identifier",
		"leg.ice_interrupted.leg_type": `Leg type; always "webrtc"`,
		"leg.ice_restored.leg_id":      "Leg identifier",
		"leg.ice_restored.leg_type":    `Leg type; always "webrtc"`,

		// dtmf.received
		"dtmf.received.leg_id": "Leg identifier",
		"dtmf.received.digit":  "DTMF digit received",

		// rtt.received
		"rtt.received.leg_id":      "Leg identifier",
		"rtt.received.text":        "UTF-8 text chunk received from the remote",
		"rtt.received.seq":         "Per-leg monotonic sequence (independent of RTP sequence numbers)",
		"rtt.received.loss_marker": "True when a U+FFFD has been prepended to indicate text was lost beyond what RFC 2198 redundancy could recover",

		// speaking
		"speaking.started.leg_id":  "Leg identifier",
		"speaking.started.room_id": "Room identifier (present only when the leg is in a room)",
		"speaking.stopped.leg_id":  "Leg identifier",
		"speaking.stopped.room_id": "Room identifier (present only when the leg is in a room)",

		// playback
		"playback.started.leg_id":       "Leg identifier",
		"playback.started.room_id":      "Room identifier",
		"playback.started.playback_id":  "Playback identifier",
		"playback.finished.leg_id":      "Leg identifier",
		"playback.finished.room_id":     "Room identifier",
		"playback.finished.playback_id": "Playback identifier",
		"playback.finished.reason":      "Why playback ended: 'completed' (reached the end of the audio) or 'stopped' (did not reach the end, for any reason)",
		"playback.finished.played_ms":   "Milliseconds of audio actually played, accumulated across repeat iterations",
		"playback.error.leg_id":         "Leg identifier",
		"playback.error.room_id":        "Room identifier",
		"playback.error.playback_id":    "Playback identifier",
		"playback.error.error":          "Error message",

		// tts
		"tts.started.leg_id":     "Leg identifier",
		"tts.started.room_id":    "Room identifier",
		"tts.started.tts_id":     "TTS playback identifier",
		"tts.finished.leg_id":    "Leg identifier",
		"tts.finished.room_id":   "Room identifier",
		"tts.finished.tts_id":    "TTS playback identifier",
		"tts.finished.reason":    "Why the utterance ended: 'completed' (reached the end of the audio) or 'stopped' (did not reach the end, for any reason)",
		"tts.finished.played_ms": "Milliseconds of audio actually played",
		"tts.error.leg_id":       "Leg identifier",
		"tts.error.room_id":      "Room identifier",
		"tts.error.tts_id":       "TTS playback identifier",
		"tts.error.error":        "Error message",
		"tts.error.category":     "Failure category: permanent_auth, permanent_input, rate_limited, service_unavailable, retryable, canceled or unknown for a synthesis failure, playback for a failure while streaming the audio. New values may be added; treat an unrecognised value as unknown",

		// tts.staged / tts.discarded
		"tts.staged.leg_id":      "Leg identifier",
		"tts.staged.tts_id":      "TTS playback identifier, to commit or discard",
		"tts.staged.bytes":       "Size of the buffered audio",
		"tts.staged.duration_ms": "How long the buffered audio will play for. 0 when the duration is not derivable from the audio format",
		"tts.discarded.leg_id":   "Leg identifier",
		"tts.discarded.tts_id":   "TTS playback identifier",
		"tts.discarded.reason":   "Why the staged utterance was dropped: 'app' (explicitly discarded), 'expired' (TTS_PREFLIGHT_TTL elapsed) or 'leg_gone' (the leg ended while it was staged)",

		// recording
		"recording.started.leg_id":        "Leg identifier",
		"recording.started.room_id":       "Room identifier",
		"recording.started.file":          "Recording file path or S3 URI — does not exist yet; the path only appears when the recording stops",
		"recording.finished.leg_id":       "Leg identifier",
		"recording.finished.room_id":      "Room identifier",
		"recording.finished.file":         "Recording file path or S3 URI",
		"recording.finished.omitted_legs": "Participants whose audio is missing from multi_channel_file because their capture failed. Absent when the recording is complete",
		"recording.paused.leg_id":         "Leg identifier",
		"recording.paused.room_id":        "Room identifier",
		"recording.resumed.leg_id":        "Leg identifier",
		"recording.resumed.room_id":       "Room identifier",

		// room
		"room.created.room_id": "Room identifier",
		"room.deleted.room_id": "Room identifier",

		// room bridge lifecycle
		"room.bridged.bridge_id":        "Bridge identifier",
		"room.bridged.room_a_id":        "First bridged room",
		"room.bridged.room_b_id":        "Second bridged room",
		"room.bridged.direction":        `Canonical direction relative to room_a_id: "bidirectional", "a_to_b", "b_to_a", or "none"`,
		"room.bridge_updated.bridge_id": "Bridge identifier",
		"room.bridge_updated.room_a_id": "First bridged room",
		"room.bridge_updated.room_b_id": "Second bridged room",
		"room.bridge_updated.direction": `New canonical direction relative to room_a_id`,
		"room.unbridged.bridge_id":      "Bridge identifier",
		"room.unbridged.room_a_id":      "First bridged room",
		"room.unbridged.room_b_id":      "Second bridged room",
		"room.unbridged.reason":         `Empty for an explicit delete, or "room_deleted" when a bridged room was deleted`,

		// transfer (SIP REFER)
		"leg.transfer_initiated.leg_id":           "Leg identifier",
		"leg.transfer_initiated.kind":             "Transfer kind: \"blind\" or \"attended\"",
		"leg.transfer_initiated.target":           "SIP URI to which the leg is being transferred",
		"leg.transfer_initiated.replaces_leg_id":  "Leg whose dialog is replaced (attended transfer only)",
		"leg.transfer_requested.leg_id":           "Leg identifier",
		"leg.transfer_requested.kind":             "Transfer kind: \"blind\" or \"attended\"",
		"leg.transfer_requested.target":           "SIP URI requested by the peer",
		"leg.transfer_requested.replaces_call_id": "Call-ID present in the Refer-To Replaces parameter (attended only)",
		"leg.transfer_requested.declined":         "Vestigial (always false); retained for wire compatibility. The outcome now flows via leg.transfer_completed / leg.transfer_failed after the app decides",
		"leg.transfer_progress.leg_id":            "Leg identifier",
		"leg.transfer_progress.status_code":       "Provisional SIP status from the NOTIFY sipfrag",
		"leg.transfer_progress.reason":            "Reason phrase",
		"leg.transfer_completed.leg_id":           "Leg identifier",
		"leg.transfer_completed.status_code":      "Final 2xx SIP status from the NOTIFY sipfrag",
		"leg.transfer_completed.reason":           "Reason phrase",
		"leg.transfer_failed.leg_id":              "Leg identifier",
		"leg.transfer_failed.status_code":         "Final non-2xx SIP status (when applicable)",
		"leg.transfer_failed.reason":              "Reason phrase",
		"leg.transfer_failed.error":               "Local error message (when no SIP status applies)",

		// stt
		"stt.text.leg_id":         "Leg identifier",
		"stt.text.room_id":        "Room identifier",
		"stt.text.text":           "Transcribed text",
		"stt.text.is_final":       "Whether this is a final or partial transcript",
		"stt.text.speech_final":   "Whether the speaker stopped talking, as opposed to is_final's 'this segment will not change again'. Deepgram only; always false for providers that do not report it",
		"stt.text.stream_id":      "Which of the leg's audio streams this came from. Empty when the leg's audio is the call itself; set for a recording session, where each stream is a different party. Resolve it through GET /v1/legs/{id}/siprec",
		"stt.text.audio_start_ms": "Where in the stream this was said, in milliseconds from the first audio the transcriber was given. Absent when the provider reports no timing. Not the same as the event's arrival time, which is when the provider finished rather than when the words were spoken",
		"stt.text.audio_end_ms":   "End of the span audio_start_ms opens",

		// stt.turn
		"stt.turn.leg_id":                 "Leg identifier",
		"stt.turn.stream_id":              "Which of the leg's audio streams this turn belongs to. Empty when the leg's audio is the call itself. See stt.text.stream_id",
		"stt.turn.room_id":                "Room identifier",
		"stt.turn.event":                  "Turn boundary: start_of_turn, update, eager_end_of_turn, turn_resumed or end_of_turn (Deepgram Flux), or utterance_end (Deepgram, when utterance_end_ms is set). New values may be added",
		"stt.turn.turn_index":             "Index of the turn within the session, incrementing after each end_of_turn",
		"stt.turn.text":                   "Transcript of the turn so far. Empty on utterance_end",
		"stt.turn.end_of_turn_confidence": "How confident the model is that the turn has ended",
		"stt.turn.audio_window_start_ms":  "Start of the audio window this transcript covers",
		"stt.turn.audio_window_end_ms":    "End of the audio window this transcript covers",
		"stt.turn.last_word_end_ms":       "When the last word ended (utterance_end only)",
		"stt.turn.words":                  "Per-word transcript with timings and confidence, when the provider supplies it",
		"stt.turn.languages":              "Languages detected in the turn",

		// agent
		"agent.connected.leg_id":          "Leg identifier",
		"agent.connected.room_id":         "Room identifier",
		"agent.connected.conversation_id": "Provider-assigned conversation identifier",
		"agent.disconnected.leg_id":       "Leg identifier",
		"agent.disconnected.room_id":      "Room identifier",
		"agent.user_transcript.leg_id":    "Leg identifier",
		"agent.user_transcript.room_id":   "Room identifier",
		"agent.user_transcript.text":      "User speech text",
		"agent.agent_response.leg_id":     "Leg identifier",
		"agent.agent_response.room_id":    "Room identifier",
		"agent.agent_response.text":       "Agent response text",

		"amd.result.leg_id":               "Leg identifier",
		"amd.result.result":               "Detection result: human, machine, no_speech, or not_sure",
		"amd.result.initial_silence_ms":   "Milliseconds of silence before first speech",
		"amd.result.greeting_duration_ms": "Milliseconds of speech in the greeting",
		"amd.result.total_analysis_ms":    "Total milliseconds of analysis before determination",

		"amd.beep.leg_id":  "Leg identifier",
		"amd.beep.beep_ms": "Milliseconds from machine detection to beep tone detection",

		// sip.registration_active / expired
		"sip.registration_active.aor":                     "Canonical Address of Record (e.g. sip:alice@vb.example)",
		"sip.registration_active.contact":                 "Contact URI registered by the UA",
		"sip.registration_active.socket":                  "Transport-layer socket (ip:port) the REGISTER arrived on",
		"sip.registration_active.transport":               "Transport: udp | tcp | tls",
		"sip.registration_active.user_agent":              "User-Agent header from the REGISTER, if present",
		"sip.registration_active.call_id":                 "Call-ID of the most recent REGISTER",
		"sip.registration_active.granted_expires_seconds": "Expiry granted to the binding (clamped to SIP_REGISTRATION_MAX_EXPIRES_SECONDS)",
		"sip.registration_active.expires_at":              "Absolute expiry time (RFC 3339)",

		"sip.registration_expired.aor":     "Canonical Address of Record",
		"sip.registration_expired.contact": "Contact URI that was unbound",
		"sip.registration_expired.socket":  "Transport-layer socket that held the binding",
		"sip.registration_expired.reason":  "Why the binding was removed: ttl, unregistered, forced, or replaced",

		"instance.status_changed.from":              "Previous status: starting, ready, draining, drained or stopping",
		"instance.status_changed.to":                "New status: starting, ready, draining, drained or stopping",
		"instance.status_changed.legs":              "Legs on the instance at the change",
		"instance.status_changed.rooms":             "Rooms on the instance at the change",
		"instance.status_changed.drain_source":      "What started the drain: api or signal. Empty when not draining",
		"instance.status_changed.exit_when_drained": "True when the process exits once drained (a SIGUSR1 drain)",
		"instance.status_changed.drain_deadline":    "When the drain times out and the ordered shutdown runs (RFC 3339). Absent when there is no limit",
	}
}

// WebhookNestedFieldDescriptions provides descriptions for nested struct
// fields in webhook events (e.g. cdr.reason, cdr.duration_total).
func WebhookNestedFieldDescriptions() map[string]string {
	return map[string]string{
		"CallCDR.reason":                   disconnectReasonDescription(),
		"CallCDR.duration_total":           "Seconds from leg creation to disconnect",
		"CallCDR.duration_answered":        "Seconds from answer to disconnect (0 if never answered)",
		"CallQuality.mos_score":            "Mean Opinion Score (1.0–5.0) estimated via simplified E-model (ITU-T G.107) from packet loss and jitter",
		"CallQuality.rtp_packets_received": "Total inbound RTP audio packets received",
		"CallQuality.rtp_packets_lost":     "Estimated lost packets based on sequence number gaps",
		"CallQuality.rtp_jitter_ms":        "Inter-arrival jitter in milliseconds (RFC 3550 §A.8)",
		"CallQuality.outbound":             "The audio this server sent, as the peer described it in its RTCP receiver reports. Present only on SIP legs that negotiated RTCP multiplexing (a=rtcp-mux) and whose peer sent at least one report on our stream",
		"OutboundQuality.rtp_packets_sent": "RTP packets this server sent on the stream",
		"OutboundQuality.rtp_packets_lost": "Cumulative packets the peer reported lost",
		"OutboundQuality.rtp_jitter_ms":    "Inter-arrival jitter the peer measured on our stream, in milliseconds",
		"OutboundQuality.rtt_ms":           "Round-trip time from the peer's echo of our last sender report (RFC 3550 §6.4.1). Omitted when the peer never echoed one",
	}
}

// KnownDisconnectReasons lists the disconnect reasons the code can produce
// today, grouped by the path that produces them. The value set is open: an
// unmapped SIP failure yields sip_{code} for any 4xx/5xx/6xx code, so this
// list documents the named reasons rather than constraining the field.
// TestKnownDisconnectReasonsTest keeps it in step with the producing code.
var KnownDisconnectReasons = []string{
	// Lifecycle and API-driven teardown.
	"api_hangup", "room_deleted", "remote_bye", "caller_cancel",
	"max_duration", "session_expired", "rtp_timeout",
	// Ordered shutdown (SIGTERM, an exit drain, or a drain timeout).
	"server_shutdown",
	// DELETE /legs/{id} rejection reasons (rejectionMapping).
	"busy", "declined", "rejected", "unavailable", "not_found", "forbidden",
	"server_error",
	// Outbound INVITE failures (inviteFailureReason).
	"ring_timeout", "unauthorized", "timeout", "cancelled", "not_acceptable",
	"service_unavailable", "invite_failed", "connect_failed",
	// Inbound authentication.
	"challenged",
	// Transfer.
	"transfer_completed", "transfer_originate_failed", "transfer_connect_failed",
	// WhatsApp.
	"bad_answer",
	// SIPREC recording sessions.
	"siprec_answer_failed",
	// Room mixer teardown.
	"mixer_panic",
	// WebSocket legs (classifyWSReason, classifyWSDialError).
	"hangup", "peer_slow", "connection_reset", "ws_error", "ws_dial_failed",
	// MoQ legs.
	"moq_error",
	// WebRTC and WhatsApp media path loss.
	"ice_failure", "ice_failed", "ice_disconnected", "peer_closed", "dtls_failed",
	// LiveKit legs (lkmedia leaveReasonString and signal close paths).
	"livekit_client_initiated", "livekit_duplicate_identity",
	"livekit_server_shutdown", "livekit_kicked", "livekit_room_deleted",
	"livekit_state_mismatch", "livekit_join_failure", "livekit_migration",
	"livekit_signal_close", "livekit_room_closed", "livekit_user_unavailable",
	"livekit_user_rejected", "livekit_token_expired", "livekit_media_failure",
	"livekit_disconnected", "livekit_client_closed", "livekit_signal_closed",
	"livekit_signal_error",
	// LiveKit transport teardown (lkmedia Transport.cleanup), surfaced
	// through Transport.CloseReason().
	"livekit_pc_setup_failed", "livekit_add_track_failed",
	"livekit_publisher_failed", "livekit_subscriber_failed",
	"livekit_signal_loop_exit", "livekit_set_remote_desc_failed",
	"livekit_create_answer_failed", "livekit_set_local_desc_failed",
	"livekit_signal_send_failed", "livekit_set_publisher_remote_failed",
	// LiveKit participant legs torn down under the umbrella leg.
	"livekit_participant_left",
}

// disconnectReasonDescription documents the known reasons inline, since
// cdr.reason carries no enum.
func disconnectReasonDescription() string {
	return "Disconnect reason. Common SIP failures are mapped to named " +
		"reasons; unmapped 4xx/5xx/6xx codes appear as sip_{code}. This is " +
		"an open set — treat an unrecognized value as a new reason rather " +
		"than an error. Known values: " +
		strings.Join(KnownDisconnectReasons, ", ") + "."
}

// QualityDescription is the description for the quality object in leg.disconnected.
const QualityDescription = "RTP quality metrics. Omitted for WebRTC legs or unanswered legs with no media."

// TagDescriptions supplies the prose for each root-level tag. Every tag used by
// an operation must have an entry here — openapi-gen fails the generation
// otherwise, so a new route group cannot silently ship undeclared.
func TagDescriptions() map[string]string {
	return map[string]string{
		"Legs":              "Voice call legs (SIP or WebRTC)",
		"WebRTC":            "WebRTC peer connection establishment",
		"Rooms":             "Multi-party audio conference rooms, including audio bridges between room mixers",
		"SIP Registrations": "Inbound SIP AOR registrations and parked REGISTER attempts",
		"SIP Trunks":        "SIP trunks to upstream carriers and PBXs (REGISTER or static peering)",
		"Events":            "Real-time event stream and command channel (VSI)",
		"Observability":     "Metrics and health endpoints",
		"Instance":          "Drain mode: stop taking new calls while current calls end",
	}
}

// VSIConnectionTag tags the VSI connection lifecycle frames; it has no REST
// routes, so TagDescriptions() does not list it.
const VSIConnectionTag = "Connection"

// TagGroupMeta gathers tags under one documentation heading.
type TagGroupMeta struct {
	Name string
	Tags []string
}

// TagGroups lists, in display order, the headings documentation nests tags
// under. Emitted as x-tagGroups; every tag must be in exactly one group.
func TagGroups() []TagGroupMeta {
	return []TagGroupMeta{
		{"Legs", []string{"Legs", "WebRTC"}},
		{"Rooms", []string{"Rooms"}},
		{"SIP", []string{"SIP Trunks", "SIP Registrations"}},
		{"Server", []string{"Instance", "Observability"}},
		{"Events", []string{"Events", VSIConnectionTag}},
	}
}

// TagGroupProblems reports every tag in no group or in several, every group
// member that is not a tag, and every empty or repeated group. The spec
// generators refuse to run while it reports anything.
func TagGroupProblems() []string {
	return tagGroupProblems(TagGroups(), TagDescriptions())
}

func tagGroupProblems(groups []TagGroupMeta, descs map[string]string) []string {
	var out []string
	known := map[string]bool{VSIConnectionTag: true}
	for name := range descs {
		known[name] = true
	}
	owner := map[string]string{}
	seenGroup := map[string]bool{}
	for _, g := range groups {
		if seenGroup[g.Name] {
			out = append(out, fmt.Sprintf("TagGroups() declares group %q twice", g.Name))
		}
		seenGroup[g.Name] = true
		if len(g.Tags) == 0 {
			out = append(out, fmt.Sprintf("tag group %q has no tags", g.Name))
		}
		for _, tag := range g.Tags {
			if !known[tag] {
				out = append(out, fmt.Sprintf("tag group %q lists %q, which is not in TagDescriptions()", g.Name, tag))
			}
			if prev, dup := owner[tag]; dup {
				out = append(out, fmt.Sprintf("tag %q is in tag groups %q and %q", tag, prev, g.Name))
				continue
			}
			owner[tag] = g.Name
		}
	}
	for _, tag := range slices.Sorted(maps.Keys(known)) {
		if _, ok := owner[tag]; !ok {
			out = append(out, fmt.Sprintf("tag %q is in no group in TagGroups()", tag))
		}
	}
	return out
}

// SectionMeta names a sub-group of a tag's routes.
type SectionMeta struct {
	Name        string
	Description string
}

// TagSections lists, in display order, the sections that split a large tag.
// Every route and VSI command on one of these tags must name one of its
// sections.
func TagSections() map[string][]SectionMeta {
	return map[string][]SectionMeta{
		"Legs": {
			{"Lifecycle", "Originate, list, inspect and hang up legs"},
			{"Inbound calls", "Ring, challenge, pre-answer and answer inbound SIP calls"},
			{"Mute, deafen & hold", "Stop a leg's audio in either direction, or put a SIP call on hold"},
			{"Transfer", "Send and handle SIP REFER transfers"},
			{"DTMF & real-time text", "Send DTMF digits and T.140 text, and control their reception"},
			{"Playback & TTS", "Play audio files and synthesized speech to a leg"},
			{"Recording & SIPREC", "Record a leg locally or fork it to a SIPREC server"},
			{"Speech-to-text & AMD", "Transcribe a leg and detect answering machines"},
			{"AI agents", "Attach a conversational AI agent to a leg"},
			{"Audio streams", "Manage the additional audio streams of a multi-stream call"},
			{"Settings", "Routing role, audio filters and custom data"},
		},
		"Rooms": {
			{"Lifecycle", "Create, list, inspect and delete rooms"},
			{"Participants", "Add, move and remove legs, or join as a WebSocket audio participant"},
			{"Bridges", "Join two rooms' mixers"},
			{"Audio routing", "Control who hears whom in a room"},
			{"Playback & TTS", "Play audio files and synthesized speech into a room"},
			{"Recording & SIPREC", "Record the room mix locally or fork it to a SIPREC server"},
			{"Speech-to-text", "Transcribe every participant in a room"},
			{"AI agents", "Attach a conversational AI agent to a room"},
		},
	}
}

// SectionProblems reports every route, VSI command and event whose section
// is missing or undeclared, and every declared section nothing uses. The spec
// generators refuse to run while it reports anything.
func SectionProblems() []string {
	var out []string
	sections := TagSections()
	inSection := func(secs []SectionMeta, name string) bool {
		return slices.ContainsFunc(secs, func(s SectionMeta) bool { return s.Name == name })
	}
	dupes := func(owner string, secs []SectionMeta) {
		seen := map[string]bool{}
		for _, s := range secs {
			if seen[s.Name] {
				out = append(out, fmt.Sprintf("%s declares section %q twice", owner, s.Name))
			}
			seen[s.Name] = true
		}
	}
	for tag, secs := range sections {
		dupes(fmt.Sprintf("tag %q", tag), secs)
	}
	dupes("EventSections()", EventSections())

	used := map[string]bool{}
	restTags := map[string]bool{}
	check := func(what, tag, section string) {
		secs, sectioned := sections[tag]
		switch {
		case !sectioned && section != "":
			out = append(out, fmt.Sprintf("%s: Section %q, but tag %q has no sections", what, section, tag))
		case sectioned && !inSection(secs, section):
			out = append(out, fmt.Sprintf("%s: Section %q is not one of tag %q's sections in TagSections()", what, section, tag))
		}
	}
	for _, r := range RoutesMetadata() {
		tag := ""
		if len(r.Tags) > 0 {
			tag = r.Tags[0]
		}
		restTags[tag] = true
		check(r.Method+" "+r.Path, tag, r.Section)
		used[tag+"/"+r.Section] = true
	}
	for tag, secs := range sections {
		for _, s := range secs {
			if !used[tag+"/"+s.Name] {
				out = append(out, fmt.Sprintf("tag %q declares section %q, but no route uses it", tag, s.Name))
			}
		}
	}

	for _, c := range VSICommandsMetadata() {
		if !restTags[c.Tag] {
			out = append(out, fmt.Sprintf("VSI command %s: Tag %q is not a REST route tag", c.Name, c.Tag))
			continue
		}
		check("VSI command "+c.Name, c.Tag, c.Section)
	}

	usedEv := map[string]bool{}
	for _, ev := range EventsMetadata() {
		if !inSection(EventSections(), ev.Section) {
			out = append(out, fmt.Sprintf("event %s: Section %q is not declared in EventSections()", ev.Type, ev.Section))
		}
		usedEv[ev.Section] = true
	}
	for _, s := range EventSections() {
		if !usedEv[s.Name] {
			out = append(out, fmt.Sprintf("EventSections() declares %q, but no event uses it", s.Name))
		}
	}
	return out
}

// RoutesMetadata returns the authoritative list of all API routes with their
// OpenAPI metadata. Used by cmd/openapi-gen to produce openapi.yaml.
func RoutesMetadata() []RouteMeta {
	return []RouteMeta{
		// ── Legs ────────────────────────────────────────────────────────
		{
			Method: "POST", Path: "/legs", OperationID: "createLeg",
			Summary: "Originate an outbound leg",
			Description: "Originate a new outbound leg. The `type` field selects the transport: " +
				"`sip` originates a SIP INVITE; `whatsapp` originates a WhatsApp call through Meta; " +
				"`websocket` dials a remote WebSocket endpoint (audio is PCM in either binary or " +
				"`json_base64` framing, with bidirectional text and caller-supplied X-/P- headers); " +
				"`livekit_room` joins an external LiveKit room as a participant. " +
				"WebRTC legs are not created here: the browser initiates them by sending its SDP offer " +
				"to `POST /webrtc/offer`, which answers and returns the new leg's ID. " +
				"For `sip` legs, `outbound_proxy` sets the next hop for this INVITE as a loose " +
				"`Route` header, leaving the Request-URI unchanged. It outranks the matched trunk's " +
				"`outbound_proxy` and `SIP_OUTBOUND_PROXY`; a `to` that resolves to an AOR " +
				"registered to this server outranks all three and is delivered to the bound contact. " +
				"`trunk_id` places a `sip` leg through a specific SIP trunk; it takes precedence over " +
				"selecting a trunk by matching `from` against trunk AORs.",
			Tags:        []string{"Legs"},
			Section:     "Lifecycle",
			RequestType: CreateLegRequest{},
			Responses: map[int]ResponseMeta{
				201: {Description: "Leg created", Type: LegView{}},
				400: {Description: "Invalid JSON, bad URI/URL, unknown codec, or unsupported type"},
				404: {Description: "Unknown `trunk_id`, or a `streams[].room_id` that does not exist"},
				503: {Description: "Instance is drained or shutting down and not accepting new legs or rooms (with Retry-After)"},
			},
		},
		{
			Method: "GET", Path: "/legs", OperationID: "listLegs",
			Summary: "List all active legs",
			Tags:    []string{"Legs"},
			Section: "Lifecycle",
			Responses: map[int]ResponseMeta{
				200: {Description: "Array of legs", Type: []LegView{}},
			},
		},
		{
			Method: "GET", Path: "/legs/websocket", OperationID: "wsLeg",
			Summary: "Connect a WebSocket as a leg (HTTP upgrade)",
			Description: "Upgrades the HTTP request to a WebSocket and creates a `websocket_in` leg. " +
				"Query parameters: `sample_rate` (8000/16000/24000/48000; default 16000); " +
				"`wire_format` (`binary` default, or `json_base64`); `sample_format` (`s16le` only in v1); " +
				"`room_id` to auto-add the leg to a room; `app_id` for event filtering; `rtt=true` to " +
				"enable the bidirectional text channel; `webhook_url`/`webhook_secret` for per-leg event " +
				"routing. X-* and P-* request headers (plus Authorization) are captured into the leg's " +
				"`headers` map and surfaced on `leg.ringing` and in `LegView`. The leg goes straight to " +
				"`connected` (no ringing/answer flow). Audio frames carry PCM16-LE mono at `sample_rate`; " +
				"with `wire_format=binary` each WebSocket binary frame is exactly one 20ms PCM frame, with " +
				"`json_base64` the same payload is wrapped as `{\"type\":\"audio\",\"audio\":\"<base64>\"}`. " +
				"Text and control messages always use JSON text frames: `{\"type\":\"text\",\"text\":...}`, " +
				"`{\"type\":\"ping\",\"event_id\":N}`/`{\"type\":\"pong\",\"event_id\":N}`, and " +
				"`{\"type\":\"hangup\"}` to terminate from the peer side.",
			Tags:    []string{"Legs"},
			Section: "Lifecycle",
			Responses: map[int]ResponseMeta{
				101: {Description: "Switching Protocols — WebSocket upgrade succeeded"},
				400: {Description: "Invalid query parameters"},
				500: {Description: "Room create failure"},
				503: {Description: "Instance is drained or shutting down and not accepting new legs or rooms (with Retry-After)"},
			},
		},
		{
			Method: "CONNECT", Path: "/legs/moq", OperationID: "moqLeg",
			Summary: "Connect a MoQ (Media over QUIC) leg (WebTransport extended-CONNECT, experimental)",
			Description: "**Actual HTTP method: `CONNECT`** (HTTP/3 extended-CONNECT for WebTransport). " +
				"OpenAPI 3.1 does not define `connect` as a path-item method, so this operation is documented " +
				"under `post` with an `x-actual-method: CONNECT` extension. Standard HTTP clients (e.g. `curl -X POST`) " +
				"will receive `405 Method Not Allowed` — use a WebTransport-capable HTTP/3 client.\n\n" +
				"**Experimental / PoC.** Upgrades an HTTP/3 extended-CONNECT request to a WebTransport session " +
				"and creates an inbound MoQ leg. Reachable only over HTTP/3 on the MoQ listener (not on the regular " +
				"HTTP/1.1 chi listener). Requires `MOQ_ENABLED=true` plus `MOQ_TLS_CERT_FILE` and `MOQ_TLS_KEY_FILE`. " +
				"Speaks IETF draft-22 of moq-transport (via `MoQ-it/moqt`); clients should offer WebTransport " +
				"application protocol `moqt-22`, and clients speaking other drafts do not interoperate. Media is " +
				"bidirectional within a single MoQ session per leg: the server publishes namespace `mix`/track " +
				"`audio` (downlink, room mix) and, once the client publishes namespace `mic`, subscribes to " +
				"`mic`/track `audio` (uplink, leg mic). Audio is Opus framed one frame per MoQ Object (LOC-style) " +
				"at 48 kHz mono, 20 ms frames. Query parameters: `sample_rate` (only " +
				"`48000` is accepted — the encoder/decoder are hard-wired to 48 kHz; default 48000); `room_id` to " +
				"auto-add the leg to a room; `app_id` for event filtering; `webhook_url`/`webhook_secret` for " +
				"per-leg event routing. X-* and P-* request headers (plus Authorization) are captured into the " +
				"leg's `headers` map and surfaced on `LegView`. The leg goes straight to `connected` (no " +
				"ringing/answer flow); no DTMF, no RTT, and event parity is limited to `leg.connected` / " +
				"`leg.disconnected`.",
			Tags:    []string{"Legs"},
			Section: "Lifecycle",
			Responses: map[int]ResponseMeta{
				200: {Description: "WebTransport extended-CONNECT accepted; MoQ session established (no JSON body — the response is the upgraded WebTransport session)", NoBody: true},
				400: {Description: "Invalid query parameters or config"},
				500: {Description: "Room create failure"},
				503: {Description: "MoQ endpoint is not enabled (`MOQ_ENABLED=false`), or the instance is drained or shutting down and not accepting new legs"},
			},
		},
		{
			Method: "GET", Path: "/legs/{id}", OperationID: "getLeg",
			Summary: "Get a single leg",
			Tags:    []string{"Legs"},
			Section: "Lifecycle",
			Responses: map[int]ResponseMeta{
				200: {Description: "Leg details", Type: LegView{}},
				404: {Description: "Leg not found"},
			},
		},
		{
			Method: "DELETE", Path: "/legs/{id}", OperationID: "deleteLeg",
			Summary: "Hang up a leg (asynchronous)",
			Description: "Validates the leg exists and queues a hangup. The HTTP call returns 202 as soon as the leg is " +
				"found; the SIP work and cleanup run in the background, and the eventual disconnection is observed via " +
				"the `leg.disconnected` event.\n\n" +
				"Without a request body the leg ends with `cdr.reason: \"api_hangup\"`: SIP BYE on connected legs, or, " +
				"on unanswered inbound legs, the INVITE is dropped without any final SIP response.\n\n" +
				"With `{\"reason\": \"<value>\"}` and an unanswered SIP inbound leg (state `ringing` or `early_media`), " +
				"VoiceBlender sends a final non-2xx response instead of BYE/cancel: `busy`→486, `declined`/`rejected`→" +
				"603, `unavailable`→480, `not_found`→404, `forbidden`→403, `server_error`→500. The reason value is " +
				"passed through to `leg.disconnected`'s `cdr.reason`.\n\n" +
				"For connected legs the request body is ignored.",
			Tags:         []string{"Legs"},
			Section:      "Lifecycle",
			RequestType:  DeleteLegRequest{},
			OptionalBody: true,
			Responses: map[int]ResponseMeta{
				202: {Description: "Hangup queued"},
				400: {Description: "Unknown reason value"},
				404: {Description: "Leg not found"},
			},
		},
		{
			Method: "POST", Path: "/legs/{id}/answer", OperationID: "answerLeg",
			Summary: "Answer a ringing or early-media inbound SIP leg (asynchronous)",
			Description: "Signals the inbound-call goroutine to send 200 OK. The HTTP call returns 202 immediately; " +
				"the actual SIP 200 OK is sent in the background, and the leg's transition is observed via " +
				"`leg.connected`. Pre-condition failures (wrong state, unknown codec) still return 4xx synchronously. " +
				"When the caller offers several m=audio sections they are all accepted; `streams` optionally " +
				"routes each accepted stream beyond the primary into its own room, applied once the answer " +
				"is negotiated.",
			Tags:         []string{"Legs"},
			Section:      "Inbound calls",
			RequestType:  AnswerLegRequest{},
			OptionalBody: true,
			Responses: map[int]ResponseMeta{
				202: {Description: "Answer queued"},
				400: {Description: "Not a SIP inbound leg, invalid body, or codec not in offer"},
				404: {Description: "Leg not found"},
				409: {Description: "Leg is not in ringing or early_media state"},
			},
		},
		{
			Method: "POST", Path: "/legs/{id}/ring", OperationID: "ringLeg",
			Summary: "Send 180 Ringing on a ringing inbound SIP leg (asynchronous)",
			Description: "Queues a SIP 180 Ringing provisional response with no SDP. " +
				"Use when `SIP_AUTO_RINGING=false` (the default) and you want to indicate " +
				"alerting before deciding to early-media or answer. Idempotent: each call " +
				"emits another 180 — receivers tolerate re-sends. The HTTP call returns 202 " +
				"as soon as the request is validated; SIP-level send failures surface as " +
				"`leg.command_failed` with `command=\"ring\"`.",
			Tags:         []string{"Legs"},
			Section:      "Inbound calls",
			RequestType:  RingLegRequest{},
			OptionalBody: true,
			Responses: map[int]ResponseMeta{
				202: {Description: "180 Ringing queued"},
				400: {Description: "Not a SIP inbound leg, or custom_data over the size limit"},
				404: {Description: "Leg not found"},
				409: {Description: "Leg is not in ringing state"},
			},
		},
		{
			Method: "POST", Path: "/legs/{id}/challenge", OperationID: "challengeLeg",
			Summary: "Challenge a ringing inbound SIP leg with a 401 digest auth request",
			Description: "Sends a SIP 401 Unauthorized carrying a `WWW-Authenticate` digest challenge on " +
				"an unanswered inbound INVITE. The current leg is torn down (a `leg.disconnected` with " +
				"`reason=\"challenged\"` is published); the UAC's credentialed re-INVITE arrives as a new " +
				"inbound call surfaced via `leg.ringing` with `authenticated=true` once VoiceBlender " +
				"verifies the response against the supplied credential. Provide either `password` or `ha1`. " +
				"An invalid retry is answered with 403 Forbidden and never surfaced.",
			Tags:        []string{"Legs"},
			Section:     "Inbound calls",
			RequestType: ChallengeRequest{},
			Responses: map[int]ResponseMeta{
				202: {Description: "401 challenge queued"},
				400: {Description: "Not a SIP inbound leg, or missing realm/credential"},
				404: {Description: "Leg not found"},
				409: {Description: "Leg is not in ringing or early_media state"},
			},
		},
		{
			Method: "POST", Path: "/legs/{id}/early-media", OperationID: "earlyMediaLeg",
			Summary: "Enable early media on a ringing inbound SIP leg (asynchronous)",
			Description: "Queues a SIP 183 Session Progress with SDP and the RTP/codec setup. The HTTP call returns 202 " +
				"as soon as the request is validated; the leg transitions to `early_media` state asynchronously, " +
				"observable via `leg.early_media`. Setup failures surface as `leg.command_failed` with " +
				"`command=\"early_media\"`.",
			Tags:         []string{"Legs"},
			Section:      "Inbound calls",
			RequestType:  EarlyMediaLegRequest{},
			OptionalBody: true,
			Responses: map[int]ResponseMeta{
				202: {Description: "Early media queued"},
				400: {Description: "Not a SIP inbound leg or codec not in offer"},
				404: {Description: "Leg not found"},
				409: {Description: "Leg is not in ringing state"},
			},
		},
		{
			Method: "POST", Path: "/legs/{id}/mute", OperationID: "muteLeg",
			Summary: "Mute a leg",
			Description: "A muted leg's audio is excluded from the room mix and speaking events " +
				"are suppressed. Taps (recording/STT) still receive the muted leg's own audio.",
			Tags:    []string{"Legs"},
			Section: "Mute, deafen & hold",
			Responses: map[int]ResponseMeta{
				200: {Description: "Leg muted"},
				404: {Description: "Leg not found"},
			},
		},
		{
			Method: "DELETE", Path: "/legs/{id}/mute", OperationID: "unmuteLeg",
			Summary: "Unmute a leg",
			Tags:    []string{"Legs"},
			Section: "Mute, deafen & hold",
			Responses: map[int]ResponseMeta{
				200: {Description: "Leg unmuted"},
				404: {Description: "Leg not found"},
			},
		},
		{
			Method: "POST", Path: "/legs/{id}/deaf", OperationID: "deafLeg",
			Summary: "Deafen a leg",
			Description: "A deaf leg stops receiving the room mix. Its own audio is still " +
				"contributed to the mix and still reaches taps (recording/STT) unless it is also muted.",
			Tags:    []string{"Legs"},
			Section: "Mute, deafen & hold",
			Responses: map[int]ResponseMeta{
				200: {Description: "Leg deafened"},
				404: {Description: "Leg not found"},
			},
		},
		{
			Method: "DELETE", Path: "/legs/{id}/deaf", OperationID: "undeafLeg",
			Summary: "Undeafen a leg",
			Tags:    []string{"Legs"},
			Section: "Mute, deafen & hold",
			Responses: map[int]ResponseMeta{
				200: {Description: "Leg undeafened"},
				404: {Description: "Leg not found"},
			},
		},
		{
			Method: "POST", Path: "/legs/{id}/hold", OperationID: "holdLeg",
			Summary: "Put a SIP call on hold (asynchronous)",
			Description: "Queues a re-INVITE with `sendonly` SDP direction. The HTTP call returns 202 as soon as the " +
				"leg is validated; the re-INVITE is sent in the background and success surfaces as `leg.hold`. " +
				"Failures surface as `leg.command_failed` with `command=\"hold\"`. The RTP timeout is paused while " +
				"held, and a 2-hour auto-hangup timer starts.",
			Tags:    []string{"Legs"},
			Section: "Mute, deafen & hold",
			Responses: map[int]ResponseMeta{
				202: {Description: "Hold queued"},
				400: {Description: "Not a SIP leg"},
				404: {Description: "Leg not found"},
				409: {Description: "Hold not supported for this leg type (e.g. WhatsApp)"},
			},
		},
		{
			Method: "DELETE", Path: "/legs/{id}/hold", OperationID: "unholdLeg",
			Summary: "Resume a held SIP call (asynchronous)",
			Description: "Queues a re-INVITE with `sendrecv` SDP direction. The HTTP call returns 202; success surfaces " +
				"as `leg.unhold`, failures as `leg.command_failed` with `command=\"unhold\"`.",
			Tags:    []string{"Legs"},
			Section: "Mute, deafen & hold",
			Responses: map[int]ResponseMeta{
				202: {Description: "Unhold queued"},
				400: {Description: "Not a SIP leg"},
				404: {Description: "Leg not found"},
				409: {Description: "Hold not supported for this leg type (e.g. WhatsApp)"},
			},
		},
		{
			Method: "POST", Path: "/legs/{id}/transfer", OperationID: "transferLeg",
			Summary: "Transfer a SIP leg via REFER (asynchronous)",
			Description: "Asynchronously transfers a SIP leg. The HTTP call returns 202 as soon as the request is validated; " +
				"the REFER is sent in the background and its outcome is surfaced through `leg.transfer_initiated` / " +
				"`leg.transfer_progress` / `leg.transfer_completed` / `leg.transfer_failed` events. " +
				"Blind transfer when `replaces_leg_id` is omitted; attended transfer when present (the named leg's dialog " +
				"identity is embedded as a Replaces parameter per RFC 3891). On terminal 2xx the leg (and the replaces leg, " +
				"if any) is hung up automatically.",
			Tags:        []string{"Legs"},
			Section:     "Transfer",
			RequestType: TransferRequest{},
			Responses: map[int]ResponseMeta{
				202: {Description: "Transfer request accepted for processing"},
				400: {Description: "Missing or invalid target URI (including URIs without a host such as sip:)"},
				404: {Description: "Leg not found"},
				409: {Description: "Leg not connected or held, not a SIP leg, or replaces_leg_id is invalid"},
			},
		},
		{
			Method: "POST", Path: "/legs/{id}/transfer/accept", OperationID: "acceptTransfer",
			Summary: "Accept a parked inbound REFER",
			Description: "Accepts an inbound transfer surfaced via `leg.transfer_requested` (default app-driven model, " +
				"`SIP_REFER_AUTO_DIAL=false`). Sends `202 Accepted` to the referrer and a `NOTIFY` sipfrag `100 Trying`, " +
				"keeping the refer subscription open. `{id}` is the referrer leg (the leg that received the REFER). " +
				"After accepting, re-bridge as needed and report progress via `.../transfer/progress` and the outcome via " +
				"`.../transfer/complete`.",
			Tags:    []string{"Legs"},
			Section: "Transfer",
			Responses: map[int]ResponseMeta{
				202: {Description: "Accept queued (202 + NOTIFY 100 sent)"},
				404: {Description: "No pending transfer for the leg (unknown or already decided)"},
			},
		},
		{
			Method: "POST", Path: "/legs/{id}/transfer/progress", OperationID: "transferProgress",
			Summary: "Report interim transfer progress",
			Description: "Sends an interim sipfrag `NOTIFY` (e.g. `180 Ringing`) on an accepted inbound transfer so the " +
				"referrer's UA reflects real progress. The subscription stays active.",
			Tags:        []string{"Legs"},
			Section:     "Transfer",
			RequestType: TransferProgressRequest{},
			Responses: map[int]ResponseMeta{
				202: {Description: "Progress NOTIFY queued"},
				400: {Description: "status_code out of range (must be 100-699)"},
				404: {Description: "No accepted transfer for the leg"},
			},
		},
		{
			Method: "POST", Path: "/legs/{id}/transfer/complete", OperationID: "completeTransfer",
			Summary: "Complete an accepted inbound transfer",
			Description: "Terminates an accepted inbound transfer with a final sipfrag `NOTIFY` and emits " +
				"`leg.transfer_completed` (on success) or `leg.transfer_failed`. `success:true` sends `200 OK`; otherwise " +
				"`status_code`/`reason` (default 500) carry the failure. The referrer leg is left for the app to hang up.",
			Tags:        []string{"Legs"},
			Section:     "Transfer",
			RequestType: TransferCompleteRequest{},
			Responses: map[int]ResponseMeta{
				202: {Description: "Terminal NOTIFY queued"},
				404: {Description: "No accepted transfer for the leg (accept it first)"},
			},
		},
		{
			Method: "POST", Path: "/legs/{id}/transfer/decline", OperationID: "declineTransfer",
			Summary: "Decline a parked inbound REFER",
			Description: "Rejects a parked (not-yet-accepted) inbound transfer, replying to the referrer with a non-2xx " +
				"(`603 Decline` by default; override via `code`/`reason`) and emitting `leg.transfer_failed`.",
			Tags:         []string{"Legs"},
			Section:      "Transfer",
			RequestType:  TransferDeclineRequest{},
			OptionalBody: true,
			Responses: map[int]ResponseMeta{
				202: {Description: "Decline queued"},
				404: {Description: "No pending transfer for the leg (unknown or already accepted)"},
			},
		},
		{
			Method: "POST", Path: "/legs/{id}/dtmf", OperationID: "sendDTMF",
			Summary:     "Send DTMF digits on a leg",
			Tags:        []string{"Legs"},
			Section:     "DTMF & real-time text",
			RequestType: DTMFRequest{},
			Responses: map[int]ResponseMeta{
				200: {Description: "Digits sent"},
				400: {Description: "Invalid JSON or empty digits"},
				404: {Description: "Leg not found"},
				500: {Description: "DTMF writer unavailable"},
			},
		},
		{
			Method: "POST", Path: "/legs/{id}/dtmf/accept", OperationID: "acceptDTMFLeg",
			Summary: "Enable DTMF reception on a leg",
			Description: "Allow this leg to receive DTMF digits broadcast from other legs in the same room. " +
				"This is the default state for new legs.",
			Tags:    []string{"Legs"},
			Section: "DTMF & real-time text",
			Responses: map[int]ResponseMeta{
				200: {Description: "DTMF reception enabled"},
				404: {Description: "Leg not found"},
			},
		},
		{
			Method: "POST", Path: "/legs/{id}/dtmf/reject", OperationID: "rejectDTMFLeg",
			Summary: "Disable DTMF reception on a leg",
			Description: "Block this leg from receiving DTMF digits broadcast from other legs in the same room. " +
				"DTMF received from this leg's own far end is still emitted as a leg.dtmf event.",
			Tags:    []string{"Legs"},
			Section: "DTMF & real-time text",
			Responses: map[int]ResponseMeta{
				200: {Description: "DTMF reception disabled"},
				404: {Description: "Leg not found"},
			},
		},
		{
			Method: "POST", Path: "/legs/{id}/rtt", OperationID: "sendRTT",
			Summary: "Send Real-Time Text (T.140) on a SIP leg",
			Description: "Sends UTF-8 text on the leg's RTT (T.140 / RFC 4103) media stream. " +
				"Requires that the SDP offer/answer agreed on an m=text section with the remote UA. " +
				"Enable RTT on the server with RTT_ENABLED=true.",
			Tags:        []string{"Legs"},
			Section:     "DTMF & real-time text",
			RequestType: RTTRequest{},
			Responses: map[int]ResponseMeta{
				200: {Description: "Text sent"},
				400: {Description: "Invalid JSON or empty text"},
				404: {Description: "Leg not found"},
				409: {Description: "RTT was not negotiated for this leg"},
				500: {Description: "Send failed"},
			},
		},
		{
			Method: "POST", Path: "/legs/{id}/rtt/accept", OperationID: "acceptRTTLeg",
			Summary: "Enable RTT reception on a leg",
			Description: "Allow this leg to receive RTT text broadcast from other legs in the same room and to " +
				"emit rtt.received events for incoming text. Default state for new legs.",
			Tags:    []string{"Legs"},
			Section: "DTMF & real-time text",
			Responses: map[int]ResponseMeta{
				200: {Description: "RTT reception enabled"},
				404: {Description: "Leg not found"},
			},
		},
		{
			Method: "POST", Path: "/legs/{id}/rtt/reject", OperationID: "rejectRTTLeg",
			Summary: "Disable RTT reception on a leg",
			Description: "Block this leg from receiving RTT text broadcast from other legs in the same room and " +
				"suppress rtt.received events for this leg.",
			Tags:    []string{"Legs"},
			Section: "DTMF & real-time text",
			Responses: map[int]ResponseMeta{
				200: {Description: "RTT reception disabled"},
				404: {Description: "Leg not found"},
			},
		},
		{
			Method: "POST", Path: "/legs/{id}/play", OperationID: "playLeg",
			Summary:     "Start audio playback to a leg",
			Tags:        []string{"Legs"},
			Section:     "Playback & TTS",
			RequestType: PlaybackRequest{},
			Responses: map[int]ResponseMeta{
				200: {Description: "Playback started"},
				400: {Description: "Invalid JSON or volume out of range"},
				404: {Description: "Leg not found"},
				409: {Description: "Leg has no audio writer"},
			},
		},
		{
			Method: "PATCH", Path: "/legs/{id}/play/{playbackID}", OperationID: "volumePlayLeg",
			Summary:     "Change the volume of an active leg playback",
			Tags:        []string{"Legs"},
			Section:     "Playback & TTS",
			RequestType: VolumeRequest{},
			Responses: map[int]ResponseMeta{
				200: {Description: "Volume updated"},
				400: {Description: "Invalid JSON or volume out of range"},
				404: {Description: "Playback not found"},
			},
		},
		{
			Method: "DELETE", Path: "/legs/{id}/play/{playbackID}", OperationID: "stopPlayLeg",
			Summary: "Stop audio playback on a leg",
			Tags:    []string{"Legs"},
			Section: "Playback & TTS",
			Responses: map[int]ResponseMeta{
				200: {Description: "Playback stopped"},
				404: {Description: "No playback in progress"},
			},
		},
		{
			Method: "POST", Path: "/legs/{id}/tts", OperationID: "ttsLeg",
			Summary: "Synthesize speech and play it on a leg",
			Description: "Synthesizes the provided text using the configured TTS provider and plays the audio on the leg. " +
				"When `TTS_CACHE_ENABLED=true`, identical requests (same text, voice, model, language, and prompt) are stored on disk in `TTS_CACHE_DIR` and persist across restarts, without calling the external provider.",
			Tags:        []string{"Legs"},
			Section:     "Playback & TTS",
			RequestType: TTSRequest{},
			Responses: map[int]ResponseMeta{
				200: {Description: "TTS playback started"},
				400: {Description: "Invalid JSON, missing text/voice, or volume out of range"},
				404: {Description: "Leg not found"},
				409: {Description: "Leg has no audio writer"},
				503: {Description: "No API key provided for the selected provider"},
			},
		},
		{
			Method: "POST", Path: "/legs/{id}/tts/preflight", OperationID: "preflightTTSLeg",
			Summary: "Synthesize speech and hold it for a later commit",
			Description: "Stages a speculative reply. The audio is synthesized and buffered in memory but not played, so that committing it starts playback with no synthesis delay. " +
				"Intended for the turn-taking loop of a voice agent: start a draft reply on the `eager_end_of_turn` `stt.turn` event, then commit it on `end_of_turn` or discard it on `turn_resumed`. " +
				"A `tts.staged` event reports when the audio is ready; synthesis failures are reported on `tts.error`. " +
				"Staged utterances are dropped after `TTS_PREFLIGHT_TTL` or when the leg ends, and at most `TTS_PREFLIGHT_MAX_PER_LEG` may be staged on one leg at a time. Preflight is leg-scoped; use `POST /rooms/{id}/tts` for room announcements.",
			Tags:        []string{"Legs"},
			Section:     "Playback & TTS",
			RequestType: TTSRequest{},
			Responses: map[int]ResponseMeta{
				200: {Description: "TTS staged"},
				400: {Description: "Invalid JSON, missing text/voice, or volume out of range"},
				404: {Description: "Leg not found"},
				409: {Description: "Leg has no audio writer, or too many staged utterances on this leg"},
				503: {Description: "No API key provided for the selected provider"},
			},
		},
		{
			Method: "POST", Path: "/legs/{id}/tts/{ttsID}/commit", OperationID: "commitTTSLeg",
			Summary: "Play a staged TTS utterance",
			Description: "Starts playback of an utterance staged by the preflight endpoint. Returns immediately, before synthesis has necessarily finished; failure is reported asynchronously on `tts.error`, exactly as for `POST /legs/{id}/tts`. " +
				"Once committed, stop playback with `DELETE /legs/{id}/play/{playbackID}` using the same `tts_id`.",
			Tags:    []string{"Legs"},
			Section: "Playback & TTS",
			Responses: map[int]ResponseMeta{
				200: {Description: "TTS committed; playback starts as soon as the audio is ready"},
				404: {Description: "No staged TTS with that id"},
				409: {Description: "Staged TTS already committed"},
			},
		},
		{
			Method: "DELETE", Path: "/legs/{id}/tts/{ttsID}", OperationID: "discardTTSLeg",
			Summary:     "Drop a staged TTS utterance without playing it",
			Description: "Discards an utterance staged by the preflight endpoint, aborting synthesis if it is still in flight. Already-committed utterances are stopped with `DELETE /legs/{id}/play/{playbackID}` instead.",
			Tags:        []string{"Legs"},
			Section:     "Playback & TTS",
			Responses: map[int]ResponseMeta{
				200: {Description: "Staged TTS discarded"},
				404: {Description: "No staged TTS with that id"},
				409: {Description: "Staged TTS already committed"},
			},
		},
		{
			Method: "POST", Path: "/legs/{id}/record", OperationID: "recordLeg",
			Summary: "Start recording a leg to a WAV file",
			Description: "For SIP legs, recording is stereo (left=incoming, right=outgoing). " +
				"For legs in a room, stereo at 16kHz (left=participant audio, right=mixed-minus-self).",
			Tags:         []string{"Legs"},
			Section:      "Recording & SIPREC",
			RequestType:  RecordRequest{},
			OptionalBody: true,
			Responses: map[int]ResponseMeta{
				200: {Description: "Recording started"},
				400: {Description: "Invalid storage type, S3 not configured, or invalid S3 credentials"},
				404: {Description: "Leg not found"},
				409: {Description: "Leg has no audio reader or room not found"},
				500: {Description: "Failed to create recording file"},
			},
		},
		{
			Method: "DELETE", Path: "/legs/{id}/record", OperationID: "stopRecordLeg",
			Summary: "Stop recording a leg",
			Tags:    []string{"Legs"},
			Section: "Recording & SIPREC",
			Responses: map[int]ResponseMeta{
				200: {Description: "Recording stopped"},
				404: {Description: "No recording in progress"},
			},
		},
		{
			Method: "POST", Path: "/legs/{id}/record/pause", OperationID: "pauseRecordLeg",
			Summary: "Pause a leg recording",
			Description: "Replaces incoming audio with silence on the active recording until " +
				"`/record/resume` is called. The WAV's timeline is preserved (silent gap where " +
				"audio was paused), so reviewers can see exactly when sensitive data was excluded. " +
				"Idempotent: calling while already paused returns `status: already_paused`.",
			Tags:    []string{"Legs"},
			Section: "Recording & SIPREC",
			Responses: map[int]ResponseMeta{
				200: {Description: "Recording paused (or already paused)"},
				404: {Description: "No recording in progress"},
			},
		},
		{
			Method: "POST", Path: "/legs/{id}/record/resume", OperationID: "resumeRecordLeg",
			Summary: "Resume a paused leg recording",
			Description: "Resumes writing real audio after a prior `/record/pause`. Idempotent: " +
				"calling while not paused returns `status: not_paused`.",
			Tags:    []string{"Legs"},
			Section: "Recording & SIPREC",
			Responses: map[int]ResponseMeta{
				200: {Description: "Recording resumed (or was not paused)"},
				404: {Description: "No recording in progress"},
			},
		},
		{
			Method: "POST", Path: "/legs/{id}/stt", OperationID: "sttLeg",
			Summary:      "Start real-time speech-to-text on a leg",
			Tags:         []string{"Legs"},
			Section:      "Speech-to-text & AMD",
			RequestType:  STTRequest{},
			OptionalBody: true,
			Responses: map[int]ResponseMeta{
				200: {Description: "STT started"},
				404: {Description: "Leg not found"},
				409: {Description: "Leg not connected, STT already running, no audio reader, or the leg's audio is per-stream (transcribe its room instead)"},
				503: {Description: "No ElevenLabs API key provided"},
			},
		},
		{
			Method: "DELETE", Path: "/legs/{id}/stt", OperationID: "stopSTTLeg",
			Summary: "Stop speech-to-text on a leg",
			Tags:    []string{"Legs"},
			Section: "Speech-to-text & AMD",
			Responses: map[int]ResponseMeta{
				200: {Description: "STT stopped"},
				404: {Description: "No STT in progress"},
			},
		},
		{
			Method: "POST", Path: "/legs/{id}/stt/finalize", OperationID: "finalizeSTTLeg",
			Summary: "Flush the STT buffer on a leg without stopping STT",
			Description: "Forces the provider to emit a final transcript for the audio buffered so far while the session keeps running, so a caller that knows the speaker has finished does not have to wait for the provider's own endpointing. " +
				"Only the `deepgram` and `speechmatics` providers support this; `deepgram_flux`, `azure` and `elevenlabs` answer 501 — /v2/listen has no flush message, and Flux reports turn ends itself on stt.turn. " +
				"On `speechmatics` the flush also emits an stt.turn end_of_turn event, because it is a forced end of utterance. " +
				"The flushed transcript arrives on the usual stt.text event with is_final true — a segment containing no speech produces no event at all, so do not block on one.",
			Tags:    []string{"Legs"},
			Section: "Speech-to-text & AMD",
			Responses: map[int]ResponseMeta{
				200: {Description: "Final transcript requested"},
				404: {Description: "No STT in progress"},
				409: {Description: "STT session not connected or the flush failed"},
				501: {Description: "The active STT provider does not support finalize"},
			},
		},
		{
			Method: "POST", Path: "/legs/{id}/agent/elevenlabs", OperationID: "agentLegElevenLabs",
			Summary:     "Attach an ElevenLabs agent (ElevenAgents) to a leg",
			Description: "Bridges audio bidirectionally with an ElevenLabs Agents (formerly Conversational AI) agent. Standalone legs use direct audio; legs in a room use mixer taps. The agent's configured input and output audio formats are detected and converted automatically.",
			Tags:        []string{"Legs"},
			Section:     "AI agents",
			RequestType: ElevenLabsAgentRequest{},
			Responses: map[int]ResponseMeta{
				200: {Description: "Agent started"},
				400: {Description: "Invalid JSON or missing agent_id"},
				404: {Description: "Leg not found"},
				409: {Description: "Leg not connected, agent already attached, or no audio reader/writer"},
				503: {Description: "No ElevenLabs API key provided"},
			},
		},
		{
			Method: "POST", Path: "/legs/{id}/agent/vapi", OperationID: "agentLegVAPI",
			Summary:     "Attach a VAPI agent to a leg",
			Description: "Bridges audio bidirectionally with a VAPI conversational AI agent. Standalone legs use direct audio; legs in a room use mixer taps.",
			Tags:        []string{"Legs"},
			Section:     "AI agents",
			RequestType: VAPIAgentRequest{},
			Responses: map[int]ResponseMeta{
				200: {Description: "Agent started"},
				400: {Description: "Invalid JSON or missing assistant_id"},
				404: {Description: "Leg not found"},
				409: {Description: "Leg not connected, agent already attached, or no audio reader/writer"},
				503: {Description: "No VAPI API key provided"},
			},
		},
		{
			Method: "POST", Path: "/legs/{id}/agent/pipecat", OperationID: "agentLegPipecat",
			Summary:     "Attach a Pipecat bot to a leg",
			Description: "Bridges audio bidirectionally with a self-hosted Pipecat bot via WebSocket. Standalone legs use direct audio; legs in a room use mixer taps.",
			Tags:        []string{"Legs"},
			Section:     "AI agents",
			RequestType: PipecatAgentRequest{},
			Responses: map[int]ResponseMeta{
				200: {Description: "Agent started"},
				400: {Description: "Invalid JSON or missing websocket_url"},
				404: {Description: "Leg not found"},
				409: {Description: "Leg not connected, agent already attached, or no audio reader/writer"},
			},
		},
		{
			Method: "POST", Path: "/legs/{id}/agent/deepgram", OperationID: "agentLegDeepgram",
			Summary:     "Attach a Deepgram Voice Agent to a leg",
			Description: "Bridges audio bidirectionally with a Deepgram Voice Agent. Standalone legs use direct audio; legs in a room use mixer taps.",
			Tags:        []string{"Legs"},
			Section:     "AI agents",
			RequestType: DeepgramAgentRequest{},
			Responses: map[int]ResponseMeta{
				200: {Description: "Agent started"},
				400: {Description: "Invalid JSON"},
				404: {Description: "Leg not found"},
				409: {Description: "Leg not connected, agent already attached, or no audio reader/writer"},
				503: {Description: "No Deepgram API key provided"},
			},
		},
		{
			Method: "POST", Path: "/legs/{id}/agent/message", OperationID: "agentLegMessage",
			Summary:     "Inject a message into a running agent session on a leg",
			Description: "Sends a context message or instruction to the running agent. Supported by Deepgram (InjectAgentMessage), Pipecat (TextFrame), VAPI (control URL) and ElevenLabs (contextual_update, which informs the agent without interrupting it or prompting a reply).",
			Tags:        []string{"Legs"},
			Section:     "AI agents",
			RequestType: AgentMessageRequest{},
			Responses: map[int]ResponseMeta{
				200: {Description: "Message sent"},
				400: {Description: "Invalid JSON or missing message"},
				404: {Description: "No agent attached to this leg"},
				409: {Description: "Agent session not running"},
				501: {Description: "Provider does not support message injection"},
			},
		},
		{
			Method: "DELETE", Path: "/legs/{id}/agent", OperationID: "stopAgentLeg",
			Summary: "Detach the agent from a leg",
			Tags:    []string{"Legs"},
			Section: "AI agents",
			Responses: map[int]ResponseMeta{
				200: {Description: "Agent stopped"},
				404: {Description: "No agent attached to this leg"},
			},
		},
		{
			Method: "POST", Path: "/legs/{id}/amd", OperationID: "startAMDLeg",
			Summary:     "Start answering machine detection on a connected leg",
			Tags:        []string{"Legs"},
			Section:     "Speech-to-text & AMD",
			RequestType: AMDParams{},
			Responses: map[int]ResponseMeta{
				200: {Description: "AMD started"},
				400: {Description: "Invalid AMD params or not a SIP leg"},
				404: {Description: "Leg not found"},
				409: {Description: "Leg is not in connected state"},
			},
		},
		{
			Method: "POST", Path: "/legs/{id}/ice-candidates", OperationID: "addICECandidate",
			Summary: "Send a remote ICE candidate to a WebRTC leg (trickle ICE)",
			Tags:    []string{"WebRTC"},
			Responses: map[int]ResponseMeta{
				200: {Description: "Candidate added"},
				400: {Description: "Invalid JSON or leg is not a WebRTC leg"},
				404: {Description: "Leg not found"},
				500: {Description: "Failed to add ICE candidate"},
			},
		},
		{
			Method: "POST", Path: "/legs/{id}/ice-restart", OperationID: "restartICE",
			Summary: "Restart ICE on a WebRTC leg",
			Description: "Applies a new SDP offer carrying fresh ICE credentials (browser `restartIce()`) to the existing leg and returns the answer. " +
				"The leg id, media session and room membership are kept. Trickle the new candidates through `/legs/{id}/ice-candidates` after the answer arrives.",
			Tags:        []string{"WebRTC"},
			RequestType: WebRTCICERestartRequest{},
			Responses: map[int]ResponseMeta{
				200: {Description: "SDP answer", Type: WebRTCOfferResult{}},
				400: {Description: "Invalid JSON, invalid SDP offer, offer does not change ICE credentials, or leg is not a WebRTC leg"},
				404: {Description: "Leg not found"},
				500: {Description: "Failed to create answer"},
			},
		},
		{
			Method: "GET", Path: "/legs/{id}/ice-candidates", OperationID: "getICECandidates",
			Summary: "Get server-side ICE candidates for a WebRTC leg (trickle ICE)",
			Tags:    []string{"WebRTC"},
			Responses: map[int]ResponseMeta{
				200: {Description: "Buffered ICE candidates", Type: WebRTCCandidatesResult{}},
				400: {Description: "Leg is not a WebRTC leg"},
				404: {Description: "Leg not found"},
			},
		},
		// ── Rooms ───────────────────────────────────────────────────────
		{
			Method: "POST", Path: "/rooms", OperationID: "createRoom",
			Summary:      "Create a room",
			Tags:         []string{"Rooms"},
			Section:      "Lifecycle",
			RequestType:  CreateRoomRequest{},
			OptionalBody: true,
			Responses: map[int]ResponseMeta{
				201: {Description: "Room created", Type: RoomView{}},
				409: {Description: "Room ID already exists"},
				503: {Description: "Instance is drained or shutting down and not accepting new legs or rooms (with Retry-After)"},
			},
		},
		{
			Method: "GET", Path: "/rooms", OperationID: "listRooms",
			Summary: "List all rooms with participants",
			Tags:    []string{"Rooms"},
			Section: "Lifecycle",
			Responses: map[int]ResponseMeta{
				200: {Description: "Array of rooms", Type: []RoomView{}},
			},
		},
		{
			Method: "GET", Path: "/rooms/{id}", OperationID: "getRoom",
			Summary: "Get a room with participants",
			Tags:    []string{"Rooms"},
			Section: "Lifecycle",
			Responses: map[int]ResponseMeta{
				200: {Description: "Room details", Type: RoomView{}},
				404: {Description: "Room not found"},
			},
		},
		{
			Method: "DELETE", Path: "/rooms/{id}", OperationID: "deleteRoom",
			Summary: "Delete a room",
			Description: "Hangs up every participant. Outbound SIP legs created with this room's " +
				"`room_id` that are still ringing, and so not participants yet, are cancelled too. " +
				"Each affected leg emits `leg.disconnected` with reason `room_deleted`.",
			Tags:    []string{"Rooms"},
			Section: "Lifecycle",
			Responses: map[int]ResponseMeta{
				200: {Description: "Room deleted"},
				404: {Description: "Room not found"},
			},
		},
		{
			Method: "POST", Path: "/rooms/{id}/legs", OperationID: "addLegToRoom",
			Summary: "Add or move a leg to a room",
			Description: "Add a leg to a room (auto-creates room if it doesn't exist). " +
				"If the leg is already in a different room, it is atomically moved " +
				"to the target room. A ringing inbound SIP leg is automatically " +
				"answered before being added — in this case the response status is " +
				"`adding` and the actual room join happens asynchronously, observable " +
				"via `leg.joined_room`. Auto-answer failures surface as " +
				"`leg.command_failed` with `command=\"add_to_room\"`. " +
				"Only the leg's primary audio stream joins by default; `streams` additionally mixes named " +
				"secondary streams of the same leg into this room. A stream currently mixed elsewhere is moved here.",
			Tags:        []string{"Rooms"},
			Section:     "Participants",
			RequestType: AddLegRequest{},
			Responses: map[int]ResponseMeta{
				200: {Description: "Leg added or moved"},
				400: {Description: "Invalid JSON, leg not found, or leg not connected"},
			},
		},
		{
			Method: "DELETE", Path: "/rooms/{id}/legs/{legID}", OperationID: "removeLegFromRoom",
			Summary: "Remove a leg from a room",
			Tags:    []string{"Rooms"},
			Section: "Participants",
			Responses: map[int]ResponseMeta{
				200: {Description: "Leg removed"},
				400: {Description: "Room or leg not found"},
			},
		},
		{
			Method: "POST", Path: "/rooms/{id}/bridges", OperationID: "createRoomBridge",
			Summary: "Bridge this room's mixer to another room's mixer",
			Description: "Joins the room in the path with `room_id` so audio flows " +
				"between their mixers. Both rooms must exist and share a sample " +
				"rate. `direction` is relative to the room in the path: " +
				"`bidirectional`, `send` (path room → other), `receive` (other → " +
				"path room), or `none` (allocated but silent). Bridging rooms into " +
				"a cycle with feedback-enabled directions causes audio feedback — " +
				"use one-way directions to break loops.",
			Tags:        []string{"Rooms"},
			Section:     "Bridges",
			RequestType: CreateRoomBridgeRequest{},
			Responses: map[int]ResponseMeta{
				201: {Description: "Bridge created", Type: BridgeView{}},
				400: {Description: "Invalid JSON, self-bridge, sample-rate mismatch, or invalid direction"},
				404: {Description: "Path room or room_id not found"},
				409: {Description: "A bridge between these rooms already exists"},
				503: {Description: "Instance is drained or shutting down and not accepting new legs or rooms (with Retry-After)"},
			},
		},
		{
			Method: "GET", Path: "/rooms/{id}/bridges", OperationID: "listRoomBridges",
			Summary: "List bridges involving this room",
			Tags:    []string{"Rooms"},
			Section: "Bridges",
			Responses: map[int]ResponseMeta{
				200: {Description: "Array of bridges (direction relative to the path room)", Type: []BridgeView{}},
				404: {Description: "Room not found"},
			},
		},
		{
			Method: "GET", Path: "/rooms/{id}/bridges/{bridgeID}", OperationID: "getRoomBridge",
			Summary: "Get a bridge involving this room",
			Tags:    []string{"Rooms"},
			Section: "Bridges",
			Responses: map[int]ResponseMeta{
				200: {Description: "Bridge details (direction relative to the path room)", Type: BridgeView{}},
				404: {Description: "Bridge not found for this room"},
			},
		},
		{
			Method: "PATCH", Path: "/rooms/{id}/bridges/{bridgeID}", OperationID: "updateRoomBridge",
			Summary:     "Change a bridge's audio flow direction",
			Description: "Live-updates the direction (relative to the room in the path) without interrupting audio.",
			Tags:        []string{"Rooms"},
			Section:     "Bridges",
			RequestType: UpdateRoomBridgeRequest{},
			Responses: map[int]ResponseMeta{
				200: {Description: "Bridge updated", Type: BridgeView{}},
				400: {Description: "Invalid JSON or invalid/missing direction"},
				404: {Description: "Bridge not found for this room"},
			},
		},
		{
			Method: "DELETE", Path: "/rooms/{id}/bridges/{bridgeID}", OperationID: "deleteRoomBridge",
			Summary: "Tear down a bridge",
			Tags:    []string{"Rooms"},
			Section: "Bridges",
			Responses: map[int]ResponseMeta{
				200: {Description: "Bridge deleted"},
				404: {Description: "Bridge not found for this room"},
			},
		},
		{
			Method: "GET", Path: "/rooms/{id}/routing", OperationID: "getRoomRouting",
			Summary: "Get the room's audio routing matrix",
			Description: "Returns the per-listener-role source whitelist used by the room's audio mixer. " +
				"A listener role absent from the matrix defaults to full mesh (hears every other leg). " +
				"A role with an empty `[]` list is an isolated listener that hears nothing.",
			Tags:    []string{"Rooms"},
			Section: "Audio routing",
			Responses: map[int]ResponseMeta{
				200: {Description: "Current matrix", Type: RoomRoutingView{}},
				404: {Description: "Room not found"},
			},
		},
		{
			Method: "PUT", Path: "/rooms/{id}/routing", OperationID: "setRoomRouting",
			Summary: "Replace the room's audio routing matrix",
			Description: "Atomically replaces the room's audio routing matrix and recomputes every leg's " +
				"per-listener source whitelist in one mixer-mutex acquisition. The next mix tick (≤ 20 ms) " +
				"reflects the new routing. Roles are operator-supplied strings (e.g. \"customer\", \"agent\", " +
				"\"supervisor\"). A leg with no role defaults to full mesh.",
			Tags:        []string{"Rooms"},
			Section:     "Audio routing",
			RequestType: RoomRoutingRequest{},
			Responses: map[int]ResponseMeta{
				200: {Description: "Updated matrix", Type: RoomRoutingView{}},
				400: {Description: "Invalid JSON"},
				404: {Description: "Room not found"},
			},
		},
		{
			Method: "PATCH", Path: "/rooms/{id}/routing", OperationID: "updateRoomRouting",
			Summary: "Replace selected rows of the room's audio routing matrix",
			Description: "Replaces the listed listener-role rows. Pass `\"sources\": null` on an update to " +
				"clear that row back to full mesh.",
			Tags:        []string{"Rooms"},
			Section:     "Audio routing",
			RequestType: RoomRoutingUpdateRequest{},
			Responses: map[int]ResponseMeta{
				200: {Description: "Updated matrix", Type: RoomRoutingView{}},
				400: {Description: "Invalid JSON"},
				404: {Description: "Room not found"},
			},
		},
		{
			Method: "POST", Path: "/rooms/{id}/siprec", OperationID: "startRoomSIPREC",
			Summary: "Fork a room to an external SIPREC recording server",
			Description: "Originates a SIPREC recording session (RFC 7866) to the given recording server, " +
				"offering one `sendonly` `m=audio` section per room participant and carrying an RFC 7865 " +
				"metadata document that names each party and binds it to a section's `a=label`. Each " +
				"participant's own audio is forked to its own section — not the room mix. Returns the " +
				"resulting `siprec_out` leg; delete that leg to end the session. " +
				"Requires `SIPREC_SRC_ENABLED=true`.",
			Tags:        []string{"Rooms"},
			Section:     "Recording & SIPREC",
			RequestType: StartSIPRECRequest{},
			Responses: map[int]ResponseMeta{
				201: {Description: "Recording session established", Type: LegView{}},
				400: {Description: "Invalid JSON or srs_uri"},
				403: {Description: "Outbound SIPREC is disabled"},
				404: {Description: "Room not found"},
				409: {Description: "Room has no participants, or more than SIPREC_MAX_STREAMS"},
				502: {Description: "The recording server rejected the session"},
				503: {Description: "Instance is drained or shutting down and not accepting new legs or rooms (with Retry-After)"},
			},
		},
		{
			Method: "POST", Path: "/legs/{id}/siprec", OperationID: "startLegSIPREC",
			Summary: "Fork a single call to an external SIPREC recording server",
			Description: "Originates a SIPREC recording session (RFC 7866) carrying one call as two " +
				"`sendonly` sections: what the far end says, and what this server sends them. No room " +
				"is involved. `leg_ids` is ignored here — the two sections are fixed. Returns the " +
				"resulting `siprec_out` leg; delete it to end the session. Requires `SIPREC_SRC_ENABLED=true`.",
			Tags:        []string{"Legs"},
			Section:     "Recording & SIPREC",
			RequestType: StartSIPRECRequest{},
			Responses: map[int]ResponseMeta{
				201: {Description: "Recording session established", Type: LegView{}},
				400: {Description: "Invalid JSON, invalid srs_uri, or not a SIP leg"},
				403: {Description: "Outbound SIPREC is disabled"},
				404: {Description: "Leg not found"},
				409: {Description: "The leg is itself a recording session"},
				502: {Description: "The recording server rejected the session"},
			},
		},
		{
			Method: "GET", Path: "/legs/{id}/siprec", OperationID: "getSIPRECSession",
			Summary: "Get a SIPREC recording session",
			Description: "Returns the RFC 7865 recording metadata of an inbound SIPREC session (leg type " +
				"`siprec_in`): every recorded participant, every negotiated media stream, and the binding " +
				"between them. A stream's `a=label` is what ties the m= section to a participant, so the " +
				"`streams` entries carry both the leg stream ID and the participant identity. The raw " +
				"metadata document is returned verbatim in `metadata`.",
			Tags:    []string{"Legs"},
			Section: "Recording & SIPREC",
			Responses: map[int]ResponseMeta{
				200: {Description: "Recording session state", Type: SIPRECSessionView{}},
				400: {Description: "Leg is not a SIPREC recording session"},
				404: {Description: "Leg or recording session state not found"},
			},
		},
		{
			Method: "GET", Path: "/legs/{id}/streams", OperationID: "listLegStreams",
			Summary: "List a leg's audio streams",
			Description: "Returns every negotiated m=audio section on the leg, in m-line order. A single-stream " +
				"call has exactly one entry, the primary.",
			Tags:    []string{"Legs"},
			Section: "Audio streams",
			Responses: map[int]ResponseMeta{
				200: {Description: "Audio streams in m-line order", Type: []LegStreamView{}},
				400: {Description: "Not a SIP leg"},
				404: {Description: "Leg not found"},
			},
		},
		{
			Method: "POST", Path: "/legs/{id}/streams", OperationID: "addLegStream",
			Summary: "Add an audio stream to a live call",
			Description: "Negotiates an additional m=audio section with a re-INVITE (RFC 3264 §8.1). The new " +
				"section is appended below the existing ones and binds its own RTP port. Use it to carry a " +
				"second independent audio stream — a translated feed, for example — alongside the original. " +
				"Set `content` to \"alt\" and `lang` to the feed's language so the peer can tell them apart. " +
				"A peer that answers the new section with port 0 leaves the call untouched and this returns 409.",
			Tags:        []string{"Legs"},
			Section:     "Audio streams",
			RequestType: AddLegStreamRequest{},
			Responses: map[int]ResponseMeta{
				201: {Description: "Stream negotiated", Type: LegStreamView{}},
				400: {Description: "Invalid JSON or not a SIP leg"},
				404: {Description: "Leg or room not found"},
				409: {Description: "Leg has no negotiated media yet, or the peer rejected the stream"},
			},
		},
		{
			Method: "GET", Path: "/legs/{id}/streams/{streamId}", OperationID: "getLegStream",
			Summary: "Get one of a leg's audio streams",
			Tags:    []string{"Legs"},
			Section: "Audio streams",
			Responses: map[int]ResponseMeta{
				200: {Description: "Audio stream", Type: LegStreamView{}},
				400: {Description: "Not a SIP leg"},
				404: {Description: "Leg or stream not found"},
			},
		},
		{
			Method: "PATCH", Path: "/legs/{id}/streams/{streamId}", OperationID: "updateLegStream",
			Summary: "Change an audio stream's routing role",
			Description: "Updates the stream's role in place and, when the stream is mixed into a room, " +
				"recomputes that room's matrix-derived allow-sets atomically (single mixer-mutex " +
				"acquisition), so no audio bleeds through mid-change. Emits `leg.stream_role_changed` and " +
				"`room.routing_changed` with `reason: leg_stream_role_changed`.\n\n" +
				"Only the role is mutable here. The SDP-level attributes — direction, lang, content, " +
				"label — are fixed when the stream is negotiated; change them by removing the stream and " +
				"adding a new one.",
			Tags:        []string{"Legs"},
			Section:     "Audio streams",
			RequestType: UpdateLegStreamRequest{},
			Responses: map[int]ResponseMeta{
				200: {Description: "Updated stream", Type: LegStreamView{}},
				400: {Description: "Invalid JSON, not a SIP leg, or the primary stream (its role follows the leg)"},
				404: {Description: "Leg or stream not found"},
			},
		},
		{
			Method: "DELETE", Path: "/legs/{id}/streams/{streamId}", OperationID: "removeLegStream",
			Summary: "Remove an audio stream from a live call",
			Description: "Disables the stream with a re-INVITE carrying port 0 for its section (RFC 3264 §8.2) " +
				"and releases its RTP port. The m-line slot survives as a tombstone — the m-line count never " +
				"decreases for the life of a dialog — so a later added stream takes a new position. The " +
				"primary stream carries the call and cannot be removed.",
			Tags:    []string{"Legs"},
			Section: "Audio streams",
			Responses: map[int]ResponseMeta{
				204: {Description: "Stream removed"},
				400: {Description: "Not a SIP leg"},
				404: {Description: "Leg or stream not found"},
				409: {Description: "Cannot remove the primary stream, or the re-INVITE failed"},
			},
		},
		{
			Method: "POST", Path: "/legs/{id}/streams/{streamId}/room", OperationID: "attachLegStreamRoom",
			Summary: "Mix an audio stream into a room",
			Description: "Attaches one of the leg's secondary streams to a room, which may differ from the " +
				"leg's own room — that is what lets an original audio stream and a translated one be mixed " +
				"separately. A leg never hears its own other streams, whatever the routing matrix says.",
			Tags:        []string{"Legs"},
			Section:     "Audio streams",
			RequestType: AttachStreamRoomRequest{},
			Responses: map[int]ResponseMeta{
				200: {Description: "Updated stream", Type: LegStreamView{}},
				400: {Description: "Invalid JSON, missing room_id, not a SIP leg, or the primary stream"},
				404: {Description: "Leg, stream, or room not found"},
				409: {Description: "Stream carries no audio in either direction"},
			},
		},
		{
			Method: "DELETE", Path: "/legs/{id}/streams/{streamId}/room", OperationID: "detachLegStreamRoom",
			Summary: "Remove an audio stream from its room",
			Tags:    []string{"Legs"},
			Section: "Audio streams",
			Responses: map[int]ResponseMeta{
				200: {Description: "Updated stream", Type: LegStreamView{}},
				400: {Description: "Not a SIP leg"},
				404: {Description: "Leg or stream not found"},
			},
		},
		{
			Method: "PATCH", Path: "/legs/{id}/role", OperationID: "setLegRole",
			Summary: "Change a leg's routing role",
			Description: "Updates the leg's routing role and, if the leg is currently in a room, recomputes " +
				"the room's matrix-derived allow-sets atomically (single mixer-mutex acquisition). The next " +
				"mix tick (≤ 20 ms) reflects the change.",
			Tags:        []string{"Legs"},
			Section:     "Settings",
			RequestType: SetLegRoleRequest{},
			Responses: map[int]ResponseMeta{
				200: {Description: "Updated leg view", Type: LegView{}},
				400: {Description: "Invalid JSON"},
				404: {Description: "Leg not found"},
			},
		},
		{
			Method: "PUT", Path: "/legs/{id}/filters", OperationID: "setLegFilters",
			Summary: "Replace a leg's audio filter chain",
			Description: "Replaces the ingress audio processing running on a live leg. Any chain can be " +
				"swapped for any other, including enabling or disabling `denoise`, which runs at the rate " +
				"the leg and room already agreed on and so adds no resampling. A change that did alter the " +
				"chain's working rate is handled by rebuilding it behind a short fade rather than being " +
				"refused. An empty array stops all processing. The change is staged and lands on the next " +
				"audio block, so the response reports the requested chain. The leg must be in a room, " +
				"since the chain lives on its mixer participant.",
			Tags:        []string{"Legs"},
			Section:     "Settings",
			RequestType: SetLegFiltersRequest{},
			Responses: map[int]ResponseMeta{
				200: {Description: "Updated leg view, with the chain now running", Type: LegView{}},
				400: {Description: "Invalid JSON, unknown filter, or a parameter out of range"},
				404: {Description: "Leg not found"},
				409: {Description: "Leg is not in a room, so it has no audio chain to change"},
			},
		},
		{
			Method: "PUT", Path: "/legs/{id}/custom-data", OperationID: "setLegCustomData",
			Summary: "Replace a leg's custom data",
			Description: "Replaces the leg's `custom_data` outright — there is no merge. The new value is " +
				"carried at the top level of every event published for this leg from the next event onwards, " +
				"and is released after `leg.disconnected`. Sending `null` clears it, the same as DELETE.",
			Tags:        []string{"Legs"},
			Section:     "Settings",
			RequestType: SetLegCustomDataRequest{},
			Responses: map[int]ResponseMeta{
				200: {Description: "Updated leg view", Type: LegView{}},
				400: {Description: "Invalid JSON, missing custom_data, or value over CUSTOM_DATA_MAX_BYTES"},
				404: {Description: "Leg not found"},
			},
		},
		{
			Method: "DELETE", Path: "/legs/{id}/custom-data", OperationID: "deleteLegCustomData",
			Summary: "Clear a leg's custom data",
			Description: "Removes the leg's `custom_data`. Subsequent events for this leg omit the field. " +
				"Idempotent: clearing a leg that has none succeeds.",
			Tags:    []string{"Legs"},
			Section: "Settings",
			Responses: map[int]ResponseMeta{
				200: {Description: "Updated leg view", Type: LegView{}},
				404: {Description: "Leg not found"},
			},
		},
		{
			Method: "POST", Path: "/rooms/{id}/play", OperationID: "playRoom",
			Summary:     "Play audio to a room",
			Tags:        []string{"Rooms"},
			Section:     "Playback & TTS",
			RequestType: PlaybackRequest{},
			Responses: map[int]ResponseMeta{
				200: {Description: "Playback started"},
				400: {Description: "Invalid JSON or volume out of range"},
				404: {Description: "Room not found"},
				409: {Description: "Room has no participants"},
			},
		},
		{
			Method: "PATCH", Path: "/rooms/{id}/play/{playbackID}", OperationID: "volumePlayRoom",
			Summary:     "Change the volume of an active room playback",
			Tags:        []string{"Rooms"},
			Section:     "Playback & TTS",
			RequestType: VolumeRequest{},
			Responses: map[int]ResponseMeta{
				200: {Description: "Volume updated"},
				400: {Description: "Invalid JSON or volume out of range"},
				404: {Description: "Playback not found"},
			},
		},
		{
			Method: "DELETE", Path: "/rooms/{id}/play/{playbackID}", OperationID: "stopPlayRoom",
			Summary: "Stop room playback",
			Tags:    []string{"Rooms"},
			Section: "Playback & TTS",
			Responses: map[int]ResponseMeta{
				200: {Description: "Playback stopped"},
				404: {Description: "No playback in progress"},
			},
		},
		{
			Method: "POST", Path: "/rooms/{id}/tts", OperationID: "ttsRoom",
			Summary: "Synthesize speech and play it into a room",
			Description: "Synthesizes the provided text using the configured TTS provider and plays the audio into the room. " +
				"When `TTS_CACHE_ENABLED=true`, identical requests (same text, voice, model, language, and prompt) are stored on disk in `TTS_CACHE_DIR` and persist across restarts, without calling the external provider.",
			Tags:        []string{"Rooms"},
			Section:     "Playback & TTS",
			RequestType: TTSRequest{},
			Responses: map[int]ResponseMeta{
				200: {Description: "TTS playback started"},
				400: {Description: "Invalid JSON, missing text/voice, or volume out of range"},
				404: {Description: "Room not found"},
				409: {Description: "Room has no participants"},
				503: {Description: "No API key provided for the selected provider"},
			},
		},
		{
			Method: "POST", Path: "/rooms/{id}/record", OperationID: "recordRoom",
			Summary:      "Start recording the room mix to a WAV file",
			Description:  "Records the full room mix at 16kHz, 16-bit, mono.",
			Tags:         []string{"Rooms"},
			Section:      "Recording & SIPREC",
			RequestType:  RecordRequest{},
			OptionalBody: true,
			Responses: map[int]ResponseMeta{
				200: {Description: "Recording started"},
				400: {Description: "Invalid storage type, S3 not configured, or invalid S3 credentials"},
				404: {Description: "Room not found"},
				409: {Description: "Room has no audio sources (no leg participants and no attached streams)"},
				500: {Description: "Failed to create recording file"},
			},
		},
		{
			Method: "DELETE", Path: "/rooms/{id}/record", OperationID: "stopRecordRoom",
			Summary: "Stop room recording",
			Tags:    []string{"Rooms"},
			Section: "Recording & SIPREC",
			Responses: map[int]ResponseMeta{
				200: {Description: "Recording stopped"},
				404: {Description: "No recording in progress"},
			},
		},
		{
			Method: "POST", Path: "/rooms/{id}/record/pause", OperationID: "pauseRecordRoom",
			Summary: "Pause a room recording",
			Description: "Replaces the room mix with silence on the active recording until " +
				"`/record/resume` is called. When multi-channel recording is active, every " +
				"per-participant track is paused too (including tracks for participants who " +
				"join while paused). Idempotent: returns `status: already_paused` when already paused.",
			Tags:    []string{"Rooms"},
			Section: "Recording & SIPREC",
			Responses: map[int]ResponseMeta{
				200: {Description: "Recording paused (or already paused)"},
				404: {Description: "No recording in progress"},
			},
		},
		{
			Method: "POST", Path: "/rooms/{id}/record/resume", OperationID: "resumeRecordRoom",
			Summary: "Resume a paused room recording",
			Description: "Resumes writing real audio after a prior `/record/pause`. Resumes " +
				"every per-participant track if multi-channel recording is active. Idempotent.",
			Tags:    []string{"Rooms"},
			Section: "Recording & SIPREC",
			Responses: map[int]ResponseMeta{
				200: {Description: "Recording resumed (or was not paused)"},
				404: {Description: "No recording in progress"},
			},
		},
		{
			Method: "POST", Path: "/rooms/{id}/stt", OperationID: "sttRoom",
			Summary:      "Start speech-to-text on all room participants",
			Tags:         []string{"Rooms"},
			Section:      "Speech-to-text",
			RequestType:  STTRequest{},
			OptionalBody: true,
			Responses: map[int]ResponseMeta{
				200: {Description: "STT started"},
				404: {Description: "Room not found"},
				409: {Description: "STT already running, or the room has no audio sources (no leg participants and no attached streams)"},
				503: {Description: "No ElevenLabs API key provided"},
			},
		},
		{
			Method: "DELETE", Path: "/rooms/{id}/stt", OperationID: "stopSTTRoom",
			Summary: "Stop speech-to-text on a room",
			Tags:    []string{"Rooms"},
			Section: "Speech-to-text",
			Responses: map[int]ResponseMeta{
				200: {Description: "STT stopped"},
				404: {Description: "No STT in progress"},
			},
		},
		{
			Method: "POST", Path: "/rooms/{id}/agent/elevenlabs", OperationID: "agentRoomElevenLabs",
			Summary:     "Attach an ElevenLabs agent (ElevenAgents) to a room",
			Description: "The agent joins as a virtual participant, hearing all participants (mixed-minus-self) and speaking to everyone. The agent's configured input and output audio formats are detected and converted automatically.",
			Tags:        []string{"Rooms"},
			Section:     "AI agents",
			RequestType: ElevenLabsAgentRequest{},
			Responses: map[int]ResponseMeta{
				200: {Description: "Agent started"},
				400: {Description: "Invalid JSON or missing agent_id"},
				404: {Description: "Room not found"},
				409: {Description: "Agent already attached to this room"},
				503: {Description: "No ElevenLabs API key provided"},
			},
		},
		{
			Method: "POST", Path: "/rooms/{id}/agent/vapi", OperationID: "agentRoomVAPI",
			Summary:     "Attach a VAPI agent to a room",
			Description: "The agent joins as a virtual participant, hearing all participants (mixed-minus-self) and speaking to everyone.",
			Tags:        []string{"Rooms"},
			Section:     "AI agents",
			RequestType: VAPIAgentRequest{},
			Responses: map[int]ResponseMeta{
				200: {Description: "Agent started"},
				400: {Description: "Invalid JSON or missing assistant_id"},
				404: {Description: "Room not found"},
				409: {Description: "Agent already attached to this room"},
				503: {Description: "No VAPI API key provided"},
			},
		},
		{
			Method: "POST", Path: "/rooms/{id}/agent/pipecat", OperationID: "agentRoomPipecat",
			Summary:     "Attach a Pipecat bot to a room",
			Description: "The bot joins as a virtual participant via WebSocket, hearing all participants (mixed-minus-self) and speaking to everyone.",
			Tags:        []string{"Rooms"},
			Section:     "AI agents",
			RequestType: PipecatAgentRequest{},
			Responses: map[int]ResponseMeta{
				200: {Description: "Agent started"},
				400: {Description: "Invalid JSON or missing websocket_url"},
				404: {Description: "Room not found"},
				409: {Description: "Agent already attached to this room"},
			},
		},
		{
			Method: "POST", Path: "/rooms/{id}/agent/deepgram", OperationID: "agentRoomDeepgram",
			Summary:     "Attach a Deepgram Voice Agent to a room",
			Description: "The agent joins as a virtual participant, hearing all participants (mixed-minus-self) and speaking to everyone.",
			Tags:        []string{"Rooms"},
			Section:     "AI agents",
			RequestType: DeepgramAgentRequest{},
			Responses: map[int]ResponseMeta{
				200: {Description: "Agent started"},
				400: {Description: "Invalid JSON"},
				404: {Description: "Room not found"},
				409: {Description: "Agent already attached to this room"},
				503: {Description: "No Deepgram API key provided"},
			},
		},
		{
			Method: "POST", Path: "/rooms/{id}/agent/message", OperationID: "agentRoomMessage",
			Summary:     "Inject a message into a running agent session on a room",
			Description: "Sends a context message or instruction to the running agent. Supported by Deepgram (InjectAgentMessage), Pipecat (TextFrame), VAPI (control URL) and ElevenLabs (contextual_update, which informs the agent without interrupting it or prompting a reply).",
			Tags:        []string{"Rooms"},
			Section:     "AI agents",
			RequestType: AgentMessageRequest{},
			Responses: map[int]ResponseMeta{
				200: {Description: "Message sent"},
				400: {Description: "Invalid JSON or missing message"},
				404: {Description: "No agent attached to this room"},
				409: {Description: "Agent session not running"},
				501: {Description: "Provider does not support message injection"},
			},
		},
		{
			Method: "DELETE", Path: "/rooms/{id}/agent", OperationID: "stopAgentRoom",
			Summary: "Detach the agent from a room",
			Tags:    []string{"Rooms"},
			Section: "AI agents",
			Responses: map[int]ResponseMeta{
				200: {Description: "Agent stopped"},
				404: {Description: "No agent attached to this room"},
			},
		},
		{
			Method: "GET", Path: "/rooms/{id}/ws", OperationID: "wsRoom",
			Summary: "WebSocket audio stream for a room",
			Description: "Upgrades to a WebSocket connection and joins the room as a bidirectional " +
				"audio participant. The client sends and receives 16kHz 16-bit signed " +
				"little-endian PCM audio (mono), base64-encoded in JSON text frames. " +
				"Each audio frame is 640 bytes (20ms).",
			Tags:    []string{"Rooms"},
			Section: "Participants",
			Responses: map[int]ResponseMeta{
				101: {Description: "WebSocket upgrade successful. Server sends a `connected` message followed by mixed-minus-self audio frames."},
				404: {Description: "Room not found"},
			},
		},

		// ── SIP Trunks & Registrations ──────────────────────────────────
		{
			Method: "GET", Path: "/sip/registrations", OperationID: "listSIPRegistrations",
			Summary: "List active SIP AOR registrations",
			Description: "Returns every currently bound AOR contact, with the UDP/TCP/TLS socket on which " +
				"the binding's REGISTER arrived. Use this list to know which AORs are dialable via the " +
				"`to` field of POST /v1/legs.",
			Tags: []string{"SIP Registrations"},
			Responses: map[int]ResponseMeta{
				200: {Description: "List of bindings", Type: RegistrationsResponse{}},
			},
		},
		{
			Method: "DELETE", Path: "/sip/registrations/{aor}", OperationID: "deleteSIPRegistration",
			Summary: "Force-unbind an AOR (or a single contact within it)",
			Description: "The AOR must be URL-encoded in the path (for example, " +
				"`sip:alice@vb.example` is encoded as `sip%3Aalice%40vb.example`). " +
				"Without query parameters, every Contact under the AOR is removed; with " +
				"`?contact=<contact-uri>` only that single Contact is removed.",
			Tags: []string{"SIP Registrations"},
			Responses: map[int]ResponseMeta{
				204: {Description: "Binding(s) removed"},
				400: {Description: "Invalid AOR encoding"},
				404: {Description: "AOR (or specified contact) not found"},
			},
		},
		{
			Method: "POST", Path: "/sip/registrations/attempts/{id}/challenge", OperationID: "challengeSIPRegistrationAttempt",
			Summary: "Challenge a parked inbound REGISTER with a 401 digest auth request",
			Description: "Targets an inbound REGISTER surfaced via the `sip.registration_attempt` event " +
				"(by its `attempt_id`). Sends a SIP 401 with a `WWW-Authenticate` digest challenge; the UA's " +
				"credentialed re-REGISTER is verified against the supplied credential and, on success, bound " +
				"and answered with 200 OK. Provide either `password` or `ha1`. The attempt must still be parked " +
				"(it auto-accepts after the consult timeout).",
			Tags:        []string{"SIP Registrations"},
			RequestType: ChallengeRequest{},
			Responses: map[int]ResponseMeta{
				202: {Description: "401 challenge queued"},
				400: {Description: "Missing realm/credential"},
				404: {Description: "Registration attempt not found or already decided"},
			},
		},
		{
			Method: "POST", Path: "/sip/registrations/attempts/{id}/accept", OperationID: "acceptSIPRegistrationAttempt",
			Summary: "Accept a parked inbound REGISTER attempt",
			Description: "Binds the AOR and replies 200 OK for an inbound REGISTER surfaced via the " +
				"`sip.registration_attempt` event (by its `attempt_id`). Equivalent to letting the consult " +
				"timeout elapse, but immediate. An optional `max_expires` caps the granted binding TTL.",
			Tags:         []string{"SIP Registrations"},
			RequestType:  RegistrationAcceptRequest{},
			OptionalBody: true,
			Responses: map[int]ResponseMeta{
				202: {Description: "Accept queued"},
				400: {Description: "Invalid max_expires"},
				404: {Description: "Registration attempt not found or already decided"},
			},
		},
		{
			Method: "POST", Path: "/sip/registrations/attempts/{id}/reject", OperationID: "rejectSIPRegistrationAttempt",
			Summary: "Reject a parked inbound REGISTER attempt",
			Description: "Replies with a non-2xx (403 Forbidden by default; override via `code`/`reason`) for an " +
				"inbound REGISTER surfaced via the `sip.registration_attempt` event (by its `attempt_id`).",
			Tags:         []string{"SIP Registrations"},
			RequestType:  RegistrationRejectRequest{},
			OptionalBody: true,
			Responses: map[int]ResponseMeta{
				202: {Description: "Reject queued"},
				404: {Description: "Registration attempt not found or already decided"},
			},
		},
		{
			Method: "POST", Path: "/sip/trunks", OperationID: "createSIPTrunk",
			Summary: "Create a SIP trunk (REGISTER or static peering)",
			Description: "Creates a typed SIP trunk. For `type: \"sip_register\"`, VoiceBlender " +
				"begins REGISTERing to the supplied registrar URI with digest auth, refreshes before " +
				"expiry, and routes inbound INVITEs that arrive on that peer's socket plus outbound " +
				"INVITEs whose `from` matches the AOR through the trunk. " +
				"Set `sip_register.outbound_proxy` to send both the REGISTER and those INVITEs " +
				"via a next-hop proxy instead of straight at the registrar; the Request-URI and " +
				"digest authentication still target `registrar_uri`. It defaults to " +
				"`SIP_OUTBOUND_PROXY` and is resolved at creation time, so the trunk snapshot " +
				"reports the hop actually in effect. " +
				"For `type: \"ip_ip\"`, VoiceBlender peers with a fixed upstream without " +
				"registering: the trunk is `active` at once, outbound INVITEs placed through it " +
				"(by `trunk_id` on POST /v1/legs, or by a `from` matching `ip_ip.aor`) are routed " +
				"at `ip_ip.peer_uri` with the trunk's optional digest credentials, and inbound " +
				"INVITEs whose source address falls in `ip_ip.inbound_sources` are tagged with the " +
				"trunk. Set `ip_ip.options_ping_interval_seconds` to health-check the peer with " +
				"OPTIONS and receive `sip.trunk_up` / `sip.trunk_down` events.",
			Tags:        []string{"SIP Trunks"},
			RequestType: CreateTrunkRequest{},
			Responses: map[int]ResponseMeta{
				202: {Description: "Trunk accepted. A `sip_register` trunk REGISTERs asynchronously; an `ip_ip` trunk is active immediately.", Type: CreateTrunkResponse{}},
				400: {Description: "Invalid JSON, missing or invalid field, or unknown type"},
			},
		},
		{
			Method: "GET", Path: "/sip/trunks", OperationID: "listSIPTrunks",
			Summary: "List configured SIP trunks",
			Tags:    []string{"SIP Trunks"},
			Responses: map[int]ResponseMeta{
				200: {Description: "List of trunks", Type: TrunksListResponse{}},
			},
		},
		{
			Method: "GET", Path: "/sip/trunks/{id}", OperationID: "getSIPTrunk",
			Summary: "Get a single SIP trunk",
			Tags:    []string{"SIP Trunks"},
			Responses: map[int]ResponseMeta{
				200: {Description: "Trunk view", Type: sipmod.TrunkView{}},
				404: {Description: "Trunk not found"},
			},
		},
		{
			Method: "DELETE", Path: "/sip/trunks/{id}", OperationID: "deleteSIPTrunk",
			Summary:     "Remove a SIP trunk",
			Description: "Returns 202 Accepted; teardown and final removal run asynchronously. A `sip_register` trunk unregisters first (REGISTER with Expires: 0); an `ip_ip` trunk only stops its OPTIONS health check, and nothing is sent to the peer.",
			Tags:        []string{"SIP Trunks"},
			Responses: map[int]ResponseMeta{
				202: {Description: "Trunk accepted for teardown"},
				404: {Description: "Trunk not found"},
			},
		},

		// ── Instance ────────────────────────────────────────────────────
		{
			Method: "POST", Path: "/drain", OperationID: "startDrain",
			Summary: "Start draining the instance",
			Description: "Stops taking new calls while current calls end on their own. New INVITEs and out-of-dialog OPTIONS get " +
				"`503` with `Retry-After`, and `/health/ready` returns 503. The API keeps working in full while any leg is up; once " +
				"the last leg has gone and `DRAIN_EMPTY_GRACE_SECONDS` has passed, the status is `drained` and new legs and rooms get " +
				"`503` too. `sip_register` trunks with `unregister_on_drain` unregister. A drain started here keeps the process " +
				"running, unless `timeout_seconds` (default `DRAIN_TIMEOUT_SECONDS`, `0` = no limit) passes first: then the ordered " +
				"shutdown runs, ending remaining calls with reason `server_shutdown`, and the process exits. Calling it while " +
				"already draining updates the deadline.",
			Tags:         []string{"Instance"},
			RequestType:  StartDrainRequest{},
			OptionalBody: true,
			Responses: map[int]ResponseMeta{
				202: {Description: "Drain started (or its deadline updated)", Type: InstanceStatus{}},
				400: {Description: "Invalid body or negative timeout_seconds"},
				409: {Description: "Instance is shutting down"},
			},
		},
		{
			Method: "DELETE", Path: "/drain", OperationID: "cancelDrain",
			Summary:     "Cancel a drain",
			Description: "Returns the instance to `ready`, clears any drain deadline, and registers again the trunks the drain unregistered. Also cancels a drain started by SIGUSR1, which then no longer exits.",
			Tags:        []string{"Instance"},
			Responses: map[int]ResponseMeta{
				200: {Description: "Drain cancelled", Type: InstanceStatus{}},
				409: {Description: "Instance is not draining, or is shutting down"},
			},
		},

		// ── Event Stream ────────────────────────────────────────────────
		{
			Method: "GET", Path: "/vsi", OperationID: "vsi",
			Summary: "VoiceBlender Streaming Interface (VSI)",
			Description: "Upgrades to a WebSocket connection and streams all events in real-time as " +
				"JSON text frames. The JSON shape is identical to webhook payloads. " +
				"The server sends a `{\"type\":\"connected\"}` message on connect, followed by events " +
				"and periodic `{\"type\":\"ping\"}` keepalives. " +
				"Clients may send `{\"type\":\"pong\"}` or `{\"type\":\"stop\"}` to close gracefully. " +
				"Unknown message types receive an error response with the echoed `request_id` (reserved for future commands).",
			Tags: []string{"Events"},
			Responses: map[int]ResponseMeta{
				101: {Description: "WebSocket upgrade successful. Server sends events as JSON text frames."},
			},
		},

		// ── WebRTC ──────────────────────────────────────────────────────
		{
			Method: "POST", Path: "/webrtc/offer", OperationID: "webrtcOffer",
			Summary:     "Establish a WebRTC leg via SDP offer/answer",
			Tags:        []string{"WebRTC"},
			RequestType: WebRTCOfferRequest{},
			Responses: map[int]ResponseMeta{
				200: {Description: "SDP answer with leg ID", Type: WebRTCOfferResult{}},
				400: {Description: "Invalid JSON or invalid SDP offer"},
				500: {Description: "Peer connection, track creation, or answer generation failed"},
				503: {Description: "Instance is drained or shutting down and not accepting new legs or rooms (with Retry-After)"},
			},
		},
	}
}
