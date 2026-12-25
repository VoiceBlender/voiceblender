//go:build integration

package integration

import (
	"encoding/binary"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/VoiceBlender/voiceblender/internal/config"
	"github.com/VoiceBlender/voiceblender/internal/events"
	"github.com/VoiceBlender/voiceblender/internal/providercfg"
)

// silentWAV is one second of 16kHz mono PCM16 in a WAV whose sizes are left
// open, which is how a streamed response arrives.
func silentWAV() []byte {
	b := []byte("RIFF\xff\xff\xff\xffWAVEfmt ")
	b = binary.LittleEndian.AppendUint32(b, 16)
	b = binary.LittleEndian.AppendUint16(b, 1) // PCM
	b = binary.LittleEndian.AppendUint16(b, 1) // mono
	b = binary.LittleEndian.AppendUint32(b, 16000)
	b = binary.LittleEndian.AppendUint32(b, 32000)
	b = binary.LittleEndian.AppendUint16(b, 2)
	b = binary.LittleEndian.AppendUint16(b, 16)
	b = append(b, "data\xff\xff\xff\xff"...)
	return append(b, onesecPCM()...)
}

func TestTTSTelnyx_PlaysOnLeg(t *testing.T) {
	got := make(chan map[string]string, 1)
	telnyx := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body := map[string]string{"path": r.URL.Path, "auth": r.Header.Get("Authorization")}
		_ = json.NewDecoder(r.Body).Decode(&body)
		got <- body
		w.Header().Set("Content-Type", "audio/wav")
		_, _ = w.Write(silentWAV())
	}))
	defer telnyx.Close()

	instA := newTestInstanceWithOpts(t, "tx-a", func(c *config.Config) {
		c.TelnyxAPIKey = "telnyx-test-key"
		c.Telnyx = providercfg.Telnyx{BaseURL: telnyx.URL}
	})
	instB := newTestInstance(t, "tx-b")
	outID, _ := establishCall(t, instA, instB)

	resp := httpPost(t, fmt.Sprintf("%s/v1/legs/%s/tts", instA.baseURL(), outID), map[string]interface{}{
		"text": "hello", "voice": "Telnyx.Bayan.Amanda", "provider": "telnyx",
	})
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("leg_tts: status %d", resp.StatusCode)
	}
	var started struct {
		TTSID string `json:"tts_id"`
	}
	decodeJSON(t, resp, &started)

	instA.collector.waitForMatch(t, events.TTSFinished, func(e events.Event) bool {
		d, ok := e.Data.(*events.TTSFinishedData)
		return ok && d.TTSID == started.TTSID && d.PlayedMs >= 900
	}, 5*time.Second)

	body := <-got
	for key, want := range map[string]string{
		"path":  "/v2/text-to-speech/speech",
		"auth":  "Bearer telnyx-test-key",
		"text":  "hello",
		"voice": "Telnyx.Bayan.Amanda",
	} {
		if body[key] != want {
			t.Errorf("%s = %q, want %q", key, body[key], want)
		}
	}
}
