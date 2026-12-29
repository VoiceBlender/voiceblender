package playback

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"
)

func writeFile(t *testing.T, path string, data []byte) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, data, 0o644); err != nil {
		t.Fatal(err)
	}
}

func symlink(t *testing.T, target, link string) {
	t.Helper()
	if err := os.Symlink(target, link); err != nil {
		t.Fatal(err)
	}
}

func TestOpenFileURL(t *testing.T) {
	base := t.TempDir()
	dir := filepath.Join(base, "prompts")
	inside := filepath.Join(dir, "unavailable.wav")
	nested := filepath.Join(dir, "fr", "occupe.wav")
	outside := filepath.Join(base, "secret.txt")
	for _, f := range []string{inside, nested, outside} {
		writeFile(t, f, []byte(filepath.Base(f)))
	}
	symlink(t, "fr/occupe.wav", filepath.Join(dir, "relative.wav"))
	symlink(t, inside, filepath.Join(dir, "absolute.wav"))
	symlink(t, outside, filepath.Join(dir, "escape.wav"))
	symlink(t, "../secret.txt", filepath.Join(dir, "escape-rel.wav"))
	symlink(t, filepath.Join(base, "nope"), filepath.Join(dir, "dangling.wav"))
	alias := filepath.Join(base, "alias")
	symlink(t, dir, alias)
	realDir, err := filepath.EvalSymlinks(dir)
	if err != nil {
		t.Fatal(err)
	}

	for _, tc := range []struct{ url, dir, want string }{
		{"file://" + inside, dir, "unavailable.wav"},
		{"file://localhost" + inside, dir, "unavailable.wav"},
		{"FILE://" + nested, dir, "occupe.wav"},
		{"file://" + dir + "/fr/../unavailable.wav", dir, "unavailable.wav"},
		{"file://" + dir + "/relative.wav", dir, "occupe.wav"},
		{"file://" + alias + "/unavailable.wav", alias, "unavailable.wav"},
		{"file://" + realDir + "/unavailable.wav", alias, "unavailable.wav"},
	} {
		f, err := OpenFileURL(slog.Default(), tc.url, tc.dir)
		if err != nil {
			t.Errorf("OpenFileURL(%q, %q): %v", tc.url, tc.dir, err)
			continue
		}
		got, _ := os.ReadFile(f.Name())
		f.Close()
		if string(got) != tc.want {
			t.Errorf("OpenFileURL(%q) opened %q, want %q", tc.url, got, tc.want)
		}
	}

	for _, u := range []string{
		"file://" + outside,
		"file://" + base + "/nope",
		"file://" + dir + "/../secret.txt",
		"file://" + dir + "/%2e%2e/secret.txt",
		"file://" + dir + "-other/a.wav",
		"file://" + dir + "/absolute.wav",
		"file://" + dir + "/escape.wav",
		"file://" + dir + "/escape-rel.wav",
		"file://" + dir + "/dangling.wav",
		"file://" + dir,
		"file://" + dir + "/fr",
		"file://" + dir + "/missing.wav",
	} {
		// Identity, not errors.Is: a wrapped cause would reach the caller.
		if _, err := OpenFileURL(slog.Default(), u, dir); err != ErrFileNotAllowed {
			t.Errorf("OpenFileURL(%q) = %v, want ErrFileNotAllowed", u, err)
		}
	}

	for _, u := range []string{"file://evil.example" + inside, "file:relative.wav", "file://"} {
		if _, err := OpenFileURL(slog.Default(), u, dir); err == nil {
			t.Errorf("OpenFileURL(%q) accepted", u)
		}
	}

	if _, err := OpenFileURL(slog.Default(), "file://"+inside, filepath.Join(base, "gone")); err != ErrFileNotAllowed {
		t.Errorf("missing PLAYBACK_FILE_DIR: %v", err)
	}
	if _, err := OpenFileURL(slog.Default(), "file://"+inside, ""); !errors.Is(err, ErrFilePlaybackDisabled) {
		t.Errorf("no PLAYBACK_FILE_DIR: %v", err)
	}
	if IsFileURL("https://example.com/a.wav") || !IsFileURL("File:///a.wav") {
		t.Error("IsFileURL")
	}
}

func TestOpenFileURL_LogsCause(t *testing.T) {
	dir := t.TempDir()
	var buf bytes.Buffer
	log := slog.New(slog.NewTextHandler(&buf, nil))
	if _, err := OpenFileURL(log, "file://"+dir+"/missing.wav", dir); err != ErrFileNotAllowed {
		t.Fatalf("got %v", err)
	}
	if !strings.Contains(buf.String(), "no such file") {
		t.Errorf("cause not logged: %q", buf.String())
	}
}

func TestOpenFileURL_RelativeDirBehindSymlink(t *testing.T) {
	base := t.TempDir()
	file := filepath.Join(base, "real", "prompts", "a.wav")
	writeFile(t, file, []byte("x"))
	link := filepath.Join(base, "link")
	symlink(t, filepath.Join(base, "real"), link)
	t.Chdir(link)

	for _, u := range []string{"file://" + link + "/prompts/a.wav", "file://" + file} {
		// The real path only matches once the temp dir's own links are resolved.
		if u == "file://"+file {
			r, err := filepath.EvalSymlinks(file)
			if err != nil {
				t.Fatal(err)
			}
			u = "file://" + r
		}
		f, err := OpenFileURL(slog.Default(), u, "prompts")
		if err != nil {
			t.Errorf("OpenFileURL(%q): %v", u, err)
			continue
		}
		f.Close()
	}
}

func TestOpenFileURL_FIFODoesNotBlock(t *testing.T) {
	dir := t.TempDir()
	if err := syscall.Mkfifo(filepath.Join(dir, "pipe.wav"), 0o644); err != nil {
		t.Skipf("mkfifo: %v", err)
	}
	done := make(chan error, 1)
	go func() {
		_, err := OpenFileURL(slog.Default(), "file://"+dir+"/pipe.wav", dir)
		done <- err
	}()
	select {
	case err := <-done:
		if err != ErrFileNotAllowed {
			t.Errorf("got %v, want ErrFileNotAllowed", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("open blocked on a FIFO")
	}
}

func TestPlayLocalFile(t *testing.T) {
	dir := t.TempDir()
	tmp := t.TempDir()
	t.Setenv("TMPDIR", tmp)
	audio := make([]byte, 160*2*5) // five 20 ms frames at 8 kHz mono PCM
	path := filepath.Join(dir, "unavailable.wav")
	writeFile(t, path, buildWAV(1, 1, 8000, 16, audio))

	p := NewPlayer(slog.Default())
	p.SetFileDir(dir)
	p.OnStart(func() {
		if left, _ := os.ReadDir(tmp); len(left) != 0 {
			t.Errorf("local file was copied to the temp dir: %v", left)
		}
	})
	var out bytes.Buffer
	if err := p.Play(context.Background(), &out, "file://"+path, "", 2); err != nil {
		t.Fatalf("play: %v", err)
	}
	if out.Len() == 0 || p.PlayedMillis() < 200 {
		t.Errorf("played %d bytes, %d ms", out.Len(), p.PlayedMillis())
	}
	if _, err := os.Stat(path); err != nil {
		t.Errorf("original file removed after playback: %v", err)
	}

	p2 := NewPlayer(slog.Default())
	if err := p2.Play(context.Background(), &out, "file://"+path, "", 1); !errors.Is(err, ErrFilePlaybackDisabled) {
		t.Errorf("played with no PLAYBACK_FILE_DIR: %v", err)
	}
}
