package config

import (
	"testing"
	"time"

	"github.com/VoiceBlender/voiceblender/internal/codec"
)

func TestLoad_Defaults(t *testing.T) {
	// Clear env vars that could be set externally.
	for _, key := range []string{
		"INSTANCE_ID", "SIP_BIND_IP", "SIP_LISTEN_IP", "SIP_PORT", "SIP_HOST",
		"HTTP_ADDR", "ICE_SERVERS", "RECORDING_DIR", "LOG_LEVEL", "WEBHOOK_URL",
		"WEBHOOK_SECRET", "RTP_PORT_MIN", "RTP_PORT_MAX",
		"TTS_CACHE_ENABLED", "TTS_CACHE_DIR", "TTS_CACHE_INCLUDE_API_KEY",
		"AZURE_SPEECH_KEY", "AZURE_SPEECH_REGION", "DEFAULT_SAMPLE_RATE",
		"SPEECHMATICS_API_KEY", "SPEECHMATICS_URL",
		"MOQ_ENABLED", "MOQ_LISTEN_ADDR", "MOQ_TLS_CERT_FILE", "MOQ_TLS_KEY_FILE",
		"MOQ_OPUS_BITRATE", "AMRWB_MODE", "AMRWB_OCTET_ALIGNED",
		"AMRNB_MODE", "AMRNB_OCTET_ALIGNED", "SIP_CODECS",
		"SIP_INBOUND_REGISTER_DEFAULT",
		"SIP_SDP_STRICT_MLINE_ANSWER",
		"SIP_OUTBOUND_PROXY",
	} {
		t.Setenv(key, "")
	}

	cfg := Load()

	if cfg.SIPOutboundProxy != "" {
		t.Errorf("SIPOutboundProxy = %q, want empty by default", cfg.SIPOutboundProxy)
	}

	if cfg.InstanceID == "" {
		t.Fatal("expected auto-generated InstanceID")
	}
	if cfg.SIPBindIP != "127.0.0.1" {
		t.Errorf("SIPBindIP = %q, want 127.0.0.1", cfg.SIPBindIP)
	}
	if cfg.SIPPort != "5060" {
		t.Errorf("SIPPort = %q, want 5060", cfg.SIPPort)
	}
	if cfg.HTTPAddr != ":8080" {
		t.Errorf("HTTPAddr = %q, want :8080", cfg.HTTPAddr)
	}
	if cfg.RecordingDir != "/tmp/recordings" {
		t.Errorf("RecordingDir = %q, want /tmp/recordings", cfg.RecordingDir)
	}
	if cfg.LogLevel != "info" {
		t.Errorf("LogLevel = %q, want info", cfg.LogLevel)
	}
	if cfg.RTPPortMin != 10000 {
		t.Errorf("RTPPortMin = %d, want 10000", cfg.RTPPortMin)
	}
	if cfg.SIPSDPStrictMLineAnswer {
		t.Error("SIPSDPStrictMLineAnswer = true, want false by default")
	}
	if cfg.RTPPortMax != 20000 {
		t.Errorf("RTPPortMax = %d, want 20000", cfg.RTPPortMax)
	}
	if cfg.TTSCacheDir != "/tmp/tts_cache" {
		t.Errorf("TTSCacheDir = %q, want /tmp/tts_cache", cfg.TTSCacheDir)
	}
	if cfg.AzureSpeechRegion != "eastus" {
		t.Errorf("AzureSpeechRegion = %q, want eastus", cfg.AzureSpeechRegion)
	}
	if cfg.AzureSpeechKey != "" {
		t.Errorf("AzureSpeechKey = %q, want empty", cfg.AzureSpeechKey)
	}
	if cfg.SpeechmaticsURL != "wss://eu2.rt.speechmatics.com/v2" {
		t.Errorf("SpeechmaticsURL = %q, want wss://eu2.rt.speechmatics.com/v2", cfg.SpeechmaticsURL)
	}
	if cfg.SpeechmaticsAPIKey != "" {
		t.Errorf("SpeechmaticsAPIKey = %q, want empty", cfg.SpeechmaticsAPIKey)
	}
	if cfg.DefaultSampleRate != 16000 {
		t.Errorf("DefaultSampleRate = %d, want 16000", cfg.DefaultSampleRate)
	}
	if cfg.SIPInboundRegisterDefault != "reject" {
		t.Errorf("SIPInboundRegisterDefault = %q, want reject (fail-closed default)", cfg.SIPInboundRegisterDefault)
	}
	if cfg.MoQEnabled {
		t.Error("MoQEnabled should default to false")
	}
	if cfg.MoQListenAddr != ":8443" {
		t.Errorf("MoQListenAddr = %q, want :8443", cfg.MoQListenAddr)
	}
	if cfg.MoQTLSCertFile != "" {
		t.Errorf("MoQTLSCertFile = %q, want empty", cfg.MoQTLSCertFile)
	}
	if cfg.MoQTLSKeyFile != "" {
		t.Errorf("MoQTLSKeyFile = %q, want empty", cfg.MoQTLSKeyFile)
	}
	if cfg.MoQOpusBitrate != 24000 {
		t.Errorf("MoQOpusBitrate = %d, want 24000", cfg.MoQOpusBitrate)
	}
	if cfg.AMRWBMode != 2 {
		t.Errorf("AMRWBMode = %d, want 2", cfg.AMRWBMode)
	}
	if !cfg.AMRWBOctetAligned {
		t.Error("AMRWBOctetAligned should default to true")
	}
	wantCodecs := []codec.CodecType{codec.CodecPCMU, codec.CodecPCMA}
	if len(cfg.Codecs) != len(wantCodecs) {
		t.Fatalf("Codecs = %v, want %v", cfg.Codecs, wantCodecs)
	}
	for i, c := range wantCodecs {
		if cfg.Codecs[i] != c {
			t.Errorf("Codecs[%d] = %s, want %s", i, cfg.Codecs[i], c)
		}
	}
}

func TestLoad_SIPCodecs(t *testing.T) {
	cases := []struct {
		name string
		env  string
		want []codec.CodecType
	}{
		{
			name: "single codec",
			env:  "opus",
			want: []codec.CodecType{codec.CodecOpus},
		},
		{
			name: "preference order preserved",
			env:  "opus,G722,PCMU,PCMA",
			want: []codec.CodecType{codec.CodecOpus, codec.CodecG722, codec.CodecPCMU, codec.CodecPCMA},
		},
		{
			name: "whitespace trimmed, unknowns dropped, dupes deduped",
			env:  " PCMU , garbage, PCMU , AMR-NB ",
			want: []codec.CodecType{codec.CodecPCMU, codec.CodecAMRNB},
		},
		{
			name: "AMR aliases resolve",
			env:  "AMR-WB,AMR",
			want: []codec.CodecType{codec.CodecAMRWB, codec.CodecAMRNB},
		},
		{
			name: "all unknown falls back to default (PCMU,PCMA)",
			env:  "foo,bar",
			want: []codec.CodecType{codec.CodecPCMU, codec.CodecPCMA},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("SIP_CODECS", tc.env)
			got := Load().Codecs
			if len(got) != len(tc.want) {
				t.Fatalf("Codecs = %v, want %v", got, tc.want)
			}
			for i, c := range tc.want {
				if got[i] != c {
					t.Errorf("Codecs[%d] = %s, want %s", i, got[i], c)
				}
			}
		})
	}
}

func TestLoad_AMRWB(t *testing.T) {
	t.Setenv("AMRWB_MODE", "2")
	t.Setenv("AMRWB_OCTET_ALIGNED", "false")
	cfg := Load()
	if cfg.AMRWBMode != 2 {
		t.Errorf("AMRWBMode = %d, want 2", cfg.AMRWBMode)
	}
	if cfg.AMRWBOctetAligned {
		t.Error("AMRWBOctetAligned = true, want false")
	}

	// Out-of-range modes clamp to the valid 0..8 range.
	t.Setenv("AMRWB_MODE", "42")
	if got := Load().AMRWBMode; got != 8 {
		t.Errorf("AMRWBMode(42) = %d, want clamped 8", got)
	}
	t.Setenv("AMRWB_MODE", "-3")
	if got := Load().AMRWBMode; got != 0 {
		t.Errorf("AMRWBMode(-3) = %d, want clamped 0", got)
	}
}

func TestLoad_Voxlock(t *testing.T) {
	for _, key := range []string{"VOXLOCK_MODEL", "VOXLOCK_INT8", "VOXLOCK_FRAME_MS", "VOXLOCK_GPU", "VOXLOCK_GPU_DEVICE", "VOXLOCK_GPU_MAX_CALLS", "VOXLOCK_PLAYOUT_MS"} {
		t.Setenv(key, "")
	}
	cfg := Load()
	if cfg.VoxlockModel != "" || !cfg.VoxlockInt8 || cfg.VoxlockFrameMs != 16 || !cfg.VoxlockGPU || cfg.VoxlockGPUDevice != 0 || cfg.VoxlockGPUMaxCalls != 64 || cfg.VoxlockPlayoutMs != 80 {
		t.Errorf("defaults: model %q int8 %v frame %d gpu %v device %d calls %d playout %d", cfg.VoxlockModel, cfg.VoxlockInt8,
			cfg.VoxlockFrameMs, cfg.VoxlockGPU, cfg.VoxlockGPUDevice, cfg.VoxlockGPUMaxCalls, cfg.VoxlockPlayoutMs)
	}
	t.Setenv("VOXLOCK_MODEL", "/models/voxlock.bin")
	t.Setenv("VOXLOCK_INT8", "false")
	t.Setenv("VOXLOCK_FRAME_MS", "40")
	t.Setenv("VOXLOCK_GPU", "OFF")
	t.Setenv("VOXLOCK_GPU_DEVICE", "1")
	t.Setenv("VOXLOCK_GPU_MAX_CALLS", "128")
	t.Setenv("VOXLOCK_PLAYOUT_MS", "0")
	cfg = Load()
	if cfg.VoxlockModel != "/models/voxlock.bin" || cfg.VoxlockInt8 || cfg.VoxlockFrameMs != 40 || cfg.VoxlockGPU || cfg.VoxlockGPUDevice != 1 || cfg.VoxlockGPUMaxCalls != 128 || cfg.VoxlockPlayoutMs != 0 {
		t.Errorf("overrides not applied: %+v", cfg)
	}
}

func TestLoad_EnvOverrides(t *testing.T) {
	t.Setenv("INSTANCE_ID", "test-123")
	t.Setenv("SIP_BIND_IP", "10.0.0.1")
	t.Setenv("SIP_LISTEN_IP", "0.0.0.0")
	t.Setenv("SIP_PORT", "5080")
	t.Setenv("SIP_HOST", "sip.example.com")
	t.Setenv("HTTP_ADDR", ":9090")
	t.Setenv("LOG_LEVEL", "debug")
	t.Setenv("WEBHOOK_URL", "https://example.com/hook")
	t.Setenv("WEBHOOK_SECRET", "s3cret")
	t.Setenv("RTP_PORT_MIN", "30000")
	t.Setenv("RTP_PORT_MAX", "40000")
	t.Setenv("AZURE_SPEECH_KEY", "az-key-123")
	t.Setenv("AZURE_SPEECH_REGION", "westeurope")
	t.Setenv("SPEECHMATICS_API_KEY", "sm-key-123")
	t.Setenv("SPEECHMATICS_URL", "ws://asr.internal:9000/v2")
	t.Setenv("DEFAULT_SAMPLE_RATE", "48000")
	t.Setenv("SIP_OUTBOUND_PROXY", "sip:edge.example.com:5060;transport=tcp")

	cfg := Load()

	if cfg.SIPOutboundProxy != "sip:edge.example.com:5060;transport=tcp" {
		t.Errorf("SIPOutboundProxy = %q, want the configured proxy", cfg.SIPOutboundProxy)
	}
	if cfg.InstanceID != "test-123" {
		t.Errorf("InstanceID = %q, want test-123", cfg.InstanceID)
	}
	if cfg.SIPBindIP != "10.0.0.1" {
		t.Errorf("SIPBindIP = %q, want 10.0.0.1", cfg.SIPBindIP)
	}
	if cfg.SIPListenIP != "0.0.0.0" {
		t.Errorf("SIPListenIP = %q, want 0.0.0.0", cfg.SIPListenIP)
	}
	if cfg.SIPPort != "5080" {
		t.Errorf("SIPPort = %q, want 5080", cfg.SIPPort)
	}
	if cfg.SIPHost != "sip.example.com" {
		t.Errorf("SIPHost = %q, want sip.example.com", cfg.SIPHost)
	}
	if cfg.HTTPAddr != ":9090" {
		t.Errorf("HTTPAddr = %q, want :9090", cfg.HTTPAddr)
	}
	if cfg.LogLevel != "debug" {
		t.Errorf("LogLevel = %q, want debug", cfg.LogLevel)
	}
	if cfg.WebhookURL != "https://example.com/hook" {
		t.Errorf("WebhookURL = %q, want https://example.com/hook", cfg.WebhookURL)
	}
	if cfg.WebhookSecret != "s3cret" {
		t.Errorf("WebhookSecret = %q, want s3cret", cfg.WebhookSecret)
	}
	if cfg.RTPPortMin != 30000 {
		t.Errorf("RTPPortMin = %d, want 30000", cfg.RTPPortMin)
	}
	if cfg.RTPPortMax != 40000 {
		t.Errorf("RTPPortMax = %d, want 40000", cfg.RTPPortMax)
	}
	if cfg.AzureSpeechKey != "az-key-123" {
		t.Errorf("AzureSpeechKey = %q, want az-key-123", cfg.AzureSpeechKey)
	}
	if cfg.AzureSpeechRegion != "westeurope" {
		t.Errorf("AzureSpeechRegion = %q, want westeurope", cfg.AzureSpeechRegion)
	}
	if cfg.SpeechmaticsAPIKey != "sm-key-123" {
		t.Errorf("SpeechmaticsAPIKey = %q, want sm-key-123", cfg.SpeechmaticsAPIKey)
	}
	// A self-hosted realtime container is reachable through the same knob as
	// the SaaS regions.
	if cfg.SpeechmaticsURL != "ws://asr.internal:9000/v2" {
		t.Errorf("SpeechmaticsURL = %q, want ws://asr.internal:9000/v2", cfg.SpeechmaticsURL)
	}
	if cfg.DefaultSampleRate != 48000 {
		t.Errorf("DefaultSampleRate = %d, want 48000", cfg.DefaultSampleRate)
	}
}

func TestLoad_MoQOverrides(t *testing.T) {
	t.Setenv("MOQ_ENABLED", "true")
	t.Setenv("MOQ_LISTEN_ADDR", ":9443")
	t.Setenv("MOQ_TLS_CERT_FILE", "/etc/voiceblender/cert.pem")
	t.Setenv("MOQ_TLS_KEY_FILE", "/etc/voiceblender/key.pem")
	t.Setenv("MOQ_OPUS_BITRATE", "32000")

	cfg := Load()

	if !cfg.MoQEnabled {
		t.Error("MoQEnabled should be true")
	}
	if cfg.MoQListenAddr != ":9443" {
		t.Errorf("MoQListenAddr = %q, want :9443", cfg.MoQListenAddr)
	}
	if cfg.MoQTLSCertFile != "/etc/voiceblender/cert.pem" {
		t.Errorf("MoQTLSCertFile = %q, want /etc/voiceblender/cert.pem", cfg.MoQTLSCertFile)
	}
	if cfg.MoQTLSKeyFile != "/etc/voiceblender/key.pem" {
		t.Errorf("MoQTLSKeyFile = %q, want /etc/voiceblender/key.pem", cfg.MoQTLSKeyFile)
	}
	if cfg.MoQOpusBitrate != 32000 {
		t.Errorf("MoQOpusBitrate = %d, want 32000", cfg.MoQOpusBitrate)
	}
}

func TestLoad_DefaultSampleRate_Invalid(t *testing.T) {
	t.Setenv("DEFAULT_SAMPLE_RATE", "44100")
	cfg := Load()
	if cfg.DefaultSampleRate != 16000 {
		t.Errorf("DefaultSampleRate = %d, want 16000 (fallback for invalid value)", cfg.DefaultSampleRate)
	}
}

func TestLoad_BooleanFields(t *testing.T) {
	t.Setenv("TTS_CACHE_ENABLED", "true")
	t.Setenv("TTS_CACHE_INCLUDE_API_KEY", "true")
	t.Setenv("SIP_USE_SOURCE_SOCKET", "true")
	t.Setenv("S3_ALLOW_INSECURE_ENDPOINT", "true")

	cfg := Load()

	if !cfg.TTSCacheEnabled {
		t.Error("TTSCacheEnabled should be true")
	}
	if !cfg.TTSCacheIncludeAPIKey {
		t.Error("TTSCacheIncludeAPIKey should be true")
	}
	if !cfg.SIPUseSourceSocket {
		t.Error("SIPUseSourceSocket should be true")
	}
	if !cfg.S3AllowInsecureEndpoint {
		t.Error("S3AllowInsecureEndpoint should be true")
	}
}

func TestLoad_BooleanFields_False(t *testing.T) {
	t.Setenv("TTS_CACHE_ENABLED", "false")
	t.Setenv("TTS_CACHE_INCLUDE_API_KEY", "")
	t.Setenv("SIP_USE_SOURCE_SOCKET", "")
	t.Setenv("S3_ALLOW_INSECURE_ENDPOINT", "")

	cfg := Load()

	if cfg.TTSCacheEnabled {
		t.Error("TTSCacheEnabled should be false")
	}
	if cfg.TTSCacheIncludeAPIKey {
		t.Error("TTSCacheIncludeAPIKey should be false")
	}
	if cfg.SIPUseSourceSocket {
		t.Error("SIPUseSourceSocket should be false")
	}
	if cfg.S3AllowInsecureEndpoint {
		t.Error("S3AllowInsecureEndpoint should be false")
	}
}

func TestLoad_S3PreflightTimeouts(t *testing.T) {
	for _, key := range []string{"S3_PREFLIGHT_TIMEOUT", "S3_REQUEST_PREFLIGHT_TIMEOUT"} {
		t.Setenv(key, "")
	}

	cfg := Load()
	if cfg.S3PreflightTimeout != 10*time.Second {
		t.Errorf("S3PreflightTimeout = %v, want 10s", cfg.S3PreflightTimeout)
	}
	// Deliberately shorter than the startup budget: this one runs inside
	// record-start, on the VSI connection's command loop.
	if cfg.S3RequestPreflightTimeout != 2*time.Second {
		t.Errorf("S3RequestPreflightTimeout = %v, want 2s", cfg.S3RequestPreflightTimeout)
	}

	t.Setenv("S3_PREFLIGHT_TIMEOUT", "30s")
	t.Setenv("S3_REQUEST_PREFLIGHT_TIMEOUT", "0s")

	cfg = Load()
	if cfg.S3PreflightTimeout != 30*time.Second {
		t.Errorf("S3PreflightTimeout = %v, want 30s", cfg.S3PreflightTimeout)
	}
	// 0 is the documented way to switch the probe off entirely.
	if cfg.S3RequestPreflightTimeout != 0 {
		t.Errorf("S3RequestPreflightTimeout = %v, want 0", cfg.S3RequestPreflightTimeout)
	}
}

func TestLoad_WebRTCICETimeouts(t *testing.T) {
	tests := []struct {
		name             string
		disconnected     string
		failed           string
		wantDisconnected time.Duration
		wantFailed       time.Duration
	}{
		{"defaults", "", "", 5 * time.Second, 25 * time.Second},
		{"overridden", "2s", "500ms", 2 * time.Second, 500 * time.Millisecond},
		{"unparseable falls back", "soon", "x", 5 * time.Second, 25 * time.Second},
		{"non-positive falls back", "0s", "-3s", 5 * time.Second, 25 * time.Second},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Setenv("WEBRTC_ICE_DISCONNECTED_TIMEOUT", tt.disconnected)
			t.Setenv("WEBRTC_ICE_FAILED_TIMEOUT", tt.failed)

			cfg := Load()

			if cfg.ICEDisconnectedTimeout != tt.wantDisconnected {
				t.Errorf("ICEDisconnectedTimeout = %v, want %v", cfg.ICEDisconnectedTimeout, tt.wantDisconnected)
			}
			if cfg.ICEFailedTimeout != tt.wantFailed {
				t.Errorf("ICEFailedTimeout = %v, want %v", cfg.ICEFailedTimeout, tt.wantFailed)
			}
		})
	}
}

func TestLoad_ICEServers(t *testing.T) {
	t.Setenv("ICE_SERVERS", "stun:stun1.example.com,stun:stun2.example.com")

	cfg := Load()

	if len(cfg.ICEServers) != 2 {
		t.Fatalf("ICEServers len = %d, want 2", len(cfg.ICEServers))
	}
	if cfg.ICEServers[0] != "stun:stun1.example.com" {
		t.Errorf("ICEServers[0] = %q, want stun:stun1.example.com", cfg.ICEServers[0])
	}
	if cfg.ICEServers[1] != "stun:stun2.example.com" {
		t.Errorf("ICEServers[1] = %q, want stun:stun2.example.com", cfg.ICEServers[1])
	}
}

func TestLoad_ICEServers_Empty(t *testing.T) {
	t.Setenv("ICE_SERVERS", "")

	cfg := Load()

	// When ICE_SERVERS is empty, the default STUN server is used.
	if len(cfg.ICEServers) != 1 || cfg.ICEServers[0] != "stun:stun.l.google.com:19302" {
		t.Errorf("ICEServers = %v, want [stun:stun.l.google.com:19302]", cfg.ICEServers)
	}
}

func TestEnvInt_Valid(t *testing.T) {
	if got := envInt("NONEXISTENT_TEST_VAR_12345", 42); got != 42 {
		t.Errorf("envInt default = %d, want 42", got)
	}
}

func TestEnvInt_InvalidFallsBack(t *testing.T) {
	t.Setenv("TEST_ENV_INT", "notanumber")
	if got := envInt("TEST_ENV_INT", 99); got != 99 {
		t.Errorf("envInt invalid = %d, want 99", got)
	}
}

func TestEnvOr_Default(t *testing.T) {
	if got := envOr("NONEXISTENT_TEST_VAR_12345", "default"); got != "default" {
		t.Errorf("envOr default = %q, want default", got)
	}
}

func TestEnvOr_Override(t *testing.T) {
	t.Setenv("TEST_ENV_OR", "override")
	if got := envOr("TEST_ENV_OR", "default"); got != "override" {
		t.Errorf("envOr = %q, want override", got)
	}
}

func TestLoad_SIPTLSTrust(t *testing.T) {
	for _, key := range []string{"SIP_TLS_CA_FILE", "SIP_TLS_INSECURE_SKIP_VERIFY"} {
		t.Setenv(key, "")
	}
	cfg := Load()
	if cfg.SIPTLSCAFile != "" || cfg.SIPTLSInsecure {
		t.Errorf("defaults must verify peers fully, got %+v", cfg)
	}

	t.Setenv("SIP_TLS_CA_FILE", "/etc/voiceblender/ca.pem")
	t.Setenv("SIP_TLS_INSECURE_SKIP_VERIFY", "true")
	cfg = Load()
	if cfg.SIPTLSCAFile != "/etc/voiceblender/ca.pem" {
		t.Errorf("SIPTLSCAFile = %q", cfg.SIPTLSCAFile)
	}
	if !cfg.SIPTLSInsecure {
		t.Error("SIPTLSInsecure = false, want true")
	}
}

func TestLoad_CustomDataMaxBytes(t *testing.T) {
	cfg := Load()
	if cfg.CustomDataMaxBytes != 1024 {
		t.Errorf("default CustomDataMaxBytes = %d, want 1024", cfg.CustomDataMaxBytes)
	}

	t.Setenv("CUSTOM_DATA_MAX_BYTES", "8192")
	if cfg := Load(); cfg.CustomDataMaxBytes != 8192 {
		t.Errorf("CustomDataMaxBytes = %d, want 8192", cfg.CustomDataMaxBytes)
	}

	// 0 disables the cap.
	t.Setenv("CUSTOM_DATA_MAX_BYTES", "0")
	if cfg := Load(); cfg.CustomDataMaxBytes != 0 {
		t.Errorf("CustomDataMaxBytes = %d, want 0", cfg.CustomDataMaxBytes)
	}
}

func TestLoad_SIPLocalNets(t *testing.T) {
	if cfg := Load(); cfg.SIPLocalNets != "" {
		t.Errorf("default SIPLocalNets = %q, want empty", cfg.SIPLocalNets)
	}
	t.Setenv("SIP_LOCAL_NETS", "10.0.0.0/8,192.168.0.0/16")
	if cfg := Load(); cfg.SIPLocalNets != "10.0.0.0/8,192.168.0.0/16" {
		t.Errorf("SIPLocalNets = %q, want 10.0.0.0/8,192.168.0.0/16", cfg.SIPLocalNets)
	}
}

func TestLoad_SIPAllowedIPs(t *testing.T) {
	if cfg := Load(); cfg.SIPAllowedIPs != "" {
		t.Errorf("default SIPAllowedIPs = %q, want empty", cfg.SIPAllowedIPs)
	}
	t.Setenv("SIP_ALLOWED_IPS", "203.0.113.0/24,2001:db8::1")
	if cfg := Load(); cfg.SIPAllowedIPs != "203.0.113.0/24,2001:db8::1" {
		t.Errorf("SIPAllowedIPs = %q, want 203.0.113.0/24,2001:db8::1", cfg.SIPAllowedIPs)
	}
}

func TestLoad_SIPInboundRingTimeoutSeconds(t *testing.T) {
	t.Setenv("SIP_INBOUND_RING_TIMEOUT_SECONDS", "")
	if got := Load().SIPInboundRingTimeoutSeconds; got != 180 {
		t.Errorf("SIPInboundRingTimeoutSeconds = %d, want 180 by default", got)
	}
	t.Setenv("SIP_INBOUND_RING_TIMEOUT_SECONDS", "0")
	if got := Load().SIPInboundRingTimeoutSeconds; got != 0 {
		t.Errorf("SIPInboundRingTimeoutSeconds = %d, want 0 (unbounded)", got)
	}
	t.Setenv("SIP_INBOUND_RING_TIMEOUT_SECONDS", "45")
	if got := Load().SIPInboundRingTimeoutSeconds; got != 45 {
		t.Errorf("SIPInboundRingTimeoutSeconds = %d, want 45", got)
	}
}

func TestLoad_VendorDataHandling(t *testing.T) {
	for _, key := range []string{"DEEPGRAM_BASE_URL", "DEEPGRAM_MIP_OPT_OUT", "ELEVENLABS_BASE_URL", "ELEVENLABS_ENABLE_LOGGING", "VAPI_BASE_URL"} {
		t.Setenv(key, "")
	}
	cfg := Load()
	if cfg.Deepgram.BaseURL != "https://api.deepgram.com" || cfg.Deepgram.MIPOptOut {
		t.Errorf("Deepgram defaults = %+v", cfg.Deepgram)
	}
	if cfg.ElevenLabs.BaseURL != "https://api.elevenlabs.io" || cfg.ElevenLabs.DisableLogging {
		t.Errorf("ElevenLabs defaults = %+v", cfg.ElevenLabs)
	}
	if cfg.VAPI.BaseURL != "https://api.vapi.ai" {
		t.Errorf("VAPI defaults = %+v", cfg.VAPI)
	}

	t.Setenv("DEEPGRAM_BASE_URL", "https://api.eu.deepgram.com")
	t.Setenv("DEEPGRAM_MIP_OPT_OUT", "true")
	t.Setenv("ELEVENLABS_BASE_URL", "https://api.eu.residency.elevenlabs.io")
	t.Setenv("ELEVENLABS_ENABLE_LOGGING", "false")
	t.Setenv("VAPI_BASE_URL", "http://vapi-proxy:9000")
	cfg = Load()
	if cfg.Deepgram.BaseURL != "https://api.eu.deepgram.com" || !cfg.Deepgram.MIPOptOut {
		t.Errorf("Deepgram overrides = %+v", cfg.Deepgram)
	}
	if cfg.ElevenLabs.BaseURL != "https://api.eu.residency.elevenlabs.io" || !cfg.ElevenLabs.DisableLogging {
		t.Errorf("ElevenLabs overrides = %+v", cfg.ElevenLabs)
	}
	if cfg.VAPI.BaseURL != "http://vapi-proxy:9000" {
		t.Errorf("VAPI overrides = %+v", cfg.VAPI)
	}
}

func TestLoad_SIPSRTP(t *testing.T) {
	t.Setenv("SIP_SRTP", "")
	if cfg := Load(); cfg.SIPSRTP != "optional" {
		t.Errorf("default SIPSRTP = %q, want optional", cfg.SIPSRTP)
	}
	t.Setenv("SIP_SRTP", "required")
	if cfg := Load(); cfg.SIPSRTP != "required" {
		t.Errorf("SIPSRTP = %q, want required", cfg.SIPSRTP)
	}
}

func TestLoad_SIPRTCP(t *testing.T) {
	t.Setenv("SIP_RTCP", "")
	if cfg := Load(); !cfg.SIPRTCP {
		t.Error("RTCP must be on by default")
	}
	t.Setenv("SIP_RTCP", "false")
	if cfg := Load(); cfg.SIPRTCP {
		t.Error("SIP_RTCP=false left RTCP on")
	}
}

func TestLoad_ShutdownAndDrain(t *testing.T) {
	for _, k := range []string{"SHUTDOWN_TIMEOUT_SECONDS", "DRAIN_TIMEOUT_SECONDS", "DRAIN_EMPTY_GRACE_SECONDS", "DRAIN_RETRY_AFTER_SECONDS"} {
		t.Setenv(k, "")
	}
	cfg := Load()
	if cfg.ShutdownTimeoutSeconds != 8 || cfg.DrainTimeoutSeconds != 0 || cfg.DrainEmptyGraceSeconds != 5 || cfg.DrainRetryAfterSeconds != 60 {
		t.Errorf("defaults = %d/%d/%d/%d, want 8/0/5/60", cfg.ShutdownTimeoutSeconds, cfg.DrainTimeoutSeconds, cfg.DrainEmptyGraceSeconds, cfg.DrainRetryAfterSeconds)
	}
	t.Setenv("SHUTDOWN_TIMEOUT_SECONDS", "30")
	t.Setenv("DRAIN_TIMEOUT_SECONDS", "600")
	t.Setenv("DRAIN_EMPTY_GRACE_SECONDS", "0")
	t.Setenv("DRAIN_RETRY_AFTER_SECONDS", "120")
	cfg = Load()
	if cfg.ShutdownTimeoutSeconds != 30 || cfg.DrainTimeoutSeconds != 600 || cfg.DrainEmptyGraceSeconds != 0 || cfg.DrainRetryAfterSeconds != 120 {
		t.Errorf("set = %d/%d/%d/%d", cfg.ShutdownTimeoutSeconds, cfg.DrainTimeoutSeconds, cfg.DrainEmptyGraceSeconds, cfg.DrainRetryAfterSeconds)
	}
	t.Setenv("SHUTDOWN_TIMEOUT_SECONDS", "0")
	t.Setenv("DRAIN_TIMEOUT_SECONDS", "-5")
	cfg = Load()
	if cfg.ShutdownTimeoutSeconds != 1 || cfg.DrainTimeoutSeconds != 0 {
		t.Errorf("clamped = %d/%d, want 1/0", cfg.ShutdownTimeoutSeconds, cfg.DrainTimeoutSeconds)
	}
}
