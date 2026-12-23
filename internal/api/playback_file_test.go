package api

import (
	"errors"
	"net/http"
	"os"
	"path/filepath"
	"testing"

	"github.com/VoiceBlender/voiceblender/internal/config"
)

func TestCheckPlaybackURL(t *testing.T) {
	dir := t.TempDir()
	file := filepath.Join(dir, "unavailable.wav")
	if err := os.WriteFile(file, []byte("RIFF"), 0o644); err != nil {
		t.Fatal(err)
	}

	off := &Server{Config: config.Config{}}
	on := &Server{Config: config.Config{PlaybackFileDir: dir}}

	if err := off.checkPlaybackURL("https://example.com/a.wav"); err != nil {
		t.Errorf("http URL refused: %v", err)
	}
	if err := on.checkPlaybackURL("file://" + file); err != nil {
		t.Errorf("file inside PLAYBACK_FILE_DIR refused: %v", err)
	}
	for name, tc := range map[string]struct {
		s   *Server
		url string
	}{
		"setting unset":  {off, "file://" + file},
		"outside folder": {on, "file:///etc/passwd"},
		"missing file":   {on, "file://" + filepath.Join(dir, "nope.wav")},
	} {
		err := tc.s.checkPlaybackURL(tc.url)
		var ae *apiError
		if !errors.As(err, &ae) || ae.Code != http.StatusBadRequest {
			t.Errorf("%s: got %v, want 400", name, err)
		}
	}
}
