package capturestore

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"path"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"tokamak/core/internal/domain/capture"
)

// ErrPresignUnsupported is Presign's answer on a local store: there is no
// bucket to sign a URL for. It is capture.ErrPresignUnsupported, on which
// the domain marks links Served and the HTTP layer streams the object
// through its own authenticated routes.
var ErrPresignUnsupported = capture.ErrPresignUnsupported

// maxComponentBytes is the longest path component the store accepts: NAME_MAX
// on Linux filesystems (ext4, xfs, btrfs), counted in bytes.
const maxComponentBytes = 255

// LocalBucket is the bucket name the local store reports (Bucket) and so the
// bucket capture records written to it carry.
const LocalBucket = "local"

// ErrInvalidKey refuses a key that is not a clean relative path under the root.
var ErrInvalidKey = errors.New("capture: invalid object key")

// ErrStoreLocked is NewLocal's answer when another process owns the store.
var ErrStoreLocked = errors.New("capture local storage is in use by another process")

// The local store keeps objects up to maxObjectBytes (256 MiB; export parts
// are 64 MiB, records and blocks far smaller): Put refuses anything larger
// and Get reports ErrObjectTooLarge rather than returning a truncated body.
// Open streams any size.

// stagingDir holds Put's unpublished files and markerName the file that
// proves the directory was created by this store; lockName is the lock file
// the path-based (test-only, non-Linux) implementation keeps there. No object
// key may start with stagingDir.
const (
	stagingDir   = ".staging"
	lockName     = ".lock"
	markerName   = ".tokamak-capture-staging"
	markerBody   = "tokamak capture staging directory: owned by core's local capture store; do not write here\n"
	stagingNameN = 24 // hex characters in a staging file name (12 random bytes)
)

// StagingMarkerPath is the marker's path relative to a store root: its
// presence shows a local store has been initialized there.
var StagingMarkerPath = filepath.Join(stagingDir, markerName)

// ErrStagingNotOwned is NewLocal's refusal of a .staging entry it did not
// create: a symlink, a non-directory, or a directory without the marker.
var ErrStagingNotOwned = errors.New("capture local storage: .staging exists but is not this store's staging directory (no marker); move it aside")

// LocalStore is the platform capture store on a local directory
// (CAPTURE_LOCAL_STORAGE_PATH), for a single-host Lite deployment with no
// object storage. Keys are the same slash paths the S3 store uses (they
// already carry the prefix), stored as files under the root. Several core
// replicas would each see only their own disk, so this is single-host only.
//
// contentType and contentEncoding are not stored: every reader goes through
// Get or Open, which return bytes only, and the domain knows each object's
// format from its key (records and blocks are gzip JSON). The download
// routes set their own headers.
//
// Every file operation goes through an os.Root on the directory, so a
// symlink inside it (a restored volume, say) cannot redirect a read, write
// or retention delete outside the root.
//
// The store owns <root>/.staging: Put writes there and renames into place.
// The first NewLocal creates it with a marker file, durably; a later start
// adopts only a real directory carrying that marker and refuses anything
// else (a symlink, or a directory some other software made). On Linux,
// NewLocal takes an exclusive flock on the pinned root directory descriptor
// for the store's lifetime (released when Close closes it), before staging
// is inspected, so one process owns the whole object tree whatever happens
// to .staging; with that ownership it unlinks the regular files an earlier
// process's Put left in staging (names of the staging pattern only). Nothing
// else is ever swept. (The path-based implementation, admitted only in this
// package's tests off Linux, locks .staging/.lock instead.)
type LocalStore struct {
	root   string
	dir    *os.Root
	lock   *os.File
	prefix string
	// rootFD is the root directory and stagingFD the verified staging
	// directory, opened once, for the descriptor-relative operations on
	// Linux (local_linux.go); nil elsewhere.
	rootFD    *os.File
	stagingFD *os.File
	// pruneMu orders publishing against pruning: Put creates directories
	// and renames into them under the read lock, Delete prunes under the
	// write lock, so a prune never removes a directory a Put is about to
	// publish into (with a pinned parent descriptor, a rename into a
	// directory unlinked meanwhile would succeed and lose the object).
	pruneMu sync.RWMutex
}

// ErrLocalStoreUnsupported is NewLocal's refusal off Linux. The store's
// guarantees (no symlink followed between a check and its use, a pinned
// staging directory) rest on descriptor-relative Linux calls; elsewhere
// there is no safe implementation, so local capture storage is Linux only,
// as in the Lite image. Deployments with an S3 bucket are unaffected.
var ErrLocalStoreUnsupported = errors.New("capture local storage (CAPTURE_LOCAL_STORAGE_PATH) is supported on Linux only, as in the Lite image; use an S3-compatible bucket (ARCHIVE_S3_*) on this platform")

// allowPathBasedStore admits the path-based (non-Linux) implementation. It
// is false in every build; only this package's tests set it, so the shared
// unit tests still run on a Windows development machine.
var allowPathBasedStore = false

// NewLocal builds a store rooted at root, creating it (0700) when absent.
// The configured path is resolved to its physical directory (symlinks
// followed) before anything else uses it, so the root handle and the
// durability syncs see the directories that really hold the entries.
func NewLocal(root, prefix string) (*LocalStore, error) {
	if strings.TrimSpace(root) == "" {
		return nil, errors.New("capture local storage path is required")
	}
	if !descriptorRelative && !allowPathBasedStore {
		return nil, ErrLocalStoreUnsupported
	}
	// Every key the domain builds starts with the prefix, so a prefix Put
	// would refuse (non-canonical, traversing, or the reserved .staging)
	// would make every write fail at run time: refuse it here, with Put's
	// exact rules, before any directory is created or claimed. An empty
	// prefix stays supported.
	if p := strings.Trim(prefix, "/"); p != "" {
		if _, err := (&LocalStore{}).path(p + "/org=0/probe.json.gz"); err != nil {
			return nil, fmt.Errorf("capture local storage key prefix %q: %w", prefix, err)
		}
	}
	abs, err := filepath.Abs(root)
	if err != nil {
		return nil, fmt.Errorf("capture local storage path: %w", err)
	}
	if err := os.MkdirAll(abs, 0o700); err != nil {
		return nil, fmt.Errorf("capture local storage path: %w", err)
	}
	phys, err := filepath.EvalSymlinks(abs)
	if err != nil {
		return nil, fmt.Errorf("capture local storage path: resolve %s: %w", abs, err)
	}
	// Make the root durable before any object is acknowledged under it: the
	// physical root and every ancestor on its filesystem are synced on EVERY
	// start, not only when this start created them, so a start interrupted
	// between MkdirAll and the syncs is completed by the next one.
	for _, d := range durableChain(phys) {
		if err := syncAbsDir(d); err != nil {
			return nil, fmt.Errorf("capture local storage path: sync %s: %w", d, err)
		}
	}
	dir, err := os.OpenRoot(phys)
	if err != nil {
		return nil, fmt.Errorf("capture local storage path: %w", err)
	}
	s := &LocalStore{root: phys, dir: dir, prefix: strings.Trim(prefix, "/")}
	if err := s.initPlatform(); err != nil {
		_ = dir.Close()
		return nil, fmt.Errorf("capture local storage path: %w", err)
	}
	if err := s.claim(); err != nil {
		_ = s.Close()
		return nil, fmt.Errorf("capture local storage path: %w", err)
	}
	return s, nil
}

// ensureStaging adopts an existing staging directory only when it is a real
// directory carrying the marker, and otherwise creates one: built under a
// fresh name with its marker synced, then renamed into place and the root
// synced, so a crash leaves either no .staging or a marked one (never an
// unmarked one this store would then refuse).
func (s *LocalStore) ensureStaging() error {
	fi, err := s.dir.Lstat(stagingDir)
	if err == nil {
		if !fi.IsDir() { // a symlink (Lstat does not follow it) or a file
			return fmt.Errorf("%w: it is a %s", ErrStagingNotOwned, fi.Mode().Type())
		}
		mfi, err := s.dir.Lstat(filepath.Join(stagingDir, markerName))
		if err != nil || !mfi.Mode().IsRegular() {
			return ErrStagingNotOwned
		}
		return nil
	}
	if !errors.Is(err, os.ErrNotExist) {
		return err
	}
	var b [8]byte
	if _, err := rand.Read(b[:]); err != nil {
		return err
	}
	build := stagingDir + "-init-" + hex.EncodeToString(b[:])
	if err := s.dir.Mkdir(build, 0o700); err != nil {
		return err
	}
	m, err := s.dir.OpenFile(filepath.Join(build, markerName), os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return err
	}
	_, err = m.WriteString(markerBody)
	if err == nil {
		err = m.Sync()
	}
	if cerr := m.Close(); err == nil {
		err = cerr
	}
	if err == nil {
		err = syncRootDir(s, build)
	}
	if err == nil {
		// Fails (ENOTEMPTY / exists) if another start won the race with its
		// own marked directory; that one is then adopted below.
		err = s.dir.Rename(build, stagingDir)
	}
	if err != nil {
		_ = s.dir.RemoveAll(build)
		if fi, lerr := s.dir.Lstat(stagingDir); lerr == nil && fi.IsDir() {
			if _, merr := s.dir.Lstat(filepath.Join(stagingDir, markerName)); merr == nil {
				return nil
			}
		}
		return fmt.Errorf("create staging: %w", err)
	}
	return syncRootDir(s, ".")
}

// isStagingName reports whether name is one stagingName makes.
func isStagingName(name string) bool {
	if len(name) != stagingNameN {
		return false
	}
	for _, c := range name {
		if (c < '0' || c > '9') && (c < 'a' || c > 'f') {
			return false
		}
	}
	return true
}

// durableChain is abs and each ancestor on the same filesystem, deepest
// first: the directories whose entries must be on disk for abs to survive a
// crash. abs must be physical (symlinks resolved), so each lexical parent is
// the directory that really holds the child's entry. It stops at the mount
// point (included: its own directory holds our entries; its entry in the
// parent filesystem is not ours).
func durableChain(abs string) []string {
	fi, err := os.Stat(abs)
	if err != nil {
		return []string{abs}
	}
	chain := []string{abs}
	for d := abs; ; {
		parent := filepath.Dir(d)
		if parent == d {
			return chain
		}
		pfi, err := os.Stat(parent)
		if err != nil || !sameDevice(fi, pfi) {
			return chain
		}
		chain = append(chain, parent)
		d = parent
	}
}

// Close releases the ownership lock and the root directory handle.
func (s *LocalStore) Close() error {
	if s.lock != nil {
		_ = s.lock.Close() // closing the descriptor releases the lock
		s.lock = nil
	}
	for _, f := range []**os.File{&s.stagingFD, &s.rootFD} {
		if *f != nil {
			_ = (*f).Close()
			*f = nil
		}
	}
	return s.dir.Close()
}

// Bucket names the storage in index rows and the console.
func (s *LocalStore) Bucket() string { return LocalBucket }
func (s *LocalStore) Prefix() string { return s.prefix }
func (s *LocalStore) Root() string   { return s.root }

// path maps a key to a relative path under the root, refusing anything that
// is not a clean relative slash path inside it, and the store's own staging
// namespace. os.Root enforces the containment lexically and, unlike this
// check, across symlinks.
func (s *LocalStore) path(key string) (string, error) {
	if key == "" || strings.ContainsAny(key, "\\\x00") || path.IsAbs(key) {
		return "", fmt.Errorf("%w: %q", ErrInvalidKey, key)
	}
	for _, seg := range strings.Split(key, "/") {
		if seg == ".." {
			return "", fmt.Errorf("%w: %q", ErrInvalidKey, key)
		}
		// A component the filesystem cannot create (NAME_MAX, 255 bytes on
		// Linux filesystems) would fail every Put with ENAMETOOLONG.
		if len(seg) > maxComponentBytes {
			return "", fmt.Errorf("%w: a path component of %q is %d bytes (limit %d)", ErrInvalidKey, key, len(seg), maxComponentBytes)
		}
	}
	clean := path.Clean(key)
	// Only canonical keys: "a/./b", "a//b" and "a/b/" would otherwise alias
	// the file of "a/b", which S3 keeps as distinct objects.
	if clean != key {
		return "", fmt.Errorf("%w: %q is not canonical", ErrInvalidKey, key)
	}
	if clean == "." || clean == "/" || clean == stagingDir || strings.HasPrefix(clean, stagingDir+"/") {
		return "", fmt.Errorf("%w: %q", ErrInvalidKey, key)
	}
	rel := filepath.FromSlash(clean)
	if filepath.IsAbs(rel) || filepath.VolumeName(rel) != "" || !filepath.IsLocal(rel) {
		return "", fmt.Errorf("%w: %q", ErrInvalidKey, key)
	}
	return rel, nil
}

// ErrSymlinkPath refuses an object path with a symlink in it. The store
// never creates links, so one under the root came from elsewhere (a restored
// volume, say); following it could alias two keys to one file, and pruning
// through it could unlink a live directory.
var ErrSymlinkPath = errors.New("capture local store: object path contains a symlink")

// stagingName is a fresh file name (base name) in the staging directory.
func stagingName() (string, error) {
	var b [stagingNameN / 2]byte
	if _, err := rand.Read(b[:]); err != nil {
		return "", err
	}
	return hex.EncodeToString(b[:]), nil
}

// Put writes body atomically: a file in the staging directory, synced, then
// renamed over the key (same filesystem, inside the root). A concurrent
// Delete may prune the target directory between MkdirAll and the rename, so
// that step is retried. A process that dies before the rename leaves the
// file in staging, which the next NewLocal discards.
func (s *LocalStore) Put(ctx context.Context, key string, body []byte, _, _ string) error {
	rel, err := s.path(key)
	if err != nil {
		return err
	}
	if int64(len(body)) > maxObjectBytes {
		return fmt.Errorf("%w: %d bytes (limit %d)", ErrObjectTooLarge, len(body), maxObjectBytes)
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	name, err := stagingName()
	if err != nil {
		return err
	}
	tmp, err := s.createStaged(name)
	if err != nil {
		return err
	}
	published := false
	defer func() {
		if !published {
			_ = tmp.Close()
			s.removeStaged(name)
		}
	}()
	if _, err := tmp.Write(body); err != nil {
		return err
	}
	if err := tmp.Sync(); err != nil {
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	s.pruneMu.RLock()
	err = s.publish(name, rel)
	s.pruneMu.RUnlock()
	if err != nil {
		return err
	}
	published = true
	return s.syncDirs(filepath.Dir(rel))
}

// syncDirs makes Put's rename durable: it fsyncs the object's directory and
// every ancestor up to and including the root, whoever created them, so the
// whole chain of entries is on disk before Put reports success (the index
// row that names the object is committed after it). Seeing a directory does
// not prove its entry is durable: another writer may have created it and
// not synced yet. A no-op where directories cannot be synced (Windows).
func (s *LocalStore) syncDirs(dir string) error {
	for {
		if err := syncRootDir(s, dir); err != nil {
			return fmt.Errorf("capture local store: sync %s: %w", dir, err)
		}
		if dir == "." {
			return nil
		}
		dir = filepath.Dir(dir)
	}
}

// Open streams one object with its size; a missing key is an error wrapping
// capture.ErrNotFound. The caller closes the reader.
func (s *LocalStore) Open(ctx context.Context, key string) (io.ReadCloser, int64, error) {
	rel, err := s.path(key)
	if err != nil {
		return nil, 0, err
	}
	if err := ctx.Err(); err != nil {
		return nil, 0, err
	}
	// openObject refuses a symlink anywhere in the path as part of the open
	// itself, and opens without blocking, so a FIFO (or other special file)
	// at the key cannot hang it; the type check below then refuses it.
	f, err := s.openObject(rel)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, 0, fmt.Errorf("%w: %s", capture.ErrNotFound, key)
		}
		return nil, 0, err
	}
	fi, err := f.Stat()
	if err != nil {
		_ = f.Close()
		return nil, 0, err
	}
	if !fi.Mode().IsRegular() {
		_ = f.Close()
		return nil, 0, fmt.Errorf("%w: %s", capture.ErrNotFound, key)
	}
	return f, fi.Size(), nil
}

// Get reads one object whole; a missing key is an error wrapping
// capture.ErrNotFound, and one over the read cap is ErrObjectTooLarge
// (never a truncated body).
func (s *LocalStore) Get(ctx context.Context, key string) ([]byte, error) {
	f, size, err := s.Open(ctx, key)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	return readCapped(f, size, key)
}

// Delete removes one object (absent is nil) and prunes the directories it
// leaves empty, up to the root, so retention does not leave a tree of empty
// dt=/hour= directories behind (on Unix; see removeEmptyDir). The change is synced before Delete returns:
// retention removes the index row next, and a body that reappeared after a
// crash would have nothing left to delete it.
func (s *LocalStore) Delete(ctx context.Context, key string) error {
	rel, err := s.path(key)
	if err != nil {
		return err
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	removeErr := s.removeObject(rel)
	if removeErr != nil && !errors.Is(removeErr, os.ErrNotExist) {
		return removeErr
	}
	if removeErr == nil {
		s.pruneMu.Lock()
		for dir := filepath.Dir(rel); dir != "." && filepath.IsLocal(dir); dir = filepath.Dir(dir) {
			if !s.removeEmptyDir(dir) { // not empty, not a directory, gone, or unsupported: stop
				break
			}
		}
		s.pruneMu.Unlock()
	}
	// Sync the whole surviving chain through the root, on a removal and on
	// an absent key alike. Which directory survived is not knowable here: a
	// concurrent Delete may prune further, and a writer may recreate a pruned
	// directory, before this sync, and an absent key may be a retry after a
	// failed sync. Syncing every existing ancestor persists every entry
	// change between the key and the root, whoever made it.
	return s.syncChain(filepath.Dir(rel))
}

// syncChain fsyncs every existing directory from dir up to and including the
// root; one that does not exist (pruned) is skipped.
func (s *LocalStore) syncChain(dir string) error {
	for {
		if err := syncRootDir(s, dir); err != nil && !errors.Is(err, os.ErrNotExist) {
			return fmt.Errorf("capture local store: sync %s: %w", dir, err)
		}
		if dir == "." {
			return nil
		}
		dir = filepath.Dir(dir)
	}
}

// Presign is unsupported: there is no URL a browser could fetch.
func (s *LocalStore) Presign(context.Context, string, time.Duration) (string, error) {
	return "", ErrPresignUnsupported
}

var (
	_ capture.ObjectStore  = (*LocalStore)(nil)
	_ capture.ObjectOpener = (*LocalStore)(nil)
)
