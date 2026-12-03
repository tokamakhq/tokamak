package capturestore

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path"
	"path/filepath"
	"strings"
	"time"

	"tokamak/core/internal/domain/capture"
)

// ErrPresignUnsupported is Presign's answer on a local store: there is no
// bucket to sign a URL for. It is capture.ErrPresignUnsupported, on which
// the domain marks links Served and the HTTP layer streams the object
// through its own authenticated routes.
var ErrPresignUnsupported = capture.ErrPresignUnsupported

// ErrInvalidKey refuses a key that is not a clean relative path under the root.
var ErrInvalidKey = errors.New("capture: invalid object key")

// localMaxObjectBytes matches the S3 store's read cap.
const localMaxObjectBytes = 256 << 20

// LocalStore is the platform capture store on a local directory
// (CAPTURE_LOCAL_STORAGE_PATH), for a single-host Lite deployment with no
// object storage. Keys are the same slash paths the S3 store uses (they
// already carry the prefix), stored as files under the root. Several core
// replicas would each see only their own disk, so this is single-host only.
//
// contentType and contentEncoding are not stored: every reader goes through
// Get, which returns bytes only, and the domain knows each object's format
// from its key (records and blocks are gzip JSON). The download routes set their
// own headers.
//
// The root is operator configuration; a symlink an operator places inside it
// is followed.
type LocalStore struct {
	root   string
	prefix string
}

// NewLocal builds a store rooted at root, creating it (0700) when absent.
func NewLocal(root, prefix string) (*LocalStore, error) {
	if strings.TrimSpace(root) == "" {
		return nil, errors.New("capture local storage path is required")
	}
	abs, err := filepath.Abs(root)
	if err != nil {
		return nil, fmt.Errorf("capture local storage path: %w", err)
	}
	if err := os.MkdirAll(abs, 0o700); err != nil {
		return nil, fmt.Errorf("capture local storage path: %w", err)
	}
	return &LocalStore{root: abs, prefix: strings.Trim(prefix, "/")}, nil
}

// Bucket names the storage in index rows and the console.
func (s *LocalStore) Bucket() string { return "local" }
func (s *LocalStore) Prefix() string { return s.prefix }
func (s *LocalStore) Root() string   { return s.root }

// path maps a key to a file under the root, refusing anything that is not a
// clean relative slash path inside it.
func (s *LocalStore) path(key string) (string, error) {
	if key == "" || strings.ContainsAny(key, "\\\x00") || path.IsAbs(key) {
		return "", fmt.Errorf("%w: %q", ErrInvalidKey, key)
	}
	for _, seg := range strings.Split(key, "/") {
		if seg == ".." {
			return "", fmt.Errorf("%w: %q", ErrInvalidKey, key)
		}
	}
	clean := path.Clean(key)
	if clean == "." || clean == "/" {
		return "", fmt.Errorf("%w: %q", ErrInvalidKey, key)
	}
	rel := filepath.FromSlash(clean)
	if filepath.IsAbs(rel) || filepath.VolumeName(rel) != "" {
		return "", fmt.Errorf("%w: %q", ErrInvalidKey, key)
	}
	full := filepath.Join(s.root, rel)
	if r, err := filepath.Rel(s.root, full); err != nil || r == "." || r == ".." || strings.HasPrefix(r, ".."+string(filepath.Separator)) {
		return "", fmt.Errorf("%w: %q", ErrInvalidKey, key)
	}
	return full, nil
}

// Put writes body atomically: a temp file in the target directory, synced,
// then renamed over the key. A concurrent Delete may prune the directory
// between MkdirAll and the temp file, so that step is retried.
func (s *LocalStore) Put(ctx context.Context, key string, body []byte, _, _ string) error {
	full, err := s.path(key)
	if err != nil {
		return err
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	dir := filepath.Dir(full)
	var tmp *os.File
	for attempt := 0; ; attempt++ {
		if err := os.MkdirAll(dir, 0o700); err != nil {
			return err
		}
		tmp, err = os.CreateTemp(dir, ".tmp-*")
		if err == nil {
			break
		}
		if !errors.Is(err, os.ErrNotExist) || attempt >= 2 {
			return err
		}
	}
	name := tmp.Name()
	ok := false
	defer func() {
		if !ok {
			_ = tmp.Close()
			_ = os.Remove(name)
		}
	}()
	// CreateTemp already opens 0600; this only makes it explicit (Windows
	// ignores most mode bits, so a failure is not fatal).
	_ = tmp.Chmod(0o600)
	if _, err := tmp.Write(body); err != nil {
		return err
	}
	if err := tmp.Sync(); err != nil {
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	if err := os.Rename(name, full); err != nil {
		return err
	}
	ok = true
	return nil
}

// Get reads one object; a missing key is an error wrapping capture.ErrNotFound.
func (s *LocalStore) Get(ctx context.Context, key string) ([]byte, error) {
	full, err := s.path(key)
	if err != nil {
		return nil, err
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	f, err := os.Open(full)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, fmt.Errorf("%w: %s", capture.ErrNotFound, key)
		}
		return nil, err
	}
	defer f.Close()
	return io.ReadAll(io.LimitReader(f, localMaxObjectBytes))
}

// Delete removes one object (absent is nil) and prunes the directories it
// leaves empty, up to the root, so retention does not leave a tree of empty
// dt=/hour= directories behind.
func (s *LocalStore) Delete(ctx context.Context, key string) error {
	full, err := s.path(key)
	if err != nil {
		return err
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := os.Remove(full); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	for dir := filepath.Dir(full); dir != s.root && strings.HasPrefix(dir, s.root+string(filepath.Separator)); dir = filepath.Dir(dir) {
		if os.Remove(dir) != nil { // not empty (or already gone): stop
			break
		}
	}
	return nil
}

// Presign is unsupported: there is no URL a browser could fetch.
func (s *LocalStore) Presign(context.Context, string, time.Duration) (string, error) {
	return "", ErrPresignUnsupported
}

var _ capture.ObjectStore = (*LocalStore)(nil)
