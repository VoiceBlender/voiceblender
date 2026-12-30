package api

import (
	"errors"
	"log/slog"
	"net/http"
	"os"
	"path/filepath"
	"testing"

	"github.com/VoiceBlender/voiceblender/internal/config"
	"github.com/VoiceBlender/voiceblender/internal/playback"
)

func TestCheckPlaybackURL(t *testing.T) {
	dir := t.TempDir()
	file := filepath.Join(dir, "unavailable.wav")
	if err := os.WriteFile(file, []byte("RIFF"), 0o644); err != nil {
		t.Fatal(err)
	}

	off := &Server{Log: slog.Default(), Config: config.Config{}}
	on := &Server{Log: slog.Default(), Config: config.Config{PlaybackFileDir: dir}}

	if err := off.checkPlaybackURL("https://example.com/a.wav"); err != nil {
		t.Errorf("http URL refused: %v", err)
	}
	if err := on.checkPlaybackURL("file://" + file); err != nil {
		t.Errorf("file inside PLAYBACK_FILE_DIR refused: %v", err)
	}
	for name, tc := range map[string]struct {
		s    *Server
		url  string
		want error
	}{
		"setting unset":   {off, "file://" + file, playback.ErrFilePlaybackDisabled},
		"outside folder":  {on, "file:///etc/passwd", playback.ErrFileNotAllowed},
		"outside missing": {on, "file:///etc/nope-xyz", playback.ErrFileNotAllowed},
		"missing file":    {on, "file://" + filepath.Join(dir, "nope.wav"), playback.ErrFileNotAllowed},
	} {
		err := tc.s.checkPlaybackURL(tc.url)
		var ae *apiError
		if !errors.As(err, &ae) || ae.Code != http.StatusBadRequest || ae.Error() != tc.want.Error() {
			t.Errorf("%s: got %v, want 400 %q", name, err, tc.want)
		}
	}
}
