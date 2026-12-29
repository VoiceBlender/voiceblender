//go:build integration

package integration

import (
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/VoiceBlender/voiceblender/internal/config"
)

const fileNotAllowed = "audio file not found or not allowed"

func startFilePlay(t *testing.T, playURL, fileURL string) (status int, playbackID, errMsg string) {
	t.Helper()
	resp := httpPost(t, playURL, map[string]interface{}{"url": fileURL, "mime_type": "audio/wav"})
	var body struct {
		PlaybackID string `json:"playback_id"`
		Error      string `json:"error"`
	}
	decodeJSON(t, resp, &body)
	return resp.StatusCode, body.PlaybackID, body.Error
}

// TestPlaybackFile plays a file:// URL on a leg and in a room, and checks that
// every refused path gets the same 400.
func TestPlaybackFile(t *testing.T) {
	base := t.TempDir()
	dir := filepath.Join(base, "prompts")
	prompt := filepath.Join(dir, "prompt.wav")
	secret := filepath.Join(base, "secret.wav")
	if err := os.Mkdir(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	for _, f := range []string{prompt, secret} {
		if err := os.WriteFile(f, wavOneSecond8k(), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	for link, target := range map[string]string{"escape.wav": secret, "dangling.wav": filepath.Join(base, "nope")} {
		if err := os.Symlink(target, filepath.Join(dir, link)); err != nil {
			t.Fatal(err)
		}
	}

	instA := newTestInstanceWithOpts(t, "pbfile-a", func(c *config.Config) { c.PlaybackFileDir = dir })
	instB := newTestInstance(t, "pbfile-b")
	outID, inID := establishCall(t, instA, instB)
	conn := dialVSI(t, instA)
	defer conn.Close()

	legPlay := fmt.Sprintf("%s/v1/legs/%s/play", instA.baseURL(), outID)
	roomPlay := instA.baseURL() + "/v1/rooms/pbfile-room/play"

	check := func(t *testing.T, playURL string) {
		status, id, msg := startFilePlay(t, playURL, "file://"+prompt)
		if status != http.StatusOK {
			t.Fatalf("play: status %d, error %q", status, msg)
		}
		fin := awaitPlaybackFinished(t, conn, id, 15*time.Second)
		if fin.Reason != "completed" || fin.PlayedMs < 950 || fin.PlayedMs > 1050 {
			t.Errorf("finished with reason=%q played_ms=%d, want completed, ~1000", fin.Reason, fin.PlayedMs)
		}
		if _, err := os.Stat(prompt); err != nil {
			t.Errorf("prompt removed after playback: %v", err)
		}
		for name, path := range map[string]string{
			"outside":          secret,
			"outside, missing": filepath.Join(base, "nope"),
			"dot-dot":          dir + "/../secret.wav",
			"escaping link":    filepath.Join(dir, "escape.wav"),
			"dangling link":    filepath.Join(dir, "dangling.wav"),
			"missing":          filepath.Join(dir, "missing.wav"),
			"folder":           dir,
		} {
			status, _, msg := startFilePlay(t, playURL, "file://"+path)
			if status != http.StatusBadRequest || msg != fileNotAllowed {
				t.Errorf("%s: got %d %q, want 400 %q", name, status, msg, fileNotAllowed)
			}
		}
	}

	t.Run("leg", func(t *testing.T) { check(t, legPlay) })

	resp := httpPost(t, instA.baseURL()+"/v1/rooms", map[string]interface{}{"id": "pbfile-room"})
	resp.Body.Close()
	resp = httpPost(t, instA.baseURL()+"/v1/rooms/pbfile-room/legs", map[string]interface{}{"leg_id": outID})
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("add leg to room: status %d", resp.StatusCode)
	}
	t.Run("room", func(t *testing.T) { check(t, roomPlay) })

	t.Run("disabled", func(t *testing.T) {
		status, _, msg := startFilePlay(t, fmt.Sprintf("%s/v1/legs/%s/play", instB.baseURL(), inID), "file://"+prompt)
		if status != http.StatusBadRequest || msg == "" || msg == fileNotAllowed {
			t.Errorf("got %d %q, want 400 saying file playback is disabled", status, msg)
		}
	})
}
