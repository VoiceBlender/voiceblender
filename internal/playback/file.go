package playback

import (
	"errors"
	"fmt"
	"io"
	"net/url"
	"os"
	"path/filepath"
	"strings"
)

// Local audio files. A playback URL may be file:///path/to/audio.wav when
// PLAYBACK_FILE_DIR is set; the file must resolve, symlinks included, to a
// regular file inside that folder. Without the setting, file:// URLs are
// refused, so the API cannot be used to read arbitrary files on the host.

var (
	ErrFilePlaybackDisabled = errors.New("file:// playback is disabled (set PLAYBACK_FILE_DIR)")
	ErrFileOutsideDir       = errors.New("file is outside PLAYBACK_FILE_DIR")
)

// IsFileURL reports whether rawURL uses the file scheme.
func IsFileURL(rawURL string) bool {
	return len(rawURL) >= 5 && strings.EqualFold(rawURL[:5], "file:")
}

// ResolveFileURL turns a file:// URL into the path of a regular file inside
// dir. dir must be set; the result is the file's real path.
func ResolveFileURL(rawURL, dir string) (string, error) {
	if dir == "" {
		return "", ErrFilePlaybackDisabled
	}
	u, err := url.Parse(rawURL)
	if err != nil || !strings.EqualFold(u.Scheme, "file") {
		return "", fmt.Errorf("invalid file URL %q", rawURL)
	}
	if u.Host != "" && !strings.EqualFold(u.Host, "localhost") {
		return "", fmt.Errorf("file URL must not name a host: %q", rawURL)
	}
	if u.Path == "" || !filepath.IsAbs(u.Path) {
		return "", fmt.Errorf("file URL needs an absolute path: %q", rawURL)
	}
	root, err := filepath.EvalSymlinks(dir)
	if err != nil {
		return "", fmt.Errorf("PLAYBACK_FILE_DIR: %w", err)
	}
	if root, err = filepath.Abs(root); err != nil {
		return "", fmt.Errorf("PLAYBACK_FILE_DIR: %w", err)
	}
	real, err := filepath.EvalSymlinks(filepath.Clean(u.Path))
	if err != nil {
		return "", fmt.Errorf("audio file: %w", err)
	}
	rel, err := filepath.Rel(root, real)
	if err != nil || rel == "." || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
		return "", ErrFileOutsideDir
	}
	st, err := os.Stat(real)
	if err != nil {
		return "", fmt.Errorf("audio file: %w", err)
	}
	if !st.Mode().IsRegular() {
		return "", fmt.Errorf("audio file is not a regular file: %q", rawURL)
	}
	return real, nil
}

// copyLocalToTemp copies a local audio file into a temp file, the same shape
// downloadToTemp gives a fetched URL. The caller removes the temp file after
// playback, so the original is never handed out directly.
func (p *Player) copyLocalToTemp(rawURL, mimeType string) (downloadResult, error) {
	path, err := ResolveFileURL(rawURL, p.fileDir)
	if err != nil {
		return downloadResult{}, err
	}
	src, err := os.Open(path)
	if err != nil {
		return downloadResult{}, fmt.Errorf("open audio file: %w", err)
	}
	defer src.Close()

	tmpFile, err := os.CreateTemp("", "vb-playback-*")
	if err != nil {
		return downloadResult{}, fmt.Errorf("create temp file: %w", err)
	}
	fail := func(err error) (downloadResult, error) {
		tmpFile.Close()
		os.Remove(tmpFile.Name())
		return downloadResult{}, err
	}
	if _, err := io.Copy(tmpFile, src); err != nil {
		return fail(fmt.Errorf("copy audio file: %w", err))
	}
	if _, err := tmpFile.Seek(0, io.SeekStart); err != nil {
		return fail(fmt.Errorf("seek temp file: %w", err))
	}
	det := detectFormat(path, mimeType, tmpFile)
	if _, err := tmpFile.Seek(0, io.SeekStart); err != nil {
		return fail(fmt.Errorf("seek temp file: %w", err))
	}
	return downloadResult{file: tmpFile, format: det.kind, sampleRate: det.sampleRate}, nil
}
