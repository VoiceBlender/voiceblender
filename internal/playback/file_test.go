package playback

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"os"
	"path/filepath"
	"testing"
)

func TestResolveFileURL(t *testing.T) {
	base := t.TempDir()
	dir := filepath.Join(base, "prompts")
	if err := os.MkdirAll(filepath.Join(dir, "fr"), 0o755); err != nil {
		t.Fatal(err)
	}
	inside := filepath.Join(dir, "unavailable.wav")
	nested := filepath.Join(dir, "fr", "occupe.wav")
	outside := filepath.Join(base, "secret.txt")
	for _, f := range []string{inside, nested, outside} {
		if err := os.WriteFile(f, []byte("x"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	// A link inside the folder that points out of it must not escape.
	if err := os.Symlink(outside, filepath.Join(dir, "escape.wav")); err != nil {
		t.Fatal(err)
	}
	realInside, _ := filepath.EvalSymlinks(inside)
	realNested, _ := filepath.EvalSymlinks(nested)

	ok := map[string]string{
		"file://" + inside:                         realInside,
		"file://localhost" + inside:                realInside,
		"FILE://" + nested:                         realNested,
		"file://" + dir + "/fr/../unavailable.wav": realInside,
	}
	for u, want := range ok {
		got, err := ResolveFileURL(u, dir)
		if err != nil || got != want {
			t.Errorf("ResolveFileURL(%q) = %q, %v; want %q", u, got, err, want)
		}
	}

	bad := map[string]error{
		"file://" + outside:                          ErrFileOutsideDir,
		"file://" + dir + "/../secret.txt":           ErrFileOutsideDir,
		"file://" + filepath.Join(dir, "escape.wav"): ErrFileOutsideDir,
		"file://" + dir:                              ErrFileOutsideDir,
		"file://" + dir + "/fr":                      nil, // a folder, not a file
		"file://" + dir + "/missing.wav":             nil,
		"file://evil.example" + inside:               nil,
		"file:relative.wav":                          nil,
	}
	for u, want := range bad {
		_, err := ResolveFileURL(u, dir)
		if err == nil {
			t.Errorf("ResolveFileURL(%q) accepted", u)
		} else if want != nil && !errors.Is(err, want) {
			t.Errorf("ResolveFileURL(%q) = %v; want %v", u, err, want)
		}
	}

	if _, err := ResolveFileURL("file://"+inside, ""); !errors.Is(err, ErrFilePlaybackDisabled) {
		t.Errorf("no PLAYBACK_FILE_DIR: %v", err)
	}
	if IsFileURL("https://example.com/a.wav") || !IsFileURL("File:///a.wav") {
		t.Error("IsFileURL")
	}
}

func TestPlayLocalFile(t *testing.T) {
	dir := t.TempDir()
	audio := make([]byte, 160*2*5) // five 20 ms frames at 8 kHz mono PCM
	path := filepath.Join(dir, "unavailable.wav")
	if err := os.WriteFile(path, buildWAV(1, 1, 8000, 16, audio), 0o644); err != nil {
		t.Fatal(err)
	}

	p := NewPlayer(slog.Default())
	p.SetFileDir(dir)
	var out bytes.Buffer
	if err := p.Play(context.Background(), &out, "file://"+path, "", 1); err != nil {
		t.Fatalf("play: %v", err)
	}
	if out.Len() == 0 || p.PlayedMillis() < 100 {
		t.Errorf("played %d bytes, %d ms", out.Len(), p.PlayedMillis())
	}
	if _, err := os.Stat(path); err != nil {
		t.Errorf("original file removed after playback: %v", err)
	}

	// Without the setting the player refuses, even if the API check was skipped.
	p2 := NewPlayer(slog.Default())
	if err := p2.Play(context.Background(), &out, "file://"+path, "", 1); !errors.Is(err, ErrFilePlaybackDisabled) {
		t.Errorf("played with no PLAYBACK_FILE_DIR: %v", err)
	}
}
