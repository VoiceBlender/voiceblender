package tts

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"mime"
	"net/http"

	"github.com/VoiceBlender/voiceblender/internal/providercfg"
)

const telnyxDefaultVoice = "Telnyx.KokoroTTS.af_heart"

// Telnyx implements Provider using the Telnyx TTS REST API.
type Telnyx struct {
	apiKey string
	cfg    providercfg.Telnyx
	client *http.Client
	log    *slog.Logger
}

// NewTelnyx creates a Telnyx TTS provider.
func NewTelnyx(apiKey string, cfg providercfg.Telnyx, log *slog.Logger) *Telnyx {
	return &Telnyx{
		apiKey: apiKey,
		cfg:    cfg,
		client: &http.Client{},
		log:    log,
	}
}

func (t *Telnyx) Synthesize(ctx context.Context, text string, opts Options) (*Result, error) {
	apiKey := opts.APIKey
	if apiKey == "" {
		apiKey = t.apiKey
	}
	if apiKey == "" {
		return nil, fmt.Errorf("telnyx: no API key provided")
	}

	voice := opts.Voice
	if voice == "" {
		voice = telnyxDefaultVoice
	}

	body, err := json.Marshal(map[string]string{
		"text":  text,
		"voice": voice,
	})
	if err != nil {
		return nil, fmt.Errorf("marshal request: %w", err)
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, t.cfg.HTTPBase()+"/v2/text-to-speech/speech", bytes.NewReader(body))
	if err != nil {
		return nil, fmt.Errorf("create request: %w", err)
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+apiKey)

	t.log.Debug("telnyx synthesize", "voice", voice, "text_len", len(text))

	resp, err := t.client.Do(req)
	if err != nil {
		return nil, fmt.Errorf("telnyx request: %w", err)
	}

	if resp.StatusCode != http.StatusOK {
		defer resp.Body.Close()
		errBody, _ := io.ReadAll(io.LimitReader(resp.Body, 1024))
		return nil, fmt.Errorf("telnyx: status %d: %s", resp.StatusCode, string(errBody))
	}

	return &Result{
		Audio:    resp.Body,
		MimeType: telnyxMimeType(resp.Header.Get("Content-Type")),
	}, nil
}

// The container depends on the voice (MP3, WAV or headerless PCM). Headerless
// PCM is 24 kHz and its Content-Type carries no rate.
func telnyxMimeType(contentType string) string {
	mediaType, params, err := mime.ParseMediaType(contentType)
	if err == nil && mediaType == "audio/pcm" && params["rate"] == "" {
		return "audio/pcm;rate=24000"
	}
	return contentType
}
