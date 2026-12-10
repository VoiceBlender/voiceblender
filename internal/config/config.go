package config

import (
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/VoiceBlender/voiceblender/internal/codec"
	"github.com/VoiceBlender/voiceblender/internal/providercfg"
	"github.com/google/uuid"
)

type Config struct {
	InstanceID        string
	SIPBindIP         string
	SIPBindIPV6       string // IPv6 advertised address; mirrors SIPBindIP for v6 deployments
	SIPListenIP       string
	SIPListenIPV6     string // IPv6 socket bind; falls back to SIPBindIPV6
	SIPExternalIP     string
	SIPLocalNets      string // comma-separated CIDRs/IPs advertised SIP_BIND_IP instead of SIP_EXTERNAL_IP / SIP_DOMAIN
	SIPAllowedIPs     string // comma-separated IPs and CIDR ranges SIP requests are accepted from; empty = accept all
	SIPPort           string
	SIPTLSPort        string // "" = TLS disabled
	SIPTLSCert        string // path to CA-signed cert (fullchain.pem)
	SIPTLSKey         string // path to private key (privkey.pem)
	SIPTLSCAFile      string // extra PEM roots trusted when dialing remote peers over TLS
	SIPTLSInsecure    bool   // accept any certificate a remote peer presents
	SIPDebug          bool   // dump full SIP message content for every request and response
	SIPDomain         string // FQDN advertised in From/Contact/Via for all outbound SIP. Falls back to SIP_EXTERNAL_IP / SIP_BIND_IP when empty.
	SIPHost           string
	HTTPAddr          string
	AllowedIPs        string // comma-separated IPs and CIDR ranges; empty = allow all
	TrustProxyHeaders bool   // when true, leftmost X-Forwarded-For is the client IP for the allowlist check

	ShutdownTimeoutSeconds int // bound on the ordered shutdown
	DrainTimeoutSeconds    int // default drain time limit; 0 = no limit
	DrainEmptyGraceSeconds int // time at zero legs before a drain counts as drained
	DrainRetryAfterSeconds int // Retry-After on 503s while draining or stopping

	ICEServers         []string
	WebRTCExternalIPs  []string // Public IPs to advertise as host ICE candidates (pion SetNAT1To1IPs); needed when VB runs behind NAT/Docker
	RecordingDir       string
	LogLevel           string
	WebhookURL         string
	WebhookSecret      string
	CustomDataMaxBytes int // cap on a leg's custom_data JSON; 0 = unlimited
	ElevenLabsAPIKey   string
	ElevenLabs         providercfg.ElevenLabs
	VAPIAPIKey         string
	VAPI               providercfg.VAPI
	DeepgramAPIKey     string
	Deepgram           providercfg.Deepgram
	AzureSpeechKey     string
	AzureSpeechRegion  string
	SpeechmaticsAPIKey string
	// SpeechmaticsURL is the full realtime endpoint, so a data-residency
	// region or a self-hosted container is reachable with one knob.
	SpeechmaticsURL     string
	S3Bucket            string
	S3Region            string
	S3Endpoint          string
	S3Prefix            string
	GCSBucket           string
	GCSObjectNamePrefix string
	// S3AllowInsecureEndpoint permits a plaintext http:// S3 endpoint on a
	// non-local host. Loopback and private endpoints are always allowed.
	S3AllowInsecureEndpoint bool
	// S3PreflightTimeout bounds the startup bucket probe; 0 skips it.
	S3PreflightTimeout time.Duration
	// S3RequestPreflightTimeout bounds the bucket probe for a per-request S3
	// backend; 0 skips it. Kept short: it runs inside record-start, and on VSI
	// that blocks the connection's command loop.
	S3RequestPreflightTimeout time.Duration
	TTSCacheEnabled           bool
	TTSCacheDir               string
	TTSCacheIncludeAPIKey     bool
	// TTSPreflightTTL bounds how long a staged utterance is held before it is
	// discarded. A leak backstop, not a policy knob: a speculative reply is
	// normally committed or discarded within a second.
	TTSPreflightTTL       time.Duration
	TTSPreflightMaxPerLeg int
	TTSPreflightMaxBytes  int
	RTPPortMin            int
	RTPPortMax            int
	SIPJitterBufferMs     int
	SIPJitterBufferMaxMs  int
	// A WebRTC leg survives ICE disconnected and is torn down at ICE failed,
	// so the two timeouts together bound the window for an ICE restart.
	ICEDisconnectedTimeout time.Duration
	ICEFailedTimeout       time.Duration
	// WSJitterBufferMs is the WebSocket ingress playout lead. Unlike the SIP
	// buffer it needs no separate cap: the WS ingress buffer is already bounded
	// by wsmedia's IngressBufferMs.
	WSJitterBufferMs int
	// ComfortNoiseEnabled injects low-level comfort noise into otherwise silent
	// mixer frames.
	ComfortNoiseEnabled bool
	// SIPSDPStrictMLineAnswer makes answers carry a port-0 placeholder for every
	// offered m= section we do not accept, as RFC 3264 §6 requires. It is gated
	// separately from multi-stream because it changes the SDP single-stream
	// calls emit whenever a peer offers a section we don't handle (e.g. video).
	SIPSDPStrictMLineAnswer bool
	// SIPSRTP is the SDES-SRTP policy for classic SIP legs: "disabled",
	// "optional" or "required".
	SIPSRTP string
	// SIPRTCP sends RTCP reports on SIP audio streams that multiplex RTCP
	// onto the RTP port (RFC 5761).
	SIPRTCP          bool
	SIPReferAutoDial bool
	// SIPReferConsultTimeoutMs bounds how long an inbound REFER is parked
	// awaiting an app accept/decline decision (via the transfer commands) before
	// it auto-declines with 603 — fail-closed, matching the default-deny behaviour
	// when no controller handles the transfer. Only used when SIPReferAutoDial is
	// false (the app-driven consult path).
	SIPReferConsultTimeoutMs int
	SIPAutoRinging           bool
	// SIPInboundRingTimeoutSeconds bounds how long an inbound leg may stay
	// unanswered before its INVITE is dropped without a final response, so a
	// peer that never sends CANCEL cannot pin a leg forever. 0 = unbounded.
	SIPInboundRingTimeoutSeconds int
	SIPTCPEnabled                bool // listen for SIP over TCP alongside UDP; needed for inbound SIPREC, whose INVITEs are too large for UDP
	SIPUseSourceSocket           bool // when true, send SIP responses and in-dialog requests to the request's source socket instead of Contact / Via sent-by; needed when peers advertise unroutable addresses (e.g. behind NAT)

	SIPRegistrationDefaultExpiresSeconds int
	SIPRegistrationMaxExpiresSeconds     int
	SIPRegistrationSweepIntervalMs       int
	SIPRegistrationAllowMultipleContacts bool

	// Inbound digest authentication. A VSI/REST client may challenge an
	// inbound INVITE or REGISTER; VoiceBlender then issues a 401 and verifies
	// the credentialed retry. ConsultTimeout bounds how long an inbound
	// REGISTER is parked waiting for a client decision. RegisterDefault
	// ("reject" | "accept", default "reject") is the fallback applied when that
	// window elapses with no decision — fail-closed by default, so an
	// unanswered REGISTER is denied rather than bound. NonceTTL bounds the
	// lifetime of an issued challenge nonce.
	SIPInboundAuthConsultTimeoutMs int
	SIPInboundAuthNonceTTLSeconds  int
	SIPInboundRegisterDefault      string

	SIPOutboundRegistrationDefaultExpiresSeconds int
	SIPOutboundRegistrationMinExpiresSeconds     int
	SIPOutboundRegistrationMaxExpiresSeconds     int
	SIPOutboundRegistrationRefreshRatio          float64
	SIPOutboundRegistrationFailureBackoffMaxMs   int
	// SIPOutboundProxy is the default next hop for outbound REGISTERs and
	// INVITEs, overridden per-trunk and per-leg by `outbound_proxy`. Validated
	// at startup; stored raw because this package does not import sipgo.
	SIPOutboundProxy   string
	VSIEventBufferSize int
	DefaultSampleRate  int

	// AudioFilters is the server-default ingress filter chain for new legs,
	// as an ordered list ("bandpass:low_hz=300,denoise"). Kept raw here and
	// parsed at startup, where an unusable value can be reported rather than
	// silently dropped. A per-leg `filters` field overrides it.
	AudioFilters           string
	SpeechDetectionEnabled bool

	// The voxlock filter. Off without a model file; the GPU is used only in
	// a build with -tags cuda.
	VoxlockModel       string
	VoxlockInt8        bool
	VoxlockFrameMs     int
	VoxlockGPU         bool
	VoxlockGPUDevice   int
	VoxlockGPUMaxCalls int
	VoxlockPlayoutMs   int

	// Codecs is the engine's supported codec list, ordered by preference. Used
	// for both outbound offer construction and inbound offer/answer matching —
	// a codec absent from this list is not negotiable in either direction.
	Codecs []codec.CodecType

	// AMR-WB (G.722.2, RFC 4867) codec parameters.
	AMRWBMode         int  // encoder speech-mode ceiling 0..8 (default 2 = 12.65 kbit/s), clamped to the peer's mode-set
	AMRWBOctetAligned bool // offer octet-aligned framing (default true)

	// AMR-NB (RFC 4867) codec parameters.
	AMRNBMode         int  // encoder speech-mode ceiling 0..7 (default 7 = 12.2 kbit/s, GSM-EFR), clamped to the peer's mode-set
	AMRNBOctetAligned bool // offer octet-aligned framing (default true)

	// Opus target bitrates (bps), capped per call by the peer's
	// maxaveragebitrate.
	SIPOpusBitrate    int
	WebRTCOpusBitrate int

	// SIPREC (RFC 7865 / RFC 7866) session recording server.
	SIPRECEnabled          bool // accept inbound recording sessions; off by default
	SIPRECAutoAnswer       bool // answer immediately instead of waiting for POST /legs/{id}/answer
	SIPRECMaxStreams       int  // cap on accepted m=audio sections per recording session
	SIPRECMetadataMaxBytes int  // cap on the rs-metadata document size
	SIPRECAutoRecord       bool // start multi-channel recording when a session starts
	SIPRECSRCEnabled       bool // originate outbound recording sessions to an external SRS
	SIPRECRoomMode         string
	SIPRECRoomID           string

	MoQEnabled     bool
	MoQListenAddr  string
	MoQTLSCertFile string
	MoQTLSKeyFile  string
	MoQOpusBitrate int

	LiveKitEnabled             bool
	LiveKitURL                 string // wss:// endpoint of the LiveKit server
	LiveKitOpusBitrate         int
	LiveKitTokenSigningEnabled bool   // opt-in: when true, VB can mint JWTs from API key/secret
	LiveKitAPIKey              string // required when LiveKitTokenSigningEnabled=true
	LiveKitAPISecret           string // required when LiveKitTokenSigningEnabled=true; redact in logs
	LiveKitDefaultTokenTTL     time.Duration
}

func Load() Config {
	defaultRate := envInt("DEFAULT_SAMPLE_RATE", 16000)
	if defaultRate != 8000 && defaultRate != 16000 && defaultRate != 48000 {
		defaultRate = 16000
	}
	elevenLabs := providercfg.ElevenLabs{
		BaseURL:        envOr("ELEVENLABS_BASE_URL", providercfg.ElevenLabsDefaultBaseURL),
		DisableLogging: !envBool("ELEVENLABS_ENABLE_LOGGING", true),
	}
	deepgram := providercfg.Deepgram{
		BaseURL:   envOr("DEEPGRAM_BASE_URL", providercfg.DeepgramDefaultBaseURL),
		MIPOptOut: envBool("DEEPGRAM_MIP_OPT_OUT", false),
	}
	return Config{
		InstanceID:                envOr("INSTANCE_ID", uuid.New().String()),
		SIPBindIP:                 envOr("SIP_BIND_IP", "127.0.0.1"),
		SIPBindIPV6:               os.Getenv("SIP_BIND_IPV6"),   // empty = no IPv6 advertised
		SIPListenIP:               os.Getenv("SIP_LISTEN_IP"),   // empty = same as SIP_BIND_IP
		SIPListenIPV6:             os.Getenv("SIP_LISTEN_IPV6"), // empty = same as SIP_BIND_IPV6
		SIPExternalIP:             os.Getenv("SIP_EXTERNAL_IP"), // public IP for NAT/Docker
		SIPLocalNets:              os.Getenv("SIP_LOCAL_NETS"),
		SIPAllowedIPs:             os.Getenv("SIP_ALLOWED_IPS"),
		SIPPort:                   envOr("SIP_PORT", "5060"),
		SIPTLSPort:                os.Getenv("SIP_TLS_PORT"),
		SIPTLSCert:                os.Getenv("SIP_TLS_CERT"),
		SIPTLSKey:                 os.Getenv("SIP_TLS_KEY"),
		SIPTLSCAFile:              os.Getenv("SIP_TLS_CA_FILE"),
		SIPTLSInsecure:            envBool("SIP_TLS_INSECURE_SKIP_VERIFY", false),
		SIPDebug:                  os.Getenv("SIP_DEBUG") == "true",
		SIPDomain:                 os.Getenv("SIP_DOMAIN"),
		SIPHost:                   envOr("SIP_HOST", "voiceblender"),
		HTTPAddr:                  envOr("HTTP_ADDR", ":8080"),
		AllowedIPs:                os.Getenv("ALLOWED_IPS"),
		TrustProxyHeaders:         envBool("TRUST_PROXY_HEADERS", false),
		ShutdownTimeoutSeconds:    max(1, envInt("SHUTDOWN_TIMEOUT_SECONDS", 8)),
		DrainTimeoutSeconds:       max(0, envInt("DRAIN_TIMEOUT_SECONDS", 0)),
		DrainEmptyGraceSeconds:    max(0, envInt("DRAIN_EMPTY_GRACE_SECONDS", 5)),
		DrainRetryAfterSeconds:    max(0, envInt("DRAIN_RETRY_AFTER_SECONDS", 60)),
		ICEServers:                strings.Split(envOr("ICE_SERVERS", "stun:stun.l.google.com:19302"), ","),
		WebRTCExternalIPs:         parseExternalIPs(os.Getenv("WEBRTC_EXTERNAL_IPS")),
		ICEDisconnectedTimeout:    envPositiveDuration("WEBRTC_ICE_DISCONNECTED_TIMEOUT", 5*time.Second),
		ICEFailedTimeout:          envPositiveDuration("WEBRTC_ICE_FAILED_TIMEOUT", 25*time.Second),
		RecordingDir:              envOr("RECORDING_DIR", "/tmp/recordings"),
		LogLevel:                  envOr("LOG_LEVEL", "info"),
		WebhookURL:                os.Getenv("WEBHOOK_URL"),
		WebhookSecret:             os.Getenv("WEBHOOK_SECRET"),
		CustomDataMaxBytes:        envInt("CUSTOM_DATA_MAX_BYTES", 1024),
		ElevenLabsAPIKey:          os.Getenv("ELEVENLABS_API_KEY"),
		ElevenLabs:                elevenLabs,
		VAPIAPIKey:                os.Getenv("VAPI_API_KEY"),
		VAPI:                      providercfg.VAPI{BaseURL: envOr("VAPI_BASE_URL", providercfg.VAPIDefaultBaseURL)},
		DeepgramAPIKey:            os.Getenv("DEEPGRAM_API_KEY"),
		Deepgram:                  deepgram,
		AzureSpeechKey:            os.Getenv("AZURE_SPEECH_KEY"),
		AzureSpeechRegion:         envOr("AZURE_SPEECH_REGION", "eastus"),
		SpeechmaticsAPIKey:        os.Getenv("SPEECHMATICS_API_KEY"),
		SpeechmaticsURL:           envOr("SPEECHMATICS_URL", "wss://eu2.rt.speechmatics.com/v2"),
		S3Bucket:                  os.Getenv("S3_BUCKET"),
		S3Region:                  envOr("S3_REGION", "us-east-1"),
		S3Endpoint:                os.Getenv("S3_ENDPOINT"),
		S3Prefix:                  os.Getenv("S3_PREFIX"),
		GCSBucket:                 os.Getenv("GCS_BUCKET"),
		GCSObjectNamePrefix:       os.Getenv("GCS_OBJECT_NAME_PREFIX"),
		S3AllowInsecureEndpoint:   envBool("S3_ALLOW_INSECURE_ENDPOINT", false),
		S3PreflightTimeout:        envDuration("S3_PREFLIGHT_TIMEOUT", 10*time.Second),
		S3RequestPreflightTimeout: envDuration("S3_REQUEST_PREFLIGHT_TIMEOUT", 2*time.Second),
		TTSCacheEnabled:           os.Getenv("TTS_CACHE_ENABLED") == "true",
		TTSCacheDir:               envOr("TTS_CACHE_DIR", "/tmp/tts_cache"),
		TTSCacheIncludeAPIKey:     os.Getenv("TTS_CACHE_INCLUDE_API_KEY") == "true",
		TTSPreflightTTL:           envDuration("TTS_PREFLIGHT_TTL", 30*time.Second),
		TTSPreflightMaxPerLeg:     envInt("TTS_PREFLIGHT_MAX_PER_LEG", 3),
		TTSPreflightMaxBytes:      envInt("TTS_PREFLIGHT_MAX_BYTES", 4*1024*1024),
		RTPPortMin:                envInt("RTP_PORT_MIN", 10000),
		RTPPortMax:                envInt("RTP_PORT_MAX", 20000),
		SIPJitterBufferMs:         envInt("SIP_JITTER_BUFFER_MS", 0),
		SIPJitterBufferMaxMs:      envInt("SIP_JITTER_BUFFER_MAX_MS", 300),
		WSJitterBufferMs:          envInt("WS_JITTER_BUFFER_MS", 0),
		ComfortNoiseEnabled:       envBool("COMFORT_NOISE_ENABLED", true),
		SIPSDPStrictMLineAnswer:   envBool("SIP_SDP_STRICT_MLINE_ANSWER", false),
		SIPSRTP:                   envOr("SIP_SRTP", "optional"),
		SIPRTCP:                   envBool("SIP_RTCP", true),
		SIPReferAutoDial:          os.Getenv("SIP_REFER_AUTO_DIAL") == "true",
		SIPReferConsultTimeoutMs:  envInt("SIP_REFER_CONSULT_TIMEOUT_MS", 2000),
		SIPAutoRinging:            os.Getenv("SIP_AUTO_RINGING") == "true",
		SIPTCPEnabled:             envBool("SIP_TCP_ENABLED", false),
		SIPUseSourceSocket:        os.Getenv("SIP_USE_SOURCE_SOCKET") == "true",

		SIPRegistrationDefaultExpiresSeconds: envInt("SIP_REGISTRATION_DEFAULT_EXPIRES_SECONDS", 3600),
		SIPRegistrationMaxExpiresSeconds:     envInt("SIP_REGISTRATION_MAX_EXPIRES_SECONDS", 7200),
		SIPRegistrationSweepIntervalMs:       envInt("SIP_REGISTRATION_SWEEP_INTERVAL_MS", 1000),
		SIPRegistrationAllowMultipleContacts: envBool("SIP_REGISTRATION_ALLOW_MULTIPLE_CONTACTS", true),

		SIPInboundRingTimeoutSeconds:   envInt("SIP_INBOUND_RING_TIMEOUT_SECONDS", 180),
		SIPInboundAuthConsultTimeoutMs: envInt("SIP_INBOUND_AUTH_CONSULT_TIMEOUT_MS", 2000),
		SIPInboundAuthNonceTTLSeconds:  envInt("SIP_INBOUND_AUTH_NONCE_TTL_SECONDS", 60),
		SIPInboundRegisterDefault:      envOr("SIP_INBOUND_REGISTER_DEFAULT", "reject"),

		SIPOutboundRegistrationDefaultExpiresSeconds: envInt("SIP_OUTBOUND_REGISTRATION_DEFAULT_EXPIRES_SECONDS", 3600),
		SIPOutboundRegistrationMinExpiresSeconds:     envInt("SIP_OUTBOUND_REGISTRATION_MIN_EXPIRES_SECONDS", 60),
		SIPOutboundRegistrationMaxExpiresSeconds:     envInt("SIP_OUTBOUND_REGISTRATION_MAX_EXPIRES_SECONDS", 7200),
		SIPOutboundRegistrationRefreshRatio:          envFloat("SIP_OUTBOUND_REGISTRATION_REFRESH_RATIO", 0.5),
		SIPOutboundRegistrationFailureBackoffMaxMs:   envInt("SIP_OUTBOUND_REGISTRATION_FAILURE_BACKOFF_MAX_MS", 300000),
		SIPOutboundProxy:       os.Getenv("SIP_OUTBOUND_PROXY"),
		VSIEventBufferSize:     vsiBufferSize(envInt("VSI_EVENT_BUFFER_SIZE", 256)),
		DefaultSampleRate:      defaultRate,
		AudioFilters:           os.Getenv("AUDIO_FILTERS"),
		SpeechDetectionEnabled: os.Getenv("SPEECH_DETECTION_ENABLED") == "true",

		VoxlockModel:       os.Getenv("VOXLOCK_MODEL"),
		VoxlockInt8:        envBool("VOXLOCK_INT8", true),
		VoxlockFrameMs:     envInt("VOXLOCK_FRAME_MS", 16),
		VoxlockGPU:         !strings.EqualFold(envOr("VOXLOCK_GPU", "auto"), "off"),
		VoxlockGPUDevice:   envInt("VOXLOCK_GPU_DEVICE", 0),
		VoxlockGPUMaxCalls: envInt("VOXLOCK_GPU_MAX_CALLS", 64),
		VoxlockPlayoutMs:   envInt("VOXLOCK_PLAYOUT_MS", 80),

		Codecs: parseCodecList(os.Getenv("SIP_CODECS"), []codec.CodecType{codec.CodecPCMU, codec.CodecPCMA}),

		AMRWBMode:         amrwbMode(envInt("AMRWB_MODE", 2)),
		AMRWBOctetAligned: envBool("AMRWB_OCTET_ALIGNED", true),

		AMRNBMode:         amrnbMode(envInt("AMRNB_MODE", 7)),
		AMRNBOctetAligned: envBool("AMRNB_OCTET_ALIGNED", true),

		SIPOpusBitrate:    opusBitrate(envInt("SIP_OPUS_BITRATE", codec.DefaultOpusBitrate)),
		WebRTCOpusBitrate: opusBitrate(envInt("WEBRTC_OPUS_BITRATE", codec.DefaultOpusBitrate)),

		SIPRECEnabled:          envBool("SIPREC_ENABLED", false),
		SIPRECAutoAnswer:       envBool("SIPREC_AUTO_ANSWER", true),
		SIPRECMaxStreams:       envInt("SIPREC_MAX_STREAMS", 8),
		SIPRECMetadataMaxBytes: envInt("SIPREC_METADATA_MAX_BYTES", 65536),
		SIPRECAutoRecord:       envBool("SIPREC_AUTO_RECORD", false),
		SIPRECSRCEnabled:       envBool("SIPREC_SRC_ENABLED", false),
		SIPRECRoomMode:         siprecRoomMode(envOr("SIPREC_ROOM_MODE", "none")),
		SIPRECRoomID:           os.Getenv("SIPREC_ROOM_ID"),

		MoQEnabled:     os.Getenv("MOQ_ENABLED") == "true",
		MoQListenAddr:  envOr("MOQ_LISTEN_ADDR", ":8443"),
		MoQTLSCertFile: os.Getenv("MOQ_TLS_CERT_FILE"),
		MoQTLSKeyFile:  os.Getenv("MOQ_TLS_KEY_FILE"),
		MoQOpusBitrate: envInt("MOQ_OPUS_BITRATE", 24000),

		LiveKitEnabled:             os.Getenv("LIVEKIT_ENABLED") == "true",
		LiveKitURL:                 os.Getenv("LIVEKIT_URL"),
		LiveKitOpusBitrate:         envInt("LIVEKIT_OPUS_BITRATE", 24000),
		LiveKitTokenSigningEnabled: os.Getenv("LIVEKIT_TOKEN_SIGNING_ENABLED") == "true",
		LiveKitAPIKey:              os.Getenv("LIVEKIT_API_KEY"),
		LiveKitAPISecret:           os.Getenv("LIVEKIT_API_SECRET"),
		LiveKitDefaultTokenTTL:     envDuration("LIVEKIT_DEFAULT_TOKEN_TTL", 6*time.Hour),
	}
}

// Room attachment modes for an inbound SIPREC session.
const (
	SIPRECRoomModeNone       = "none"        // nothing auto-attaches; the operator drives the stream API
	SIPRECRoomModePerSession = "per_session" // one room per recording session, named siprec-<legID>
	SIPRECRoomModeFixed      = "fixed"       // every session's streams join SIPREC_ROOM_ID
)

// siprecRoomMode clamps an unrecognized mode to "none" rather than failing
// startup, so a typo cannot silently route recorded audio somewhere unexpected.
func siprecRoomMode(v string) string {
	switch strings.ToLower(strings.TrimSpace(v)) {
	case SIPRECRoomModePerSession:
		return SIPRECRoomModePerSession
	case SIPRECRoomModeFixed:
		return SIPRECRoomModeFixed
	default:
		return SIPRECRoomModeNone
	}
}

// parseExternalIPs splits a comma-separated list of IPs and drops empties.
// Returns nil for an empty input so callers can branch on len(...) == 0.
func parseExternalIPs(s string) []string {
	if strings.TrimSpace(s) == "" {
		return nil
	}
	var out []string
	for _, tok := range strings.Split(s, ",") {
		if v := strings.TrimSpace(tok); v != "" {
			out = append(out, v)
		}
	}
	return out
}

// envDuration parses a duration from the environment (Go duration string
// syntax, e.g. "30m", "6h"). Falls back to def on missing or unparseable.
func envDuration(key string, def time.Duration) time.Duration {
	if v := os.Getenv(key); v != "" {
		if d, err := time.ParseDuration(v); err == nil {
			return d
		}
	}
	return def
}

// envPositiveDuration is envDuration that also rejects zero and negatives.
func envPositiveDuration(key string, def time.Duration) time.Duration {
	if d := envDuration(key, def); d > 0 {
		return d
	}
	return def
}

// vsiBufferSize clamps the VSI per-client event buffer to a sane range.
// Below 16 the channel can't absorb even a small burst (one inbound call
// produces ~10 events). The upper bound exists only to guard against
// pathological config — at 1M slots the per-client memory footprint reaches
// roughly 100 MB at typical event sizes.
func vsiBufferSize(n int) int {
	const (
		minSize = 16
		maxSize = 1_000_000
	)
	if n < minSize {
		return minSize
	}
	if n > maxSize {
		return maxSize
	}
	return n
}

// parseCodecList parses a comma-separated list of codec names into the engine's
// preference-ordered codec slice. Unknown names and duplicates are dropped
// silently; an empty input (or a list that produces no recognized codecs)
// returns def. Whitespace around each name is trimmed.
func parseCodecList(s string, def []codec.CodecType) []codec.CodecType {
	if strings.TrimSpace(s) == "" {
		return def
	}
	var out []codec.CodecType
	seen := make(map[codec.CodecType]bool)
	for _, tok := range strings.Split(s, ",") {
		ct := codec.CodecTypeFromName(strings.TrimSpace(tok))
		if ct == codec.CodecUnknown || seen[ct] {
			continue
		}
		seen[ct] = true
		out = append(out, ct)
	}
	if len(out) == 0 {
		return def
	}
	return out
}

// amrwbMode clamps an AMR-WB speech mode to the valid range 0..8.
func amrwbMode(n int) int {
	if n < 0 {
		return 0
	}
	if n > 8 {
		return 8
	}
	return n
}

// amrnbMode clamps an AMR-NB speech mode to the valid range 0..7.
func amrnbMode(n int) int {
	if n < 0 {
		return 0
	}
	if n > 7 {
		return 7
	}
	return n
}

// opusBitrate clamps an Opus bitrate to the valid range 6000..510000.
func opusBitrate(n int) int {
	return max(codec.MinOpusBitrate, min(n, codec.MaxOpusBitrate))
}

func envInt(key string, def int) int {
	if v := os.Getenv(key); v != "" {
		if n, err := strconv.Atoi(v); err == nil {
			return n
		}
	}
	return def
}

func envFloat(key string, def float64) float64 {
	if v := os.Getenv(key); v != "" {
		if f, err := strconv.ParseFloat(v, 64); err == nil {
			return f
		}
	}
	return def
}

func envBool(key string, def bool) bool {
	switch strings.ToLower(os.Getenv(key)) {
	case "true", "1", "yes", "on":
		return true
	case "false", "0", "no", "off":
		return false
	}
	return def
}

func envOr(key, def string) string {
	if v := os.Getenv(key); v != "" {
		return v
	}
	return def
}
