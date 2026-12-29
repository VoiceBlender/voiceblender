package playback

import (
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"syscall"
)

var (
	ErrFilePlaybackDisabled = errors.New("file:// playback is disabled (set PLAYBACK_FILE_DIR)")
	// ErrFileNotAllowed is the same for every path failure so callers cannot
	// probe which files exist on the host; the cause is only logged.
	ErrFileNotAllowed = errors.New("audio file not found or not allowed")
)

// IsFileURL reports whether rawURL uses the file scheme.
func IsFileURL(rawURL string) bool {
	return len(rawURL) >= 5 && strings.EqualFold(rawURL[:5], "file:")
}

// OpenFileURL opens the regular file inside dir that a file:// URL names.
func OpenFileURL(log *slog.Logger, rawURL, dir string) (*os.File, error) {
	if dir == "" {
		return nil, ErrFilePlaybackDisabled
	}
	u, err := url.Parse(rawURL)
	if err != nil || !strings.EqualFold(u.Scheme, "file") {
		return nil, fmt.Errorf("invalid file URL %q", rawURL)
	}
	if u.Host != "" && !strings.EqualFold(u.Host, "localhost") {
		return nil, fmt.Errorf("file URL must not name a host: %q", rawURL)
	}
	if !filepath.IsAbs(u.Path) {
		return nil, fmt.Errorf("file URL needs an absolute path: %q", rawURL)
	}
	f, err := openInDir(u.Path, dir)
	if err != nil {
		log.Warn("file playback refused", "url", rawURL, "error", err)
		return nil, ErrFileNotAllowed
	}
	return f, nil
}

func openInDir(path, dir string) (*os.File, error) {
	base, rel, err := relToDir(path, dir)
	if err != nil {
		return nil, err
	}
	root, err := os.OpenRoot(base)
	if err != nil {
		return nil, err
	}
	defer root.Close()

	// O_NONBLOCK keeps a FIFO from blocking the open.
	f, err := root.OpenFile(rel, os.O_RDONLY|syscall.O_NONBLOCK, 0)
	if err != nil {
		return nil, err
	}
	st, err := f.Stat()
	if err != nil {
		f.Close()
		return nil, err
	}
	if !st.Mode().IsRegular() {
		f.Close()
		return nil, errors.New("not a regular file")
	}
	return f, nil
}

// relToDir compares path with dir as text only: path must not be looked up
// before it is known to be inside. dir may be given by its real path too.
func relToDir(path, dir string) (base, rel string, err error) {
	abs, err := filepath.Abs(dir)
	if err != nil {
		return "", "", err
	}
	resolved, err := filepath.EvalSymlinks(abs)
	if err != nil {
		return "", "", err
	}
	for _, base := range []string{abs, resolved} {
		rel, err := filepath.Rel(base, path)
		if err == nil && rel != "." && filepath.IsLocal(rel) {
			return base, rel, nil
		}
	}
	return "", "", errors.New("outside PLAYBACK_FILE_DIR")
}

func (p *Player) openLocal(rawURL, mimeType string) (downloadResult, error) {
	f, err := OpenFileURL(p.log, rawURL, p.fileDir)
	if err != nil {
		return downloadResult{}, err
	}
	det := detectFormat(f.Name(), mimeType, f)
	if _, err := f.Seek(0, io.SeekStart); err != nil {
		f.Close()
		return downloadResult{}, fmt.Errorf("seek audio file: %w", err)
	}
	return downloadResult{file: f, format: det.kind, sampleRate: det.sampleRate}, nil
}
