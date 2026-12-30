package api

import (
	"github.com/VoiceBlender/voiceblender/internal/events"
	"github.com/VoiceBlender/voiceblender/internal/leg"
)

// FieldEnrichment holds additional OpenAPI metadata for a struct field
// that cannot be derived from Go types and tags alone.
type FieldEnrichment struct {
	Description string
	Enum        []string
	Format      string
	Default     interface{} // string, int, bool, float64
	Minimum     *int
	Maximum     *int
}

func intPtr(v int) *int { return &v }

// Descriptions shared by every custom_data field in the spec.
const (
	customDataDescription = "Opaque application JSON attached to the leg. Any JSON value is accepted " +
		"(object, array, string, number, boolean). It is echoed on the leg view and carried at the " +
		"top level of every event published for this leg, so external state can be correlated without " +
		"keeping a leg_id lookup table. Capped by CUSTOM_DATA_MAX_BYTES (default 1024 bytes, 0 = unlimited)."
	customDataMutableDescription = customDataDescription +
		" Omit to leave any existing value untouched; send null to clear it."
)

// CodecsItemEnum provides the enum for CreateLegRequest.codecs array items.
var CodecsItemEnum = []string{"PCMU", "PCMA", "G722", "opus", "AMR-WB", "AMR-NB"}

// ── Request types ───────────────────────────────────────────────────────

// CreateLegRequest is the request body for POST /v1/legs.
type CreateLegRequest struct {
	Type            string            `json:"type"`                       // "sip", "whatsapp", or "websocket"
	To              string            `json:"to,omitempty"`               // destination — SIP URI for sip legs, E.164 phone number for whatsapp legs
	URI             string            `json:"uri,omitempty"`              // deprecated alias for `to` (sip legs only)
	From            string            `json:"from,omitempty"`             // caller ID — a bare user-part ("+15551234567") or a full SIP URI ("sip:alice@pbx.example.com")
	OutboundProxy   string            `json:"outbound_proxy,omitempty"`   // next-hop SIP proxy for this INVITE; overrides the matched trunk's and the global default
	TrunkID         string            `json:"trunk_id,omitempty"`         // SIP trunk to place the call through; overrides trunk selection by `from` (sip legs only)
	Privacy         string            `json:"privacy,omitempty"`          // SIP Privacy header value (e.g. "id", "none")
	RingTimeout     *int              `json:"ring_timeout,omitempty"`     // seconds; omitted = 60, 0 = no timeout
	MaxDuration     int               `json:"max_duration,omitempty"`     // seconds; 0 = no limit
	Codecs          []string          `json:"codecs,omitempty"`           // codec preference order, e.g. ["PCMU","PCMA","G722","opus"]
	Headers         map[string]string `json:"headers,omitempty"`          // custom SIP/WS headers for outbound INVITE or WS handshake
	RoomID          string            `json:"room_id,omitempty"`          // add leg to this room once media is ready (early_media or connected)
	Auth            *SIPAuth          `json:"auth,omitempty"`             // digest auth credentials — required for whatsapp, optional for sip
	WebhookURL      string            `json:"webhook_url,omitempty"`      // route events for this leg to this URL
	WebhookSecret   string            `json:"webhook_secret,omitempty"`   // HMAC secret for webhook signature
	AMD             *AMDParams        `json:"amd,omitempty"`              // enable answering machine detection on outbound calls
	AcceptDTMF      *bool             `json:"accept_dtmf,omitempty"`      // if false, leg will not receive DTMF broadcast from other legs in the same room
	AppID           string            `json:"app_id,omitempty"`           // application identifier for event stream filtering
	SpeechDetection *bool             `json:"speech_detection,omitempty"` // override server default for speaking.started/speaking.stopped events
	Filters         []FilterSpec      `json:"filters,omitempty"`          // ingress audio processing chain; omit for the server default, send [] for none
	RTT             bool              `json:"rtt,omitempty"`              // offer Real-Time Text (T.140 / RFC 4103) on the outbound INVITE, or enable bidi text channel for websocket legs
	SRTP            *bool             `json:"srtp,omitempty"`             // offer SDES-SRTP (RTP/SAVP) on the outbound INVITE; omitted = server default (SIP_SRTP)

	// CustomData is opaque application JSON echoed on the leg view and in
	// every event published for this leg.
	CustomData events.CustomData `json:"custom_data,omitempty"`

	// Streams describes audio streams to offer *in addition to* the call's
	// primary bidirectional audio, so a multi-stream call is up from the first
	// INVITE rather than after a re-INVITE. SIP outbound only.
	Streams []CreateLegStream `json:"streams,omitempty"`

	// WebSocket leg fields (only used when Type == "websocket"):
	URL          string `json:"url,omitempty"`           // ws:// or wss:// target for outbound dial
	SampleRate   int    `json:"sample_rate,omitempty"`   // 8000/16000/24000/48000; default 16000
	WireFormat   string `json:"wire_format,omitempty"`   // "binary" (default) or "json_base64"
	SampleFormat string `json:"sample_format,omitempty"` // "s16le" (default; only format in v1)

	// LiveKit leg fields (only used when Type == "livekit_room"):
	LiveKit *LiveKitParams `json:"livekit,omitempty"`
}

// CreateLegStream is one extra m=audio section to offer in the initial INVITE.
// The call's primary stream is implicit and always first; these follow it, each
// on its own RTP port.
type CreateLegStream struct {
	Direction string `json:"direction,omitempty"`
	Lang      string `json:"lang,omitempty"`
	Content   string `json:"content,omitempty"`
	Label     string `json:"label,omitempty"`
	RoomID    string `json:"room_id,omitempty"`
	Role      string `json:"role,omitempty"`
}

var createLegStreamFields = map[string]FieldEnrichment{
	"direction": {Description: "Media direction for this stream, from this server's point of view. Defaults to sendrecv.", Enum: []string{"sendrecv", "sendonly", "recvonly", "inactive"}, Default: "sendrecv"},
	"lang":      {Description: "BCP 47 language tag advertised as a=lang (RFC 8866), e.g. \"es-ES\" for a Spanish translation feed."},
	"content":   {Description: "Value advertised as a=content (RFC 4796). Use \"alt\" for an alternative feed such as a translation.", Enum: []string{"main", "alt", "speaker", "slides", "sl"}},
	"label":     {Description: "Value advertised as a=label (RFC 4574), for correlating the stream with external metadata."},
	"room_id":   {Description: "Room to mix this stream into once the call connects. May differ from the leg's own room_id, which governs the primary stream."},
	"role":      {Description: "Routing role for this stream inside its room."},
}

// LiveKitParams configures a livekit_room leg. Provide either Token (a
// pre-signed JWT) OR Room+Identity (the leg-create handler will mint a
// JWT when LIVEKIT_TOKEN_SIGNING_ENABLED=true). If both are provided, the
// explicit Token wins.
type LiveKitParams struct {
	URL             string              `json:"url,omitempty"`              // overrides LIVEKIT_URL
	Token           string              `json:"token,omitempty"`            // pre-signed JWT
	Room            string              `json:"room,omitempty"`             // required when minting
	Identity        string              `json:"identity,omitempty"`         // required when minting
	ParticipantName string              `json:"participant_name,omitempty"` // optional display name
	Permissions     *LiveKitPermissions `json:"permissions,omitempty"`      // defaults: publish+subscribe true, data false
	TokenTTL        string              `json:"token_ttl,omitempty"`        // Go duration string; default 6h
	OpusBitrate     int                 `json:"opus_bitrate,omitempty"`     // override LIVEKIT_OPUS_BITRATE
}

// LiveKitPermissions mirrors the LiveKit video grant flags. Nil pointers
// fall back to defaults (publish=true, subscribe=true, data=false).
type LiveKitPermissions struct {
	CanPublish     *bool `json:"can_publish,omitempty"`
	CanSubscribe   *bool `json:"can_subscribe,omitempty"`
	CanPublishData *bool `json:"can_publish_data,omitempty"`
	RoomAdmin      *bool `json:"room_admin,omitempty"` // grants admin actions like server-side MuteTrack on remote participants
}

var createLegRequestFields = map[string]FieldEnrichment{
	"type":             {Description: "Transport to dial out on. WebRTC legs cannot be created here: the browser starts them via `POST /webrtc/offer`.", Enum: []string{"sip", "whatsapp", "websocket", "livekit_room"}},
	"to":               {Description: "Destination. For sip legs, a SIP URI (e.g. \"sip:alice@example.com\"); a \"sips:\" URI or a \";transport=tls\" param sends the INVITE over TLS, and \";transport=tcp\" over TCP. For whatsapp legs, an E.164 phone number (with or without '+')."},
	"uri":              {Description: "Deprecated alias for `to` (sip legs only). Prefer `to`."},
	"from":             {Description: `Caller ID. A bare user-part (e.g. "+15551234567", "alice") sets the user of the SIP From header. A full SIP URI (e.g. "sip:alice@pbx.example.com") sets both the user and the host; otherwise the host comes from the matched trunk's AOR realm, falling back to SIP_DOMAIN.`},
	"trunk_id":         {Description: `ID of the SIP trunk (POST /v1/sip/trunks) to place this call through. The trunk supplies the route to its upstream, its digest credentials and, unless "from" names a host, the From realm; when "from" is omitted the trunk's AOR is used. Takes precedence over selecting a trunk by matching "from" against trunk AORs. An unknown ID is rejected with 404. SIP legs only.`},
	"outbound_proxy":   {Description: `Next-hop SIP proxy for this INVITE, attached as a loose "Route" header (the Request-URI is left unchanged). Overrides the matched trunk's outbound_proxy and SIP_OUTBOUND_PROXY. Ignored when "to" resolves to an AOR registered to this server, which is delivered to the registered contact instead. SIP legs only.`},
	"privacy":          {Description: `SIP Privacy header value (e.g. "id", "none")`},
	"ring_timeout":     {Description: "Seconds to wait for answer (sip) or for the handshake (websocket) before the leg is ended with reason ring_timeout. Defaults to 60 when omitted; 0 = no timeout.", Default: 60},
	"max_duration":     {Description: "Maximum call duration in seconds after connect. Automatically hung up when reached. 0 or omitted = no limit.", Default: 0},
	"codecs":           {Description: "Codec preference order (sip legs only)"},
	"headers":          {Description: "Custom headers to include in the outbound INVITE (sip/whatsapp) or the WebSocket upgrade request (websocket)"},
	"room_id":          {Description: "Room ID to auto-add the leg to once media is ready (early_media or connected). If the room does not exist, it is automatically created."},
	"auth":             {Description: "Digest auth credentials. Required for whatsapp legs (Meta-issued password; username defaults to `from` with '+' stripped). Optional for sip legs (sipgo retries on 401/407 challenge)."},
	"webhook_url":      {Description: "Route all events for this leg exclusively to this URL instead of global webhooks.", Format: "uri"},
	"webhook_secret":   {Description: "HMAC-SHA256 signing secret for the per-leg webhook."},
	"amd":              {Description: "Enable Answering Machine Detection on outbound calls. Include the object (even empty) to enable with defaults; omit to disable."},
	"accept_dtmf":      {Description: "If false, this leg will not receive DTMF digits broadcast from other legs in the same room. Defaults to true.", Default: true},
	"app_id":           {Description: "Application identifier. Carried through to all events for this leg. Use to filter the WebSocket event stream by app."},
	"speech_detection": {Description: "If true, emit speaking.started and speaking.stopped events for this leg. If false, suppress them. Omit to use the server default (SPEECH_DETECTION_ENABLED env var, default false)."},
	"filters":          {Description: "Ordered audio processing chain applied to audio arriving from this leg, before it reaches the room mixer and therefore before other legs, recordings and speech-to-text see it. Each entry names a built-in filter and may carry parameters. Omit the field to use the server default (AUDIO_FILTERS env var); send an empty array for no processing. Filters run in the order given, and corrective filters should precede effects. Known filters: denoise (background noise suppression), bandpass (low_hz, high_hz), gain (volume, -8 to 8 in ~3 dB steps), pitch (shifts the voice up or down in semitones; semitones, mix), robotic (metallic voice effect that keeps speech easy to follow; pitch_hz, depth, mix), vocoder (a stronger, fully synthetic robot voice that is noticeably harder to understand; carrier_hz, bands, mix). Noise suppression removes background noise, not competing speech."},
	"custom_data":      {Description: customDataDescription},
	"rtt":              {Description: "For sip legs: offer Real-Time Text (ITU-T T.140 over RTP per RFC 4103) alongside audio. For websocket legs: enable the bidirectional text-message channel. Default: false.", Default: false},
	"srtp":             {Description: "SIP outbound only. true offers SDES-SRTP (RFC 4568): every audio section, and the text section when rtt is set, goes out as RTP/SAVP with its own a=crypto keys, and a peer that answers without an accepted key fails the call. false offers plain RTP/AVP. Either value holds for the whole call: a later re-offer on the other transport gets 488. Omit to follow SIP_SRTP, which offers SRTP only when it is \"required\". Rejected with 400 when it contradicts SIP_SRTP (true under \"disabled\", false under \"required\"). The keys travel in the SDP, so send the INVITE over TLS (a \"sips:\" URI or \";transport=tls\")."},
	"streams":          {Description: "SIP outbound only. Extra m=audio sections to offer alongside the call's primary bidirectional audio, so a multi-stream call is established by the first INVITE instead of a follow-up re-INVITE. Each entry binds its own RTP port and may be mixed into its own room. To add a stream to a call that is already up, use POST /v1/legs/{id}/streams instead."},
	"url":              {Description: "WebSocket target URL (ws:// or wss://) for outbound websocket legs. Required when type=websocket.", Format: "uri"},
	"sample_rate":      {Description: "PCM sample rate for websocket legs. The room's mixer automatically resamples between this and the room rate.", Enum: []string{"8000", "16000", "24000", "48000"}, Default: 16000},
	"wire_format":      {Description: "Audio framing for websocket legs. `binary` ships raw PCM as WebSocket binary frames; `json_base64` wraps PCM as `{\"type\":\"audio\",\"audio\":\"<base64>\"}` text frames (browser-friendly).", Enum: []string{"binary", "json_base64"}, Default: "binary"},
	"sample_format":    {Description: "On-the-wire PCM sample encoding for websocket legs. v1 only supports `s16le`.", Enum: []string{"s16le"}, Default: "s16le"},
	"livekit":          {Description: "LiveKit room join parameters (only used when type=livekit_room)."},
}

// AnswerLegRequest is the optional request body for POST /v1/legs/{id}/answer.
type AnswerLegRequest struct {
	SpeechDetection *bool        `json:"speech_detection,omitempty"` // override server default for speaking.started/speaking.stopped events
	Filters         []FilterSpec `json:"filters,omitempty"`          // ingress audio processing chain; omit for the server default, send [] for none
	Codec           string       `json:"codec,omitempty"`            // explicit codec to use (must be in the remote offer)

	// Streams routes the caller's additional audio streams to rooms once the
	// answer is negotiated. Positional: entry i addresses the i-th accepted
	// stream beyond the primary, in m-line order.
	Streams []AnswerLegStream `json:"streams,omitempty"`

	CustomData events.CustomData `json:"custom_data,omitempty"`
}

// AnswerLegStream places one of an inbound call's additional audio streams into
// a room at answer time.
type AnswerLegStream struct {
	RoomID string `json:"room_id,omitempty"`
	Role   string `json:"role,omitempty"`
}

var answerLegStreamFields = map[string]FieldEnrichment{
	"room_id": {Description: "Room to mix this stream into once the answer is negotiated. May differ from the room the leg itself joins."},
	"role":    {Description: "Routing role for this stream inside its room."},
}

var answerLegRequestFields = map[string]FieldEnrichment{
	"speech_detection": {Description: "If true, emit speaking.started and speaking.stopped events for this leg. If false, suppress them. Omit to use the server default (SPEECH_DETECTION_ENABLED env var, default false)."},
	"filters":          {Description: "Ordered audio processing chain applied to audio arriving from this leg, before it reaches the room mixer and therefore before other legs, recordings and speech-to-text see it. Each entry names a built-in filter and may carry parameters. Omit the field to use the server default (AUDIO_FILTERS env var); send an empty array for no processing. Filters run in the order given, and corrective filters should precede effects. Known filters: denoise (background noise suppression), bandpass (low_hz, high_hz), gain (volume, -8 to 8 in ~3 dB steps). Noise suppression removes background noise, not competing speech."},
	"codec":            {Description: "Explicit codec for the answer SDP. Must appear in the remote offer's offered_codecs list. Omit to use the server's default preference order.", Enum: CodecsItemEnum},
	"custom_data":      {Description: customDataMutableDescription},
	"streams":          {Description: "Rooms for the caller's additional audio streams, applied once the answer is negotiated. Positional: entry i addresses the i-th accepted stream beyond the primary, in m-line order — the caller's offer decides how many exist, so an entry with no matching stream is ignored. Use POST /v1/legs/{id}/streams/{streamId}/room to re-route a stream later."},
}

// EarlyMediaLegRequest is the optional request body for POST /v1/legs/{id}/early-media.
type EarlyMediaLegRequest struct {
	Codec      string            `json:"codec,omitempty"` // explicit codec to use (must be in the remote offer)
	CustomData events.CustomData `json:"custom_data,omitempty"`
}

var earlyMediaLegRequestFields = map[string]FieldEnrichment{
	"codec":       {Description: "Explicit codec for the 183 Session Progress SDP. Must appear in the remote offer's offered_codecs list. Omit to use the server's default preference order.", Enum: CodecsItemEnum},
	"custom_data": {Description: customDataMutableDescription},
}

// RingLegRequest is the optional request body for POST /v1/legs/{id}/ring.
type RingLegRequest struct {
	CustomData events.CustomData `json:"custom_data,omitempty"`
}

var ringLegRequestFields = map[string]FieldEnrichment{
	"custom_data": {Description: customDataMutableDescription},
}

// DeleteLegRequest is the optional request body for DELETE /v1/legs/{id}.
// Honored only for unanswered SIP inbound legs (state ringing or
// early_media). For connected legs the body is ignored and the leg is hung
// up via SIP BYE with the legacy `api_hangup` reason.
type DeleteLegRequest struct {
	Reason string `json:"reason,omitempty"`
}

// DeleteReasonEnum lists the reason values accepted on DELETE /v1/legs/{id}.
// Each maps to a SIP final response code on unanswered legs and ends up in
// the resulting leg.disconnected event's cdr.reason.
var DeleteReasonEnum = []string{"busy", "declined", "rejected", "unavailable", "not_found", "forbidden", "server_error"}

var deleteLegRequestFields = map[string]FieldEnrichment{
	"reason": {Description: "Disconnect reason. Only honored for unanswered SIP inbound legs (state `ringing` or `early_media`); on connected legs the body is ignored and the leg is hung up with the legacy `api_hangup` reason. The value flows through to `leg.disconnected`'s `cdr.reason` and selects the SIP final response: `busy`→486, `declined`/`rejected`→603, `unavailable`→480, `not_found`→404, `forbidden`→403, `server_error`→500.", Enum: DeleteReasonEnum},
}

// TransferRequest is the body for POST /v1/legs/{id}/transfer.
type TransferRequest struct {
	Target         string            `json:"target"`                     // SIP URI of the third party
	ReplacesLegID  string            `json:"replaces_leg_id,omitempty"`  // attended transfer: existing leg whose dialog is replaced
	ReferToHeaders map[string]string `json:"refer_to_headers,omitempty"` // headers embedded in the Refer-To URI for the peer's INVITE
	Headers        map[string]string `json:"headers,omitempty"`          // headers set on the REFER request itself
}

var transferRequestFields = map[string]FieldEnrichment{
	"target":           {Description: "SIP URI to transfer the call to (e.g. \"sip:bob@example.com\")."},
	"replaces_leg_id":  {Description: "ID of an existing connected SIP leg whose dialog should be replaced (attended transfer). Omit for blind transfer."},
	"refer_to_headers": {Description: "SIP headers to carry to the transfer target, embedded as URI headers in the Refer-To (RFC 3261 §19.1.1), e.g. `<sip:bob@example.com?User-to-User=...>`; the peer copies them into the INVITE it sends to the target. Values are percent-encoded for you. Whether a peer honours them is peer-specific. Dialog and routing headers (RFC 3261 §19.1.5), `body` and `Replaces` are rejected — use `replaces_leg_id` for attended transfer."},
	"headers":          {Description: "SIP headers to set on the REFER request itself, read by the peer that receives the REFER. A `Referred-By` given here replaces the default one. `Refer-To`, `Contact` and the dialog and routing headers are rejected."},
}

// SIPAuth holds digest authentication credentials.
type SIPAuth struct {
	Username string `json:"username,omitempty"`
	Password string `json:"password"`
}

var sipAuthFields = map[string]FieldEnrichment{
	"username": {Description: "Digest auth username. Optional for whatsapp legs (defaults to `from` with '+' stripped, per Meta's spec)."},
	"password": {Description: "Digest auth password."},
}

// AMDParams configures per-call Answering Machine Detection thresholds.
// All durations are in milliseconds. Zero values fall back to global defaults.
type AMDParams struct {
	InitialSilenceTimeout int `json:"initial_silence_timeout,omitempty"` // ms — max silence before no_speech
	GreetingDuration      int `json:"greeting_duration,omitempty"`       // ms — speech threshold for machine
	AfterGreetingSilence  int `json:"after_greeting_silence,omitempty"`  // ms — silence after speech for human
	TotalAnalysisTime     int `json:"total_analysis_time,omitempty"`     // ms — hard analysis deadline
	MinimumWordLength     int `json:"minimum_word_length,omitempty"`     // ms — min speech burst to count
	BeepTimeout           int `json:"beep_timeout,omitempty"`            // ms — time to wait for beep after machine (0=disabled)
}

var liveKitParamsFields = map[string]FieldEnrichment{
	"url":              {Description: "LiveKit server endpoint (wss://...). Overrides LIVEKIT_URL.", Format: "uri"},
	"token":            {Description: "Pre-signed LiveKit JWT. Mutually exclusive with `room`/`identity` (mint mode); if both are present the token wins."},
	"room":             {Description: "LiveKit room name. Required when minting (i.e. `token` is empty AND LIVEKIT_TOKEN_SIGNING_ENABLED=true)."},
	"identity":         {Description: "LiveKit participant identity. Required when minting."},
	"participant_name": {Description: "Display name for the participant; surfaces in LK Room UIs."},
	"permissions":      {Description: "LiveKit grant flags. Nil pointers default to publish=true, subscribe=true, data=false, admin=false."},
	"token_ttl":        {Description: "Go duration string (e.g. \"30m\", \"6h\"). Used only when minting. Defaults to LIVEKIT_DEFAULT_TOKEN_TTL (6h)."},
	"opus_bitrate":     {Description: "Override LIVEKIT_OPUS_BITRATE for this leg. 6000..510000.", Minimum: intPtr(6000), Maximum: intPtr(510000)},
}

var liveKitPermissionsFields = map[string]FieldEnrichment{
	"can_publish":      {Description: "Allow publishing tracks. Default true."},
	"can_subscribe":    {Description: "Allow subscribing to remote tracks. Default true."},
	"can_publish_data": {Description: "Allow publishing data channel messages. Default false (audio bridge does not use data)."},
	"room_admin":       {Description: "Grant admin actions on the room (e.g., server-side MuteTrack of remote participants). Default false."},
}

var amdParamsFields = map[string]FieldEnrichment{
	"initial_silence_timeout": {Description: "Max milliseconds of silence before declaring no_speech", Default: 2500},
	"greeting_duration":       {Description: "Speech duration threshold (ms) above which answerer is classified as machine", Default: 1500},
	"after_greeting_silence":  {Description: "Silence duration (ms) after initial speech to declare human", Default: 800},
	"total_analysis_time":     {Description: "Max analysis window in milliseconds. A threshold longer than this window suppresses that verdict; a window shorter than all of initial_silence_timeout, greeting_duration and after_greeting_silence is rejected, since the call could only end not_sure.", Default: 5000},
	"minimum_word_length":     {Description: "Minimum speech burst duration (ms) to count as a word", Default: 100},
	"beep_timeout":            {Description: "Max time (ms) to wait for the voicemail beep after machine detection. 0 or omitted = disabled.", Default: 0},
}

// LegView is the JSON representation of a leg.
type LegView struct {
	ID         string            `json:"id"`
	Type       leg.LegType       `json:"type"`
	State      leg.LegState      `json:"state"`
	RoomID     string            `json:"room_id,omitempty"`
	Muted      bool              `json:"muted"`
	Deaf       bool              `json:"deaf"`
	AcceptDTMF bool              `json:"accept_dtmf"`
	Held       bool              `json:"held"`
	Role       string            `json:"role,omitempty"`
	AppID      string            `json:"app_id,omitempty"`
	SIPHeaders map[string]string `json:"sip_headers,omitempty"`
	Headers    map[string]string `json:"headers,omitempty"`
	CustomData events.CustomData `json:"custom_data,omitempty"`
	Filters    []FilterSpec      `json:"filters,omitempty"`
	SIPCallID  string            `json:"sip_call_id,omitempty"`
}

var legViewFields = map[string]FieldEnrichment{
	"id":          {Description: "Unique leg identifier (UUID)"},
	"type":        {Description: "Leg type. Covers inbound and outbound legs of every transport; `POST /legs` creates only some of them (see `CreateLegRequest.type`).", Enum: []string{"sip_inbound", "sip_outbound", "webrtc", "whatsapp_in", "whatsapp_out", "websocket_in", "websocket_out", "moq_in", "livekit_publish", "livekit_participant"}},
	"state":       {Description: "Leg state", Enum: []string{"ringing", "early_media", "connected", "held", "hung_up"}},
	"room_id":     {Description: "Room ID if the leg is in a room, empty otherwise"},
	"muted":       {Description: "Whether the leg is muted (cannot be heard by others)"},
	"deaf":        {Description: "Whether the leg is deaf (cannot hear others)"},
	"accept_dtmf": {Description: "Whether the leg receives DTMF digits broadcast from other legs in the same room. Defaults to true."},
	"held":        {Description: "Whether the call is on hold (SIP legs only)"},
	"role":        {Description: "Routing role used by the room's audio routing matrix (e.g. \"customer\", \"agent\", \"supervisor\"). Empty string means unroled (full mesh)."},
	"app_id":      {Description: "Application identifier for event stream filtering."},
	"sip_headers": {Description: "Deprecated: X-/P- headers from the inbound INVITE. Only present on sip_inbound legs. Use `headers` for new code; it carries the same map plus surfaces handshake headers for websocket legs."},
	"headers":     {Description: "Custom protocol headers exposed by the leg's transport — X-/P- headers from a SIP INVITE, the WebSocket upgrade request, or supplied at outbound dial time. On an inbound INVITE the prefix is matched in any case and names are reported as received."},
	"custom_data": {Description: customDataDescription},
	"sip_call_id": {Description: "SIP Call-ID of the leg's INVITE, present on SIP, inbound SIPREC and WhatsApp legs. On the SIP and WhatsApp legs VoiceBlender dials it equals `id`."},
	"filters":     {Description: "The ingress audio filter chain that actually runs for this leg, after applying the server default and dropping any filter whose backing resource is unavailable. Absent when no processing is applied. Compare with the `filters` sent at creation to see what was dropped."},
}

// CreateRoomRequest is the request body for POST /v1/rooms.
type CreateRoomRequest struct {
	ID            string `json:"id"`
	WebhookURL    string `json:"webhook_url,omitempty"`
	WebhookSecret string `json:"webhook_secret,omitempty"`
	AppID         string `json:"app_id,omitempty"`
	SampleRate    int    `json:"sample_rate,omitempty"`
	ComfortNoise  *bool  `json:"comfort_noise,omitempty"`
}

var createRoomRequestFields = map[string]FieldEnrichment{
	"id":             {Description: "Custom room ID (auto-generated UUID if omitted)"},
	"webhook_url":    {Description: "Route all events for this room exclusively to this URL instead of global webhooks.", Format: "uri"},
	"webhook_secret": {Description: "HMAC-SHA256 signing secret for the per-room webhook."},
	"app_id":         {Description: "Application identifier. Carried through to all events for this room. Use to filter the WebSocket event stream by app."},
	"sample_rate":    {Description: "Mixer sample rate in Hz. Allowed values: 8000, 16000, 48000. Default: 16000.", Enum: []string{"8000", "16000", "48000"}, Default: 16000},
	"comfort_noise":  {Description: "Inject low-level comfort noise (~-75 dBFS) into otherwise silent mixer frames for this room. Omit to use the server default (`COMFORT_NOISE_ENABLED`)."},
}

// RoomView is the JSON representation of a room.
type RoomView struct {
	ID           string    `json:"id"`
	AppID        string    `json:"app_id,omitempty"`
	SampleRate   int       `json:"sample_rate"`
	Participants []LegView `json:"participants"`
}

var roomViewFields = map[string]FieldEnrichment{
	"id":           {Description: "Room identifier"},
	"app_id":       {Description: "Application identifier for event stream filtering."},
	"sample_rate":  {Description: "Mixer sample rate in Hz (8000, 16000, or 48000)."},
	"participants": {Description: "Legs currently in this room"},
}

// AddLegRequest is the request body for POST /v1/rooms/{id}/legs.
type AddLegRequest struct {
	LegID      string  `json:"leg_id"`
	Mute       *bool   `json:"mute,omitempty"`
	Deaf       *bool   `json:"deaf,omitempty"`
	AcceptDTMF *bool   `json:"accept_dtmf,omitempty"`
	Role       *string `json:"role,omitempty"`

	// Streams additionally mixes named audio streams of the leg into this room.
	// Omit to add only the leg's primary stream, which is the classic behaviour.
	Streams []AddRoomStream `json:"streams,omitempty"`
}

// AddRoomStream names one of a leg's additional audio streams to mix into the
// room being added to.
type AddRoomStream struct {
	StreamID string `json:"stream_id"`
	Role     string `json:"role,omitempty"`
}

var addRoomStreamFields = map[string]FieldEnrichment{
	"stream_id": {Description: "Stream identifier from GET /v1/legs/{id}/streams. The primary stream is not addressable here — it joins with the leg itself."},
	"role":      {Description: "Routing role for this stream inside the room."},
}

var addLegRequestFields = map[string]FieldEnrichment{
	"leg_id":      {Description: "ID of the leg to add"},
	"mute":        {Description: "If set, apply this mute state to the leg atomically before it joins the mixer (no race where un-muted audio enters the mix). Omit to leave current state untouched (useful when moving between rooms)."},
	"deaf":        {Description: "If set, apply this deaf state to the leg atomically before it joins the mixer. Omit to leave current state untouched."},
	"accept_dtmf": {Description: "If set, control whether this leg receives DTMF digits broadcast from other legs in the same room. Omit to leave current state untouched (default for new legs is true)."},
	"role":        {Description: "If set, apply this routing role to the leg atomically before it joins the mixer. The room's routing matrix (see PUT /v1/rooms/{id}/routing) decides which other legs this leg hears and is heard by based on roles. Pass \"\" to clear the role (full mesh). Omit to leave the current role untouched."},
	"streams":     {Description: "Additional audio streams of the leg to mix into this room, each with its own routing role. Omit to add only the leg's primary stream. A stream already mixed elsewhere is moved here."},
}

// LegStreamView is one negotiated audio stream (one m=audio section) of a SIP
// leg. A single-stream call has exactly one, the primary.
type LegStreamView struct {
	ID               string `json:"id"`
	MID              string `json:"mid,omitempty"`
	Index            int    `json:"index"`
	Primary          bool   `json:"primary"`
	State            string `json:"state"`
	Direction        string `json:"direction"`
	DesiredDirection string `json:"desired_direction,omitempty"`
	Codec            string `json:"codec,omitempty"`
	SampleRate       int    `json:"sample_rate,omitempty"`
	LocalPort        int    `json:"local_port,omitempty"`
	RemoteAddr       string `json:"remote_addr,omitempty"`
	SRTP             bool   `json:"srtp,omitempty"`
	Label            string `json:"label,omitempty"`
	Content          string `json:"content,omitempty"`
	Lang             string `json:"lang,omitempty"`
	RoomID           string `json:"room_id,omitempty"`
	Role             string `json:"role,omitempty"`
}

var legStreamViewFields = map[string]FieldEnrichment{
	"id":                {Description: "Stream identifier, stable for the life of the dialog. The primary stream is always \"0\"."},
	"mid":               {Description: "The stream's SDP a=mid token (RFC 5888), used to correlate it across offer/answer."},
	"index":             {Description: "Position of the stream's m= line in the SDP. Fixed for the life of the dialog (RFC 3264 §8)."},
	"primary":           {Description: "True for the call's main bidirectional audio stream, which cannot be removed or attached to a room independently."},
	"state":             {Description: "Negotiation state.", Enum: []string{"pending", "active", "removed"}},
	"direction":         {Description: "Negotiated media direction from this server's point of view.", Enum: []string{"sendrecv", "sendonly", "recvonly", "inactive"}},
	"desired_direction": {Description: "Direction requested by the application. Survives hold/unhold, unlike the negotiated direction.", Enum: []string{"sendrecv", "sendonly", "recvonly", "inactive"}},
	"codec":             {Description: "Codec the stream's media pipeline is actually running, which after a mid-call re-INVITE is the renegotiated one. Streams on one leg may use different codecs."},
	"sample_rate":       {Description: "Native sample rate of the codec the stream is running, in Hz. It follows a mid-call codec renegotiation."},
	"local_port":        {Description: "Local RTP port. Each stream binds its own port; a shared transport is undefined without BUNDLE (RFC 9143)."},
	"remote_addr":       {Description: "Remote RTP address media is currently sent to."},
	"srtp":              {Description: "True while the stream's media is encrypted with SDES-SRTP (RFC 4568). Omitted for plain RTP, and for an added stream until the peer has answered it."},
	"label":             {Description: "The stream's a=label value (RFC 4574), for correlating it with external metadata."},
	"content":           {Description: "The stream's a=content value (RFC 4796), e.g. \"main\" for original audio and \"alt\" for a translated feed."},
	"lang":              {Description: "The stream's a=lang value (RFC 8866): a BCP 47 language tag such as \"en\" or \"es-ES\"."},
	"room_id":           {Description: "Room this stream's audio is mixed into. A secondary stream may sit in a different room than its leg."},
	"role":              {Description: "Routing role of this stream within its room. Streams carry their own role, independent of their leg's."},
}

// StartSIPRECRequest is the request body for POST /v1/rooms/{id}/siprec, which
// forks a room's participants to an external session recording server.
type StartSIPRECRequest struct {
	SRSURI string `json:"srs_uri"`
	// LegIDs narrows what is recorded. Empty records everything in the room.
	LegIDs       []string          `json:"leg_ids,omitempty"`
	SessionID    string            `json:"session_id,omitempty"`
	AppID        string            `json:"app_id,omitempty"`
	AuthUsername string            `json:"auth_username,omitempty"`
	AuthPassword string            `json:"auth_password,omitempty"`
	Headers      map[string]string `json:"headers,omitempty"`
}

var startSIPRECRequestFields = map[string]FieldEnrichment{
	"leg_ids":       {Description: "Which participants to record. Each entry is either a leg ID (that leg's own audio) or \"<legID>#<streamID>\" for one of a leg's secondary audio streams mixed into the room. Empty or absent records every participant. An entry that is not in the room is a 404."},
	"srs_uri":       {Description: "SIP URI of the session recording server, e.g. \"sip:srs@recorder.example.com:5060;transport=tcp\". A recording session carries the metadata document alongside the SDP and exceeds the UDP message limit, so the target should accept TCP. The transport comes from the URI: \";transport=tcp\", or \"sips:\" / \";transport=tls\" for TLS."},
	"session_id":    {Description: "Communication session identifier put in the recording metadata. Defaults to the room ID."},
	"app_id":        {Description: "Application identifier tagged onto the resulting leg and its events."},
	"auth_username": {Description: "SIP digest username, when the recording server challenges the INVITE."},
	"auth_password": {Description: "SIP digest password, when the recording server challenges the INVITE."},
	"headers":       {Description: "Extra SIP headers to include in the INVITE. Require: siprec is always sent."},
}

// SIPRECParticipantView is one party recorded by a SIPREC session, as named by
// the RFC 7865 metadata document.
type SIPRECParticipantView struct {
	ParticipantID string `json:"participant_id"`
	AOR           string `json:"aor,omitempty"`
	Name          string `json:"name,omitempty"`
}

var siprecParticipantViewFields = map[string]FieldEnrichment{
	"participant_id": {Description: "The participant_id attribute from the recording metadata document."},
	"aor":            {Description: "The participant's address of record, e.g. \"sip:alice@example.com\"."},
	"name":           {Description: "The participant's display name, when the metadata carries one."},
}

// SIPRECStreamView is one recorded media stream: the m=audio section carrying
// it, joined to the participant the metadata binds to its a=label.
type SIPRECStreamView struct {
	LegStreamID     string `json:"leg_stream_id"`
	MID             string `json:"mid,omitempty"`
	Label           string `json:"label,omitempty"`
	Direction       string `json:"direction,omitempty"`
	Codec           string `json:"codec,omitempty"`
	RoomID          string `json:"room_id,omitempty"`
	Role            string `json:"role,omitempty"`
	ParticipantID   string `json:"participant_id,omitempty"`
	ParticipantAOR  string `json:"participant_aor,omitempty"`
	ParticipantName string `json:"participant_name,omitempty"`
}

var siprecStreamViewFields = map[string]FieldEnrichment{
	"leg_stream_id":    {Description: "Identifier of the leg stream carrying this recorded media, as used by /v1/legs/{id}/streams."},
	"mid":              {Description: "The stream's SDP a=mid token (RFC 5888)."},
	"label":            {Description: "The stream's a=label value (RFC 4574). This is the key that binds the m= section to the recording metadata."},
	"direction":        {Description: "Negotiated media direction. Always recvonly or inactive: a recording server never transmits.", Enum: []string{"recvonly", "inactive"}},
	"codec":            {Description: "Codec negotiated for this stream."},
	"room_id":          {Description: "Room this stream's audio is mixed into, when it has been attached to one."},
	"role":             {Description: "Routing role of this stream within its room. Defaults to the participant's identity."},
	"participant_id":   {Description: "Participant whose audio arrives on this stream, from the metadata's participantstreamassoc send binding."},
	"participant_aor":  {Description: "Address of record of the participant sending on this stream."},
	"participant_name": {Description: "Display name of the participant sending on this stream."},
}

// SIPRECSessionView is the state of one inbound SIPREC recording session
// (RFC 7866): who is being recorded, on which stream, and where that audio went.
type SIPRECSessionView struct {
	LegID        string                  `json:"leg_id"`
	SessionID    string                  `json:"session_id,omitempty"`
	DataMode     string                  `json:"data_mode,omitempty"`
	RoomID       string                  `json:"room_id,omitempty"`
	Participants []SIPRECParticipantView `json:"participants"`
	Streams      []SIPRECStreamView      `json:"streams"`
	Metadata     string                  `json:"metadata,omitempty"`

	// Warnings holds what the SDP disproves about the metadata; an entry means
	// the participant shown against a stream may be wrong. Empty is not
	// "verified" — an offer with no labels or no a=ssrc cname proves nothing.
	Warnings []string `json:"warnings,omitempty"`
}

var siprecSessionViewFields = map[string]FieldEnrichment{
	"leg_id":       {Description: "Leg carrying the recording session."},
	"session_id":   {Description: "Communication session being recorded, from the metadata's sessionrecordingassoc."},
	"data_mode":    {Description: "Data mode of the most recently applied metadata document (RFC 7865 §6.1).", Enum: []string{"complete", "partial"}},
	"room_id":      {Description: "Room this session's streams were attached to, when SIPREC_ROOM_MODE placed them in one."},
	"participants": {Description: "Every party currently recorded by this session."},
	"streams":      {Description: "Every negotiated media stream, joined to the participant it carries."},
	"metadata":     {Description: "The raw rs-metadata XML document as most recently received."},
	"warnings":     {Description: "What could be disproved about the metadata by the SDP it arrived with. Non-empty means the participant attributed to a stream may be wrong; the session is still recorded. Empty means nothing was disproved, which is not an assertion that the mapping is correct \u2014 an offer with no labels or no a=ssrc cname gives nothing to check against."},
}

// AddLegStreamRequest is the request body for POST /v1/legs/{id}/streams.
type AddLegStreamRequest struct {
	Direction string `json:"direction,omitempty"`
	Lang      string `json:"lang,omitempty"`
	Content   string `json:"content,omitempty"`
	Label     string `json:"label,omitempty"`
	RoomID    string `json:"room_id,omitempty"`
	Role      string `json:"role,omitempty"`
}

var addLegStreamRequestFields = map[string]FieldEnrichment{
	"direction": {Description: "Media direction for the new stream, from this server's point of view. Defaults to sendrecv.", Enum: []string{"sendrecv", "sendonly", "recvonly", "inactive"}, Default: "sendrecv"},
	"lang":      {Description: "BCP 47 language tag advertised as a=lang (RFC 8866), e.g. \"es-ES\" for a Spanish translation feed."},
	"content":   {Description: "Value advertised as a=content (RFC 4796). Use \"main\" for original audio and \"alt\" for an alternative feed such as a translation.", Enum: []string{"main", "alt", "speaker", "slides", "sl"}},
	"label":     {Description: "Value advertised as a=label (RFC 4574), for correlating the stream with external metadata."},
	"room_id":   {Description: "If set, attach the new stream to this room once it is negotiated."},
	"role":      {Description: "Routing role to apply when room_id is set."},
}

// UpdateLegStreamRequest is the request body for
// PATCH /v1/legs/{id}/streams/{streamId}. Only the routing role is mutable in
// place; the SDP-level attributes (direction, lang, content, label) are fixed
// at negotiation time.
type UpdateLegStreamRequest struct {
	Role *string `json:"role,omitempty"`
}

var updateLegStreamRequestFields = map[string]FieldEnrichment{
	"role": {Description: "New routing role for this stream inside its room. The room's routing matrix decides who hears it. Pass an empty string to clear the role (full mesh). Omit to leave it untouched. Applied atomically — the room's allow-sets are recomputed in a single mixer-mutex acquisition, so no audio bleeds through mid-change."},
}

// AttachStreamRoomRequest is the request body for
// POST /v1/legs/{id}/streams/{streamId}/room.
type AttachStreamRoomRequest struct {
	RoomID string `json:"room_id"`
	Role   string `json:"role,omitempty"`
}

var attachStreamRoomRequestFields = map[string]FieldEnrichment{
	"room_id": {Description: "Room to mix this stream into. May differ from the leg's own room."},
	"role":    {Description: "Routing role for the stream inside that room. The room's routing matrix decides who hears it."},
}

// SetLegRoleRequest is the request body for PATCH /v1/legs/{id}/role.
// Empty string clears the role (full mesh for that leg).
type SetLegRoleRequest struct {
	Role string `json:"role"`
}

var setLegRoleRequestFields = map[string]FieldEnrichment{
	"role": {Description: "New routing role for the leg. The room's routing matrix decides which other legs this leg hears and is heard by based on roles. Pass an empty string to clear the role (full mesh)."},
}

// SetLegCustomDataRequest is the request body for PUT /v1/legs/{id}/custom-data.
// The value replaces any existing custom data outright; there is no merge.
type SetLegCustomDataRequest struct {
	CustomData events.CustomData `json:"custom_data"`
}

var setLegCustomDataRequestFields = map[string]FieldEnrichment{
	"custom_data": {Description: "New opaque application JSON for the leg. Any JSON value is accepted " +
		"(object, array, string, number, boolean). Replaces the existing value outright — there is no merge. " +
		"Sending null clears it, the same as DELETE. Required: omitting the field is rejected with 400. " +
		"Capped by CUSTOM_DATA_MAX_BYTES (default 1024 bytes, 0 = unlimited)."},
}

// RoomRoutingRequest is the request body for PUT /v1/rooms/{id}/routing.
// Matrix maps a listener-role to the set of source roles that legs with
// that role are allowed to hear. A listener role with no entry defaults
// to full mesh (hears every other leg). An entry with an empty list is
// an explicit "hear nothing" (isolated listener role).
type RoomRoutingRequest struct {
	Matrix map[string][]string `json:"matrix"`
}

var roomRoutingRequestFields = map[string]FieldEnrichment{
	"matrix": {Description: "Listener-role → list of allowed source roles. Omitted listener roles default to full mesh. Empty list = hears nothing."},
}

// RoutingRowUpdate is one entry in RoomRoutingUpdateRequest.Updates. Sources
// == nil clears the row (full mesh for that listener role).
type RoutingRowUpdate struct {
	ListenerRole string   `json:"listener_role"`
	Sources      []string `json:"sources"`
}

var routingRowUpdateFields = map[string]FieldEnrichment{
	"listener_role": {Description: "The role whose row is being replaced."},
	"sources":       {Description: "New list of allowed source roles for this listener role. Pass null to clear the row (full mesh)."},
}

// RoomRoutingUpdateRequest is the request body for PATCH /v1/rooms/{id}/routing.
type RoomRoutingUpdateRequest struct {
	Updates []RoutingRowUpdate `json:"updates"`
}

var roomRoutingUpdateRequestFields = map[string]FieldEnrichment{
	"updates": {Description: "Per-listener-role row replacements applied as a single atomic update."},
}

// RoomRoutingView is the response body for GET/PUT/PATCH /v1/rooms/{id}/routing.
type RoomRoutingView struct {
	Matrix map[string][]string `json:"matrix"`
}

var roomRoutingViewFields = map[string]FieldEnrichment{
	"matrix": {Description: "Listener-role → list of allowed source roles. Roles absent from the matrix default to full mesh."},
}

// CreateRoomBridgeRequest is the request body for
// POST /v1/rooms/{id}/bridges. Direction is relative to the room in the path.
type CreateRoomBridgeRequest struct {
	ID        string `json:"id,omitempty"`
	RoomID    string `json:"room_id"`
	Direction string `json:"direction,omitempty"`
}

var createRoomBridgeRequestFields = map[string]FieldEnrichment{
	"id":        {Description: "Custom bridge ID (auto-generated UUID if omitted)"},
	"room_id":   {Description: "The other room to join. Must use the same sample rate as the room in the path."},
	"direction": {Description: "Audio flow relative to the room in the path: bidirectional (both hear each other), send (path room → other only), receive (other → path room only), none (allocated but silent). Default: bidirectional.", Enum: []string{"bidirectional", "send", "receive", "none"}, Default: "bidirectional"},
}

// UpdateRoomBridgeRequest is the request body for
// PATCH /v1/rooms/{id}/bridges/{bridgeID}.
type UpdateRoomBridgeRequest struct {
	Direction string `json:"direction"`
}

var updateRoomBridgeRequestFields = map[string]FieldEnrichment{
	"direction": {Description: "New audio flow relative to the room in the path: bidirectional, send, receive, or none.", Enum: []string{"bidirectional", "send", "receive", "none"}},
}

// BridgeView is the JSON representation of a bridge, relative to the room in
// the request path.
type BridgeView struct {
	ID         string `json:"id"`
	RoomID     string `json:"room_id"`
	Direction  string `json:"direction"`
	SampleRate int    `json:"sample_rate"`
}

var bridgeViewFields = map[string]FieldEnrichment{
	"id":          {Description: "Bridge identifier"},
	"room_id":     {Description: "The peer room joined to the room in the path"},
	"direction":   {Description: "Audio flow relative to the room in the path: bidirectional, send, receive, or none.", Enum: []string{"bidirectional", "send", "receive", "none"}},
	"sample_rate": {Description: "Shared mixer sample rate in Hz (both rooms must match)."},
}

// PlaybackRequest is the request body for POST /v1/legs/{id}/play and POST /v1/rooms/{id}/play.
type PlaybackRequest struct {
	URL      string `json:"url"`
	Tone     string `json:"tone"`
	MimeType string `json:"mime_type"`
	Repeat   int    `json:"repeat"`
	Volume   int    `json:"volume"`
}

var playbackRequestFields = map[string]FieldEnrichment{
	"url":       {Description: "URL of the audio file (mutually exclusive with tone): http(s)://, or file:///path for a file inside PLAYBACK_FILE_DIR", Format: "uri"},
	"tone":      {Description: "Built-in telephone tone name. Format: {country}_{type} or bare {type} (defaults to US). Types: ringback, busy, dial, congestion. Countries: us, gb, de, fr, au, jp, it, in, br, pl, ru. Examples: us_ringback, gb_busy, dial."},
	"mime_type": {Description: "MIME type (e.g. audio/wav). Required when using url."},
	"repeat":    {Description: "Number of times to repeat playback (url only)", Default: 0},
	"volume":    {Description: "Volume adjustment in dB (-8 to 8)", Minimum: intPtr(-8), Maximum: intPtr(8), Default: 0},
}

// SetLegFiltersRequest is the request body for PUT /v1/legs/{id}/filters.
type SetLegFiltersRequest struct {
	Filters []FilterSpec `json:"filters"`
}

var setLegFiltersRequestFields = map[string]FieldEnrichment{
	"filters": {Description: "The chain to run from now on, replacing whatever is running. Send an empty array to stop all processing. Any change is allowed, including enabling or disabling denoise, which runs at the rate the leg and room already agreed on and so adds no resampling. denoise_gtcrn runs only at 8, 12 or 16 kHz, so in a 48 kHz room it moves the chain to 16 kHz and band-limits the leg to 8 kHz. A change that did alter the chain's working rate rebuilds the resamplers behind a short fade instead of being refused. The change is staged and takes effect on the next audio block."},
}

// FilterSpec is one entry in a leg's audio filter chain.
type FilterSpec struct {
	Type   string             `json:"type"`
	Params map[string]float64 `json:"params,omitempty"`
}

var filterSpecFields = map[string]FieldEnrichment{
	"type":   {Description: "Filter name.", Enum: []string{"bandpass", "denoise", "denoise_gtcrn", "gain", "pitch", "robotic", "vocoder"}},
	"params": {Description: "Filter parameters as name/value pairs. Unknown names are ignored; out-of-range values are rejected. bandpass takes low_hz (default 300) and high_hz (default 3400); gain takes volume (-8 to 8, ~3 dB per step); pitch takes semitones (-12 to 12, default -5) and mix (0-1, default 1); robotic takes pitch_hz (50-500, default 110), depth (0-0.95, default 0.75) and mix (0-1, default 1); vocoder takes carrier_hz (40-400, default 110), bands (4-32, default 20) and mix (0-1, default 1); denoise and denoise_gtcrn take none."},
}

// VolumeRequest is the request body for PATCH /v1/legs/{id}/play/{playbackID}.
type VolumeRequest struct {
	Volume int `json:"volume"`
}

var volumeRequestFields = map[string]FieldEnrichment{
	"volume": {Description: "Volume adjustment (-8 to 8, ~3dB per step, 0 = unchanged)", Minimum: intPtr(-8), Maximum: intPtr(8)},
}

// DTMFRequest is the request body for POST /v1/legs/{id}/dtmf.
type DTMFRequest struct {
	Digits string `json:"digits"`
}

var dtmfRequestFields = map[string]FieldEnrichment{
	"digits": {Description: "DTMF digits to send (0-9, *, #)"},
}

// RTTRequest is the request body for POST /v1/legs/{id}/rtt.
type RTTRequest struct {
	Text string `json:"text"`
}

var rttRequestFields = map[string]FieldEnrichment{
	"text": {Description: "UTF-8 text to send. May be one or more characters and may include T.140 control codes (e.g. backspace U+0008, CR/LF)."},
}

// TTSRequest is the request body for POST /v1/legs/{id}/tts and POST /v1/rooms/{id}/tts.
type TTSRequest struct {
	Text     string `json:"text"`
	Voice    string `json:"voice"`
	ModelID  string `json:"model_id"`
	Language string `json:"language,omitempty"`
	Prompt   string `json:"prompt,omitempty"`
	Volume   int    `json:"volume"`
	Provider string `json:"provider,omitempty"`
	APIKey   string `json:"api_key,omitempty"`
}

var ttsRequestFields = map[string]FieldEnrichment{
	"text":     {Description: "Text to synthesize"},
	"voice":    {Description: "Provider-specific voice identifier. ElevenLabs: voice name or ID. AWS Polly: voice ID (e.g. Joanna, Matthew). Google Cloud: voice name — either full format (e.g. en-US-Neural2-F) or short name for Gemini models (e.g. Achernar, Kore). Deepgram: model name (e.g. aura-2-asteria-en). Telnyx: Provider.Model.VoiceId (e.g. Telnyx.KokoroTTS.af_heart)."},
	"model_id": {Description: "Provider-specific model/engine. ElevenLabs: model ID. AWS Polly: engine (standard, neural, long-form, generative; default neural). Google Cloud: model name (e.g. gemini-2.5-pro-tts, chirp3-hd)."},
	"language": {Description: `Language code (e.g. "en-US", "pl-pl"). Required for Google Gemini TTS voices that use short names (e.g. Achernar). Auto-extracted from full voice names like en-US-Neural2-F.`},
	"prompt":   {Description: `Style/tone instruction for promptable voice models (Google Gemini TTS only). E.g. "Read aloud in a warm, welcoming tone."`},
	"volume":   {Description: "Volume adjustment in dB (-8 to 8)", Minimum: intPtr(-8), Maximum: intPtr(8), Default: 0},
	"provider": {Description: `TTS provider: "elevenlabs" (default), "aws", "google", "deepgram", or "telnyx"`, Enum: []string{"elevenlabs", "aws", "google", "deepgram", "telnyx"}},
	"api_key":  {Description: "ElevenLabs: API key override (falls back to ELEVENLABS_API_KEY env var). AWS: optional ACCESS_KEY:SECRET_KEY override (falls back to default AWS credential chain). Google Cloud: optional API key override (falls back to Application Default Credentials). Deepgram: API key override (falls back to DEEPGRAM_API_KEY env var). Telnyx: API key override (falls back to TELNYX_API_KEY env var)."},
}

// STTRequest is the request body for POST /v1/legs/{id}/stt and POST /v1/rooms/{id}/stt.
type STTRequest struct {
	Language string `json:"language"`
	Partial  bool   `json:"partial"`
	Provider string `json:"provider,omitempty"`
	APIKey   string `json:"api_key,omitempty"`

	Model    string   `json:"model,omitempty"`
	Keyterms []string `json:"keyterms,omitempty"`

	// Deepgram v1. Pointers so that 0 (which disables endpointing) is
	// distinguishable from an absent field.
	Endpointing    *int `json:"endpointing,omitempty"`
	UtteranceEndMs *int `json:"utterance_end_ms,omitempty"`

	// Deepgram Flux.
	EagerEOTThreshold *float64 `json:"eager_eot_threshold,omitempty"`
	EOTThreshold      *float64 `json:"eot_threshold,omitempty"`
	EOTTimeoutMs      *int     `json:"eot_timeout_ms,omitempty"`
	LanguageHints     []string `json:"language_hints,omitempty"`
}

var sttRequestFields = map[string]FieldEnrichment{
	"language":            {Description: `Language code (e.g. "en", "es")`},
	"partial":             {Description: "Emit partial (non-final) transcripts", Default: false},
	"provider":            {Description: `STT provider: "elevenlabs" (default), "deepgram" (/v1/listen), "deepgram_flux" (/v2/listen, conversational turn detection), "azure" or "speechmatics"`, Enum: []string{"elevenlabs", "deepgram", "deepgram_flux", "azure", "speechmatics"}},
	"api_key":             {Description: "API key override (falls back to ELEVENLABS_API_KEY, DEEPGRAM_API_KEY, AZURE_SPEECH_KEY or SPEECHMATICS_API_KEY env var depending on provider)"},
	"model":               {Description: `Provider-specific model. Deepgram: default "nova-3". Deepgram Flux: "flux-general-en" (default) or "flux-general-multi". Speechmatics: "standard" (default) or "enhanced".`},
	"keyterms":            {Description: "Terms to boost recognition of (Deepgram, Deepgram Flux, and Speechmatics — where they become additional_vocab)."},
	"endpointing":         {Description: "Deepgram: milliseconds of silence before a segment is finalized; 0 disables endpointing. Speechmatics: maps to max_delay, clamped to 700-4000 ms; 0 leaves the provider default."},
	"utterance_end_ms":    {Description: "Deepgram: milliseconds of silence after which an stt.turn event with event=utterance_end is emitted. Deepgram requires interim results for this, which are requested automatically and still suppressed unless partial is true. Speechmatics: milliseconds of silence that close a turn and emit an stt.turn event with event=end_of_turn — default 600, capped at 2000, and 0 disables turn detection."},
	"eager_eot_threshold": {Description: "Deepgram Flux only: end-of-turn confidence that fires an eager_end_of_turn stt.turn event, enabling speculative generation. Must be between 0.3 and 0.9. When unset, no eager_end_of_turn or turn_resumed events are emitted at all."},
	"eot_threshold":       {Description: "Deepgram Flux only: end-of-turn confidence required to close a turn. Deepgram default 0.7.", Minimum: intPtr(0), Maximum: intPtr(1)},
	"eot_timeout_ms":      {Description: "Deepgram Flux only: milliseconds of silence after which a turn is closed regardless of confidence. Deepgram default 5000."},
	"language_hints":      {Description: `Deepgram Flux only: candidate language codes for the "flux-general-multi" model.`},
}

// RecordRequest is the request body for POST /v1/legs/{id}/record and POST /v1/rooms/{id}/record.
type RecordRequest struct {
	Storage             string `json:"storage"`
	MultiChannel        bool   `json:"multi_channel"`
	S3Bucket            string `json:"s3_bucket"`
	S3Region            string `json:"s3_region"`
	S3Endpoint          string `json:"s3_endpoint"`
	S3Prefix            string `json:"s3_prefix"`
	S3AccessKey         string `json:"s3_access_key"`
	S3SecretKey         string `json:"s3_secret_key"`
	GCSBucket           string `json:"gcs_bucket"`
	GCSObjectNamePrefix string `json:"gcs_object_name_prefix"`
	Filename            string `json:"filename"`
}

var recordRequestFields = map[string]FieldEnrichment{
	"storage":                {Description: `"file" (default) — local disk, "s3" — upload to S3 after recording stops, "gcs" — upload to Google Cloud Storage via the native GCS API (Application Default Credentials / Workload Identity)`, Enum: []string{"file", "s3", "gcs"}},
	"multi_channel":          {Description: "When true, record each participant to a separate mono WAV file in addition to the full mix. Only applies to room recordings.", Default: false},
	"s3_bucket":              {Description: "S3 bucket name. Overrides S3_BUCKET env var. Required if env var is not set."},
	"s3_region":              {Description: "AWS region. Overrides S3_REGION env var. Default us-east-1."},
	"s3_endpoint":            {Description: "Custom S3 endpoint (MinIO, etc.). Overrides S3_ENDPOINT env var."},
	"s3_prefix":              {Description: "Key prefix (e.g. recordings/). Overrides S3_PREFIX env var."},
	"s3_access_key":          {Description: "AWS access key ID. Overrides default credential chain."},
	"s3_secret_key":          {Description: "AWS secret access key. Must be set together with s3_access_key."},
	"gcs_bucket":             {Description: "GCS bucket name. Overrides GCS_BUCKET env var. Required if env var is not set when storage=gcs."},
	"gcs_object_name_prefix": {Description: "Object name prefix (e.g. recordings or recordings/). Overrides GCS_OBJECT_NAME_PREFIX env var. A trailing slash is added automatically when missing."},
	"filename":               {Description: "Optional output basename for the WAV file. A .wav suffix is added when missing. Must be a single path segment (no directories). Dots inside the name are preserved (only a trailing .wav is treated as the extension). Rejected with 409 if the file already exists or another recording is using the same name. When omitted, a timestamped name is generated."},
}

// ElevenLabsAgentRequest is the request body for POST /v1/legs/{id}/agent/elevenlabs
// and POST /v1/rooms/{id}/agent/elevenlabs.
type ElevenLabsAgentRequest struct {
	AgentID          string            `json:"agent_id"`
	FirstMessage     string            `json:"first_message,omitempty"`
	Language         string            `json:"language,omitempty"`
	DynamicVariables map[string]string `json:"dynamic_variables,omitempty"`
	APIKey           string            `json:"api_key,omitempty"`
}

var elevenLabsAgentRequestFields = map[string]FieldEnrichment{
	"agent_id":          {Description: "ElevenLabs agent ID"},
	"first_message":     {Description: "Override the agent's first message. The agent must allow this override in its security settings."},
	"language":          {Description: `Override the agent's language (e.g. "en", "es"). The agent must allow this override in its security settings.`},
	"dynamic_variables": {Description: "Key-value pairs passed to the agent as dynamic variables"},
	"api_key":           {Description: "API key override (falls back to ELEVENLABS_API_KEY env var)"},
}

// VAPIAgentRequest is the request body for POST /v1/legs/{id}/agent/vapi
// and POST /v1/rooms/{id}/agent/vapi.
type VAPIAgentRequest struct {
	AssistantID    string            `json:"assistant_id"`
	FirstMessage   string            `json:"first_message,omitempty"`
	VariableValues map[string]string `json:"variable_values,omitempty"`
	APIKey         string            `json:"api_key,omitempty"`
}

var vapiAgentRequestFields = map[string]FieldEnrichment{
	"assistant_id":    {Description: "VAPI assistant ID"},
	"first_message":   {Description: "Override the agent's first message"},
	"variable_values": {Description: "Key-value pairs passed as VAPI variable values (assistantOverrides.variableValues)"},
	"api_key":         {Description: "API key override (falls back to VAPI_API_KEY env var)"},
}

// PipecatAgentRequest is the request body for POST /v1/legs/{id}/agent/pipecat
// and POST /v1/rooms/{id}/agent/pipecat.
type PipecatAgentRequest struct {
	WebsocketURL string `json:"websocket_url"`
}

var pipecatAgentRequestFields = map[string]FieldEnrichment{
	"websocket_url": {Description: "WebSocket URL of the Pipecat bot (e.g. ws://my-bot:8765)", Format: "uri"},
}

// DeepgramAgentRequest is the request body for POST /v1/legs/{id}/agent/deepgram
// and POST /v1/rooms/{id}/agent/deepgram.
type DeepgramAgentRequest struct {
	Settings map[string]interface{} `json:"settings,omitempty"`
	Greeting string                 `json:"greeting,omitempty"`
	Language string                 `json:"language,omitempty"`
	APIKey   string                 `json:"api_key,omitempty"`
}

var deepgramAgentRequestFields = map[string]FieldEnrichment{
	"settings": {Description: "Full Deepgram agent settings object (agent.listen, agent.think, agent.speak, etc.). When omitted, sensible defaults are used (nova-3 STT, gpt-4o-mini LLM, aura-2-asteria-en TTS)."},
	"greeting": {Description: "Agent greeting message"},
	"language": {Description: `Language code (e.g. "en", "es")`},
	"api_key":  {Description: "API key override (falls back to DEEPGRAM_API_KEY env var)"},
}

// AgentMessageRequest is the request body for POST /v1/legs/{id}/agent/message
// and POST /v1/rooms/{id}/agent/message.
type AgentMessageRequest struct {
	Message string `json:"message"`
}

var agentMessageRequestFields = map[string]FieldEnrichment{
	"message": {Description: "Context or instruction to inject into the running agent session"},
}

// WebRTCICERestartRequest is the request body for POST /v1/legs/{id}/ice-restart.
type WebRTCICERestartRequest struct {
	SDP string `json:"sdp"`
}

// WebRTCOfferRequest is the request body for POST /v1/webrtc/offer.
type WebRTCOfferRequest struct {
	SDP        string            `json:"sdp"`
	AppID      string            `json:"app_id,omitempty"`
	CustomData events.CustomData `json:"custom_data,omitempty"`
}

var webRTCOfferRequestFields = map[string]FieldEnrichment{
	"sdp":         {Description: "SDP offer from the browser"},
	"app_id":      {Description: "Application identifier. Carried through to all events emitted for this leg, and matched against the VSI `app_id` filter."},
	"custom_data": {Description: customDataDescription},
}

// CreateTrunkRequest is the request body for POST /v1/sip/trunks. The shape
// is typed by `type`: "sip_register" (REGISTER to an upstream registrar) or
// "ip_ip" (static peering, no REGISTER).
type CreateTrunkRequest struct {
	Type        string                `json:"type"`
	AppID       string                `json:"app_id,omitempty"`
	SRTP        string                `json:"srtp,omitempty"`
	SIPRegister *SIPRegisterTrunkSpec `json:"sip_register,omitempty"`
	IPIP        *IPIPTrunkSpec        `json:"ip_ip,omitempty"`
}

// TrunkTypeEnum lists every trunk type understood by the request schema.
var TrunkTypeEnum = []string{"sip_register", "ip_ip"}

var createTrunkRequestFields = map[string]FieldEnrichment{
	"type":         {Description: "Trunk type discriminator. `sip_register` REGISTERs to an upstream registrar; `ip_ip` peers with a fixed upstream without registering.", Enum: TrunkTypeEnum},
	"app_id":       {Description: "Application identifier carried through to every event emitted by this trunk."},
	"srtp":         {Description: "SDES-SRTP policy for calls through this trunk, in both directions: outbound calls placed through it (by trunk_id or by from) and inbound calls it claims. Takes the SIP_SRTP values and replaces SIP_SRTP for those calls, stricter or looser: required makes every call through the trunk SRTP, disabled keeps it plain RTP even when SIP_SRTP is required. Omit to follow SIP_SRTP. Inbound calls are claimed by source address, which can be forged over UDP; a trunk that relaxes the server policy should use TLS.", Enum: []string{"disabled", "optional", "required"}},
	"sip_register": {Description: "Required when type == \"sip_register\". Configures the outbound REGISTER (registrar URI, AOR, digest credentials, expiry)."},
	"ip_ip":        {Description: "Required when type == \"ip_ip\". Configures static peering with a fixed upstream (peer URI, optional digest credentials, inbound source addresses, OPTIONS health check)."},
}

// SIPRegisterTrunkSpec is the per-type body for sip_register trunks. The
// password is required on creation but never returned in any response.
type SIPRegisterTrunkSpec struct {
	RegistrarURI   string `json:"registrar_uri"`
	OutboundProxy  string `json:"outbound_proxy,omitempty"`
	AOR            string `json:"aor"`
	Username       string `json:"username,omitempty"`
	Password       string `json:"password"`
	ContactUser    string `json:"contact_user,omitempty"`
	ExpiresSeconds int    `json:"expires_seconds,omitempty"`
	// TLSInsecureSkipVerify disables certificate verification for this trunk's
	// TLS next hop only.
	TLSInsecureSkipVerify bool `json:"tls_insecure_skip_verify,omitempty"`
	// UnregisterOnDrain defaults to true when omitted.
	UnregisterOnDrain *bool `json:"unregister_on_drain,omitempty"`
}

var sipRegisterTrunkSpecFields = map[string]FieldEnrichment{
	"registrar_uri":            {Description: "Upstream registrar SIP URI (e.g. \"sip:pbx.example.com:5060\" or \"sips:pbx.example.com:5061\"). Transport is taken from the URI: a \"sips:\" scheme or a \";transport=tls\" parameter selects TLS, \";transport=tcp\" selects TCP, otherwise UDP. Note that \"transport\" is a URI parameter (\";\"), not a URI header (\"?\") — RFC 3261 section 19.1."},
	"outbound_proxy":           {Description: "Next-hop SIP proxy for this trunk's REGISTER and for outbound INVITEs placed from its AOR, attached as a loose `Route` header (the Request-URI is left unchanged, and digest auth still targets `registrar_uri`). E.g. \"sip:edge.example.com:5060;transport=tcp\". Defaults to `SIP_OUTBOUND_PROXY`; when neither is set, requests go straight to `registrar_uri`."},
	"aor":                      {Description: "Address-of-record this trunk REGISTERs (e.g. \"sip:alice@pbx.example.com\"). Becomes the From URI on outbound REGISTER, and the From / P-Asserted-Identity host on outbound INVITEs placed `from` this AOR."},
	"username":                 {Description: "Digest auth username. Defaults to the AOR user-part when empty."},
	"password":                 {Description: "Digest auth password. Required. Never returned in any response."},
	"contact_user":             {Description: "Override the user-part of the Contact header sent in REGISTER. Defaults to the AOR user-part."},
	"tls_insecure_skip_verify": {Description: "Accept this trunk's next-hop certificate without verifying it, for a `sips:` / `;transport=tls` registrar or outbound proxy whose certificate is self-signed, privately signed, or carries no SAN (`x509: certificate relies on legacy Common Name field`). Scoped to that peer's hostname — every other TLS peer is still verified in full, unlike the server-wide `SIP_TLS_INSECURE_SKIP_VERIFY`. Ignored (with a logged warning) when the next hop is not TLS, or when it is named by IP literal: such a dial sends no SNI and cannot be told apart from any other, so use `SIP_TLS_CA_FILE` or `SIP_TLS_INSECURE_SKIP_VERIFY` there. Prefer `SIP_TLS_CA_FILE` when the peer's CA can simply be trusted."},
	"unregister_on_drain":      {Description: "Unregister (REGISTER with Expires: 0) when the instance starts draining, so the provider stops sending new calls here, and register again if the drain is cancelled. Calls already up and new outbound calls through the trunk are not affected. Set false for providers that end live calls, or refuse outbound calls, from a client that is no longer registered. Defaults to true.", Default: true},
	"expires_seconds":          {Description: "Requested registration lifetime in seconds. Clamped to [SIP_OUTBOUND_REGISTRATION_MIN_EXPIRES_SECONDS, SIP_OUTBOUND_REGISTRATION_MAX_EXPIRES_SECONDS]. Default: SIP_OUTBOUND_REGISTRATION_DEFAULT_EXPIRES_SECONDS (3600)."},
}

// IPIPTrunkSpec is the per-type body for ip_ip trunks. The password is never
// returned in any response.
type IPIPTrunkSpec struct {
	PeerURI                    string   `json:"peer_uri"`
	OutboundProxy              string   `json:"outbound_proxy,omitempty"`
	AOR                        string   `json:"aor,omitempty"`
	Username                   string   `json:"username,omitempty"`
	Password                   string   `json:"password,omitempty"`
	InboundSources             []string `json:"inbound_sources,omitempty"`
	OptionsPingIntervalSeconds int      `json:"options_ping_interval_seconds,omitempty"`
	// TLSInsecureSkipVerify disables certificate verification for this trunk's
	// TLS next hop only.
	TLSInsecureSkipVerify bool `json:"tls_insecure_skip_verify,omitempty"`
}

var ipipTrunkSpecFields = map[string]FieldEnrichment{
	"peer_uri":                      {Description: "SIP URI of the peer (e.g. \"sip:203.0.113.10:5060\" or \"sips:sbc.carrier.example:5061\"). Outbound calls placed through this trunk are routed here: with a loose `Route` header when the call's Request-URI names another host, and with none when it already targets the peer. Transport is taken from the URI: a \"sips:\" scheme or a \";transport=tls\" parameter selects TLS, \";transport=tcp\" selects TCP, otherwise UDP. Any user part is ignored. When the host is an IP literal it is also matched against the source of inbound INVITEs."},
	"outbound_proxy":                {Description: "Next-hop SIP proxy for this trunk's outbound INVITEs and OPTIONS pings. When set, the INVITE carries a single loose `Route` naming the proxy, so the peer is only reached if the call's Request-URI names it. Defaults to `SIP_OUTBOUND_PROXY`; when neither is set, requests go straight to `peer_uri`. A proxy is never treated as an inbound source — list its address in `inbound_sources` if the peer's calls arrive through it."},
	"aor":                           {Description: "Optional identity this trunk presents (e.g. \"sip:acme@carrier.example\"). An outbound call whose `from` matches it, as a full URI or by user-part, is placed through this trunk without naming `trunk_id`; its host becomes the From / P-Asserted-Identity realm when `from` names none. Also used to tell apart several trunks that share an inbound source, by the To header."},
	"username":                      {Description: "Digest auth username for outbound INVITEs the peer challenges. Requires `password`. Defaults to the `aor` user-part when a password is set."},
	"password":                      {Description: "Digest auth password for outbound INVITEs the peer challenges. Optional — omit for a peer that authenticates by source address. Never returned in any response."},
	"inbound_sources":               {Description: "IP addresses and CIDR ranges (IPv4 or IPv6) that inbound INVITEs from this peer arrive from, e.g. [\"198.51.100.0/24\", \"203.0.113.7\"]. An inbound call whose source address falls in one is tagged with this trunk's `trunk_id` and inherits its `app_id`; when several trunks match, the longest prefix wins. This is a matching rule, not an access list: calls from other addresses are still accepted. The `peer_uri` host is included automatically when it is an IP literal; hostnames are never resolved. At most 64 entries; a /0 range is rejected."},
	"options_ping_interval_seconds": {Description: "Seconds between OPTIONS health checks sent to the peer; 0 (the default) disables them. With checks on, the trunk's status follows the peer — `active` when it answers, `failed` when it does not — and `sip.trunk_up` / `sip.trunk_down` are published on each change. Any reply counts as up, including 404 or 405, except 408 and 5xx other than 501; no reply within 5 seconds counts as down. With checks off the trunk stays `active`. Status is informational: calls are attempted on a `failed` trunk too.", Minimum: intPtr(0), Maximum: intPtr(3600), Default: 0},
	"tls_insecure_skip_verify":      {Description: "Accept this trunk's next-hop certificate without verifying it, for a `sips:` / `;transport=tls` peer or outbound proxy whose certificate is self-signed or privately signed. Scoped to that peer's hostname — every other TLS peer is still verified in full. Ignored (with a logged warning) when the next hop is not TLS or is named by IP literal; use `SIP_TLS_CA_FILE` or `SIP_TLS_INSECURE_SKIP_VERIFY` there."},
}

// SchemaEnrichments maps "TypeName.json_field_name" → enrichment metadata.
// These are the descriptions, enums, formats, defaults, and constraints
// that cannot be derived from Go struct definitions alone.
func SchemaEnrichments() map[string]FieldEnrichment {
	all := make(map[string]FieldEnrichment)
	collect := func(typeName string, fields map[string]FieldEnrichment) {
		for k, v := range fields {
			all[typeName+"."+k] = v
		}
	}
	collect("LegView", legViewFields)
	collect("RoomView", roomViewFields)
	collect("CreateLegRequest", createLegRequestFields)
	collect("AnswerLegRequest", answerLegRequestFields)
	collect("EarlyMediaLegRequest", earlyMediaLegRequestFields)
	collect("RingLegRequest", ringLegRequestFields)
	collect("DeleteLegRequest", deleteLegRequestFields)
	collect("SIPAuth", sipAuthFields)
	collect("AMDParams", amdParamsFields)
	collect("FilterSpec", filterSpecFields)
	collect("SetLegFiltersRequest", setLegFiltersRequestFields)
	collect("LiveKitParams", liveKitParamsFields)
	collect("LiveKitPermissions", liveKitPermissionsFields)
	collect("TransferRequest", transferRequestFields)
	collect("CreateRoomRequest", createRoomRequestFields)
	collect("AddLegRequest", addLegRequestFields)
	collect("CreateRoomBridgeRequest", createRoomBridgeRequestFields)
	collect("UpdateRoomBridgeRequest", updateRoomBridgeRequestFields)
	collect("BridgeView", bridgeViewFields)
	collect("PlaybackRequest", playbackRequestFields)
	collect("VolumeRequest", volumeRequestFields)
	collect("DTMFRequest", dtmfRequestFields)
	collect("RTTRequest", rttRequestFields)
	collect("TTSRequest", ttsRequestFields)
	collect("STTRequest", sttRequestFields)
	collect("RecordRequest", recordRequestFields)
	collect("ElevenLabsAgentRequest", elevenLabsAgentRequestFields)
	collect("VAPIAgentRequest", vapiAgentRequestFields)
	collect("PipecatAgentRequest", pipecatAgentRequestFields)
	collect("DeepgramAgentRequest", deepgramAgentRequestFields)
	collect("AgentMessageRequest", agentMessageRequestFields)
	collect("WebRTCOfferRequest", webRTCOfferRequestFields)
	collect("SetLegRoleRequest", setLegRoleRequestFields)
	collect("SetLegCustomDataRequest", setLegCustomDataRequestFields)
	collect("LegStreamView", legStreamViewFields)
	collect("StartSIPRECRequest", startSIPRECRequestFields)
	collect("SIPRECSessionView", siprecSessionViewFields)
	collect("SIPRECParticipantView", siprecParticipantViewFields)
	collect("SIPRECStreamView", siprecStreamViewFields)
	collect("CreateLegStream", createLegStreamFields)
	collect("AnswerLegStream", answerLegStreamFields)
	collect("UpdateLegStreamRequest", updateLegStreamRequestFields)
	collect("AddRoomStream", addRoomStreamFields)
	collect("AddLegStreamRequest", addLegStreamRequestFields)
	collect("AttachStreamRoomRequest", attachStreamRoomRequestFields)
	collect("RoomRoutingRequest", roomRoutingRequestFields)
	collect("RoomRoutingUpdateRequest", roomRoutingUpdateRequestFields)
	collect("RoutingRowUpdate", routingRowUpdateFields)
	collect("RoomRoutingView", roomRoutingViewFields)
	collect("CreateTrunkRequest", createTrunkRequestFields)
	collect("SIPRegisterTrunkSpec", sipRegisterTrunkSpecFields)
	collect("IPIPTrunkSpec", ipipTrunkSpecFields)
	return all
}
