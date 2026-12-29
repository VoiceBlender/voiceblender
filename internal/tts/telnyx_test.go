package tts

import (
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/VoiceBlender/voiceblender/internal/providercfg"
)

func newTelnyxWithServer(t *testing.T, apiKey string, handler http.HandlerFunc) *Telnyx {
	t.Helper()
	srv := httptest.NewServer(handler)
	t.Cleanup(srv.Close)
	return NewTelnyx(apiKey, providercfg.Telnyx{BaseURL: srv.URL}, slog.Default())
}

func TestTelnyx_Synthesize(t *testing.T) {
	var gotPath, gotAuth, gotType string
	var gotBody map[string]string
	p := newTelnyxWithServer(t, "test-key", func(w http.ResponseWriter, r *http.Request) {
		gotPath = r.Method + " " + r.URL.Path
		gotAuth = r.Header.Get("Authorization")
		gotType = r.Header.Get("Content-Type")
		_ = json.NewDecoder(r.Body).Decode(&gotBody)
		w.Header().Set("Content-Type", "audio/wav")
		_, _ = w.Write([]byte("fake audio"))
	})

	res, err := p.Synthesize(context.Background(), "hello", Options{Voice: "Telnyx.Bayan.Amanda"})
	if err != nil {
		t.Fatalf("Synthesize: %v", err)
	}
	defer res.Audio.Close()

	if gotPath != "POST /v2/text-to-speech/speech" {
		t.Errorf("request = %q", gotPath)
	}
	if gotAuth != "Bearer test-key" {
		t.Errorf("Authorization = %q", gotAuth)
	}
	if gotType != "application/json" {
		t.Errorf("Content-Type = %q", gotType)
	}
	if gotBody["text"] != "hello" || gotBody["voice"] != "Telnyx.Bayan.Amanda" || len(gotBody) != 2 {
		t.Errorf("body = %v", gotBody)
	}
	if res.MimeType != "audio/wav" {
		t.Errorf("MimeType = %q, want the response Content-Type", res.MimeType)
	}
	data, _ := io.ReadAll(res.Audio)
	if string(data) != "fake audio" {
		t.Errorf("audio = %q", data)
	}
}

func TestTelnyx_DefaultVoiceAndPerRequestAPIKey(t *testing.T) {
	var gotAuth string
	var gotBody map[string]string
	p := newTelnyxWithServer(t, "server-key", func(w http.ResponseWriter, r *http.Request) {
		gotAuth = r.Header.Get("Authorization")
		_ = json.NewDecoder(r.Body).Decode(&gotBody)
		w.Header().Set("Content-Type", "audio/mpeg")
	})

	res, err := p.Synthesize(context.Background(), "hello", Options{APIKey: "request-key"})
	if err != nil {
		t.Fatalf("Synthesize: %v", err)
	}
	res.Audio.Close()

	if gotAuth != "Bearer request-key" {
		t.Errorf("Authorization = %q", gotAuth)
	}
	if gotBody["voice"] != telnyxDefaultVoice {
		t.Errorf("voice = %q, want %q", gotBody["voice"], telnyxDefaultVoice)
	}
}

func TestTelnyx_MimeType(t *testing.T) {
	for contentType, want := range map[string]string{
		"audio/pcm":                "audio/pcm;rate=24000",
		"audio/pcm; charset=utf-8": "audio/pcm;rate=24000",
		"audio/pcm;rate=8000":      "audio/pcm;rate=8000",
		"audio/mpeg":               "audio/mpeg",
		"audio/wav":                "audio/wav",
		"":                         "",
	} {
		p := newTelnyxWithServer(t, "test-key", func(w http.ResponseWriter, _ *http.Request) {
			w.Header()["Content-Type"] = []string{contentType}
		})

		res, err := p.Synthesize(context.Background(), "hello", Options{})
		if err != nil {
			t.Fatalf("Synthesize: %v", err)
		}
		res.Audio.Close()

		if res.MimeType != want {
			t.Errorf("Content-Type %q: MimeType = %q, want %q", contentType, res.MimeType, want)
		}
	}
}

func TestTelnyx_ErrorResponse(t *testing.T) {
	p := newTelnyxWithServer(t, "bad-key", func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusUnauthorized)
		_, _ = w.Write([]byte(`{"errors":[{"code":"10009","title":"Authentication failed"}]}`))
	})

	_, err := p.Synthesize(context.Background(), "hello", Options{})
	if err == nil {
		t.Fatal("expected an error")
	}
	if got := Categorize(err); got != CategoryPermanentAuth {
		t.Errorf("Categorize(%v) = %q, want %q", err, got, CategoryPermanentAuth)
	}
}

func TestTelnyx_NoAPIKey(t *testing.T) {
	p := NewTelnyx("", providercfg.Telnyx{}, slog.Default())
	if _, err := p.Synthesize(context.Background(), "hello", Options{}); err == nil {
		t.Fatal("expected an error")
	}
}
