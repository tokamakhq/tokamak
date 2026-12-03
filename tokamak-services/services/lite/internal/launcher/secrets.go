package launcher

import (
	"bufio"
	"bytes"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"time"
)

// Secrets are the values a fresh install must invent and then keep: losing
// them signs everyone out (JWT), breaks stored provider keys and captured
// destinations (encryption keys), or orphans the gateway's delegation key.
// They live in DataDir/secrets/lite.env (mode 0600) and an operator may
// supply any of them through the environment instead.
type Secrets struct {
	JWTSigningSecret     string // auth: Tokamak session tokens
	AuthEncryptionSecret string // auth: signed links, stored secrets
	ModelProviderSecret  string // core: provider credentials at rest
	ServiceToken         string // core -> auth service token
	DelegationPrivateKey string // gateway: Ed25519, base64 of 64 bytes
	PoolEncryptionKey    string // core: Claude Pool / capture destinations
	GuardrailsCloak      string // core: guardrail cloak keys
}

// secretSpec ties each field to its file/env name and generator.
type secretSpec struct {
	name string
	gen  func() (string, error)
	get  func(*Secrets) *string
}

var secretSpecs = []secretSpec{
	{"TOKAMAK_LITE_JWT_SIGNING_SECRET", randomHex, func(s *Secrets) *string { return &s.JWTSigningSecret }},
	{"TOKAMAK_LITE_AUTH_ENCRYPTION_SECRET", randomHex, func(s *Secrets) *string { return &s.AuthEncryptionSecret }},
	{"TOKAMAK_LITE_MODEL_PROVIDER_SECRET", randomHex, func(s *Secrets) *string { return &s.ModelProviderSecret }},
	{"TOKAMAK_LITE_SERVICE_TOKEN", serviceToken, func(s *Secrets) *string { return &s.ServiceToken }},
	{"TOKAMAK_LITE_DELEGATION_PRIVATE_KEY", ed25519Key, func(s *Secrets) *string { return &s.DelegationPrivateKey }},
	{"TOKAMAK_LITE_POOL_ENCRYPTION_KEY", randomHex, func(s *Secrets) *string { return &s.PoolEncryptionKey }},
	{"TOKAMAK_LITE_GUARDRAILS_CLOAK_SECRET", randomHex, func(s *Secrets) *string { return &s.GuardrailsCloak }},
}

func randomHex() (string, error) {
	b := make([]byte, 32)
	if _, err := rand.Read(b); err != nil {
		return "", err
	}
	return hex.EncodeToString(b), nil
}

func serviceToken() (string, error) {
	v, err := randomHex()
	return "svc_lite_" + v, err
}

func ed25519Key() (string, error) {
	_, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		return "", err
	}
	return base64.StdEncoding.EncodeToString(priv), nil
}

// lockWait bounds how long first-boot initialization waits for another
// process holding the secrets lock.
var lockWait = 30 * time.Second

// LoadSecrets reads the secrets file, overlays values from the environment,
// generates whatever is still missing and writes the file back when it
// changed. getenv is os.Getenv outside tests. It holds a kernel lock on
// lite.env.lock for the whole read-generate-publish, so two processes
// starting on a fresh volume cannot each invent different keys.
//
// path is DataDir/secrets/lite.env. DataDir must already exist (a mounted
// volume or a pre-provisioned directory): Lite creates directories only
// below it, so every directory it creates hangs off a base whose own entry
// it does not have to make durable.
//
// freshDatabase is consulted under the lock, on the one branch that
// generates keys (no lite.env, and a secret not supplied externally): it
// must return nil only when the database is confirmed new
// (RequireFreshInstall). A missing lite.env in front of an existing
// database is refused rather than given new keys. A nil check refuses
// generation.
func LoadSecrets(path string, getenv func(string) string, freshDatabase func() error) (Secrets, error) {
	dataDir := filepath.Dir(filepath.Dir(path))
	if info, err := os.Stat(dataDir); err != nil || !info.IsDir() {
		return Secrets{}, fmt.Errorf("data directory %s does not exist: mount a volume there (the Compose file mounts lite-data at /data) or create it before starting Tokamak Lite; Lite does not create it", dataDir)
	}
	// Before anything is created or published: the secrets directory, the
	// lock and lite.env must physically live inside the data directory, so a
	// symlink cannot place the keys in a served tree or another volume.
	if err := secretsInsideDataDir(path, dataDir); err != nil {
		return Secrets{}, err
	}
	unlock, err := lockFile(path + ".lock")
	if err != nil {
		return Secrets{}, err
	}
	defer unlock()
	if err := secretsInsideDataDir(path, dataDir); err != nil {
		return Secrets{}, err
	}
	s, _, err := loadSecrets(path, getenv, true, freshDatabase)
	if err != nil {
		return Secrets{}, err
	}
	// The file may be visible without being durable: a previous start can
	// have been killed between its rename (or creating the secrets
	// directory) and the directory sync. Re-establish durability before any
	// key is used: the secrets directory, DataDir (which holds its entry)
	// and DataDir's parent. Nothing above DataDir was created by Lite.
	if err := syncUpTo(filepath.Dir(path), filepath.Dir(dataDir)); err != nil {
		return Secrets{}, fmt.Errorf("sync secrets directory: %w", err)
	}
	return s, nil
}

// secretsInsideDataDir refuses a secrets directory, lock file or lite.env
// that resolves (through symlinks) outside the resolved data directory.
// Paths that do not exist yet are checked through their nearest existing
// ancestor.
func secretsInsideDataDir(path, dataDir string) error {
	data, err := filepath.EvalSymlinks(dataDir)
	if err != nil {
		return fmt.Errorf("resolve the data directory %s: %w", dataDir, err)
	}
	// lite.env and its lock are Lite's own files: never symlinks, even
	// dangling ones, whose targets would not resolve to be checked.
	for _, p := range []string{path + ".lock", path} {
		if info, err := os.Lstat(p); err == nil && info.Mode()&os.ModeSymlink != 0 {
			return fmt.Errorf("%s is a symlink: the secrets must be regular files inside the data directory %s (remove the symlink)", p, dataDir)
		}
	}
	for _, p := range []string{filepath.Dir(path), path + ".lock", path} {
		resolved, err := resolveExisting(p)
		if err != nil {
			return fmt.Errorf("resolve %s: %w", p, err)
		}
		if !within(resolved, data) {
			return fmt.Errorf("%s resolves to %s, outside the data directory %s: the secrets must live inside it (remove the symlink)", p, resolved, dataDir)
		}
	}
	return nil
}

// syncUpTo syncs dir and each ancestor up to and including root (or the
// filesystem root, if root is not an ancestor).
func syncUpTo(dir, root string) error {
	dir, root = filepath.Clean(dir), filepath.Clean(root)
	for {
		if err := syncDirFn(dir); err != nil {
			return fmt.Errorf("%s: %w", dir, err)
		}
		parent := filepath.Dir(dir)
		if dir == root || parent == dir {
			return nil
		}
		dir = parent
	}
}

// syncDirFn is syncDir, replaceable in tests to observe or fail syncs.
var syncDirFn = syncDir

// ReadSecrets loads already-initialized secrets without generating any. It
// is for the user command, which must never create the install's keys: a
// secrets file that is missing or incomplete is an error.
//
// It applies the same placement rules as LoadSecrets (inside the data
// directory, no symlinked lite.env or lock, a regular private file) without
// creating anything.
func ReadSecrets(path string, getenv func(string) string) (Secrets, error) {
	if err := secretsInsideDataDir(path, filepath.Dir(filepath.Dir(path))); err != nil {
		return Secrets{}, err
	}
	s, _, err := loadSecrets(path, getenv, false, nil)
	return s, err
}

// loadSecrets resolves every secret from the environment override or the
// file. Missing secrets are generated only for a fresh install, one with no
// secrets file yet: an existing file that lacks a secret (damaged, or
// partially restored) is an error and is left untouched, because a new key
// would make data encrypted under the old one unreadable.
func loadSecrets(path string, getenv func(string) string, generate bool, freshDatabase func() error) (Secrets, bool, error) {
	stored, err := readEnvFile(path)
	if err != nil {
		return Secrets{}, false, err
	}
	_, statErr := os.Stat(path)
	fresh := errors.Is(statErr, os.ErrNotExist)
	if statErr != nil && !fresh {
		return Secrets{}, false, fmt.Errorf("read secrets: %w", statErr)
	}
	if !generate && fresh {
		return Secrets{}, false, fmt.Errorf("%s does not exist: start Tokamak Lite once so it initializes its secrets, then retry", path)
	}
	var missing []string
	for _, spec := range secretSpecs {
		if getenv(spec.name) == "" && stored[spec.name] == "" {
			missing = append(missing, spec.name)
		}
	}
	if !fresh && len(missing) > 0 {
		return Secrets{}, false, fmt.Errorf("%s exists but lacks %s; restore them from your backup (or set them as environment variables). Tokamak Lite does not generate new keys for an existing install, because data encrypted with the old keys would become unreadable", path, strings.Join(missing, ", "))
	}
	if fresh && len(missing) > 0 {
		// About to generate keys: only for a database confirmed new. This
		// runs under the secrets lock, so the decision and the generation
		// see the same state of lite.env.
		if freshDatabase == nil {
			return Secrets{}, false, fmt.Errorf("%s does not exist and no database check was given: refusing to generate keys", path)
		}
		if err := freshDatabase(); err != nil {
			return Secrets{}, false, err
		}
	}
	var s Secrets
	changed := false
	for _, spec := range secretSpecs {
		field := spec.get(&s)
		switch {
		case getenv(spec.name) != "":
			// Only an empty value is absent. Anything else, whitespace
			// included, is the operator's value and goes to validation as is.
			*field = getenv(spec.name)
		case stored[spec.name] != "":
			*field = stored[spec.name]
		default:
			v, err := spec.gen()
			if err != nil {
				return Secrets{}, false, fmt.Errorf("generate %s: %w", spec.name, err)
			}
			*field = v
			stored[spec.name] = v
			changed = true
		}
	}
	if err := s.validate(); err != nil {
		return Secrets{}, false, err
	}
	// A fresh install always publishes the file, even with every secret
	// supplied externally and nothing generated (only the header is
	// written): its existence is what marks the install as initialized, so
	// a later start that loses an external key fails instead of generating.
	if changed || fresh {
		if err := writeEnvFile(path, stored); err != nil {
			return Secrets{}, false, err
		}
	}
	return s, fresh, nil
}

// lockFile takes an exclusive kernel lock (flock on Linux) on a stable
// lock file, waiting up to lockWait for another holder, and returns the
// release function. The file itself is never deleted: ownership lives in the
// open descriptor, so a crashed holder's lock disappears with its process
// and no stale-lock recovery is needed.
func lockFile(path string) (func(), error) {
	if err := mkdirDurable(filepath.Dir(path)); err != nil {
		return nil, err
	}
	f, err := os.OpenFile(path, os.O_CREATE|os.O_RDWR|secretOpenFlags, 0o600) //nolint:gosec // G304: the lock path inside the validated data directory
	if err != nil {
		return nil, fmt.Errorf("lock secrets: %s must be a regular file: %w", path, err)
	}
	if err := requireRegular(f, path); err != nil {
		_ = f.Close()
		return nil, err
	}
	deadline := time.Now().Add(lockWait)
	for {
		err := tryLock(f)
		if err == nil {
			// Closing the descriptor releases the lock.
			return func() { _ = f.Close() }, nil
		}
		if time.Now().After(deadline) {
			_ = f.Close()
			return nil, fmt.Errorf("lock secrets: another process has held %s for %s: %w", path, lockWait, err)
		}
		time.Sleep(20 * time.Millisecond)
	}
}

// Fingerprint identifies the secret set without revealing it: hex SHA-256
// over every secret as name=value lines, sorted by name.
func (s Secrets) Fingerprint() string {
	lines := make([]string, 0, len(secretSpecs))
	for _, spec := range secretSpecs {
		lines = append(lines, spec.name+"="+*spec.get(&s))
	}
	sort.Strings(lines)
	h := sha256.New()
	for _, l := range lines {
		h.Write([]byte(l))
		h.Write([]byte{10})
	}
	return hex.EncodeToString(h.Sum(nil))
}

// bearerToken68 is the RFC 6750 b64token / token68 alphabet.
var bearerToken68 = regexp.MustCompile(`^[A-Za-z0-9._~+/-]+=*$`)

// maxSecretLength bounds every secret; generated ones are 64 to 88
// characters.
const maxSecretLength = 512

// validate checks every secret against what its consumer accepts, before
// lite.env is published or the database is claimed for this keyring: a
// value that passes here but fails downstream would otherwise be pinned to
// the database. Every secret is 32 to 512 printable ASCII characters with
// no whitespace (the env file, the services' env loaders and, for the
// service token, an HTTP Authorization header all need that).
func (s Secrets) validate() error {
	for _, spec := range secretSpecs {
		v := *spec.get(&s)
		if len(v) < 32 || len(v) > maxSecretLength {
			return fmt.Errorf("%s must be 32 to %d characters", spec.name, maxSecretLength)
		}
		for i := 0; i < len(v); i++ {
			// Visible ASCII only: no space, control character or non-ASCII
			// byte. For the service token this is the HTTP token68 /
			// header-value safe set it travels in as a bearer credential.
			if v[i] < 0x21 || v[i] > 0x7e {
				return fmt.Errorf("%s must contain only visible ASCII characters (no spaces, control characters or non-ASCII)", spec.name)
			}
		}
	}
	// Core sends the service token as an HTTP Bearer credential, whose
	// grammar is RFC 6750 token68.
	if !bearerToken68.MatchString(s.ServiceToken) {
		return errors.New("TOKAMAK_LITE_SERVICE_TOKEN must be a Bearer token: letters, digits and - . _ ~ + /, optionally ending in =")
	}
	key, err := base64.StdEncoding.DecodeString(s.DelegationPrivateKey)
	// The key is seed || public key: rebuild it from the seed and require
	// the whole value to match, so a public half that does not belong to
	// the seed (or 64 random bytes) is refused rather than signing tokens
	// nobody can verify.
	if err != nil || len(key) != ed25519.PrivateKeySize ||
		!bytes.Equal(ed25519.NewKeyFromSeed(key[:ed25519.SeedSize]), key) {
		return errors.New("TOKAMAK_LITE_DELEGATION_PRIVATE_KEY must be a base64 Ed25519 private key (64 bytes: seed followed by its public key)")
	}
	return nil
}

// requireRegular checks the opened file itself (fstat), so what is read is
// what was checked.
func requireRegular(f *os.File, path string) error {
	info, err := f.Stat()
	if err != nil {
		return fmt.Errorf("stat %s: %w", path, err)
	}
	if !info.Mode().IsRegular() {
		return fmt.Errorf("%s is not a regular file (%s): the secrets must be regular files inside the data directory", path, info.Mode().Type())
	}
	return nil
}

func readEnvFile(path string) (map[string]string, error) {
	out := map[string]string{}
	// Used by startup and by the user command alike: never follows a
	// symlink, never blocks on a FIFO, and reads only a regular file.
	f, err := os.OpenFile(path, os.O_RDONLY|secretOpenFlags, 0) //nolint:gosec // G304: lite.env inside the validated data directory
	if errors.Is(err, os.ErrNotExist) {
		return out, nil
	}
	if err != nil {
		return nil, fmt.Errorf("read secrets: %s must be a regular file inside the data directory: %w", path, err)
	}
	defer f.Close()
	if err := requireRegular(f, path); err != nil {
		return nil, err
	}
	// The keys stay private even when the file was restored by hand.
	if info, err := f.Stat(); err == nil && checkPrivateMode && info.Mode().Perm()&0o077 != 0 {
		return nil, fmt.Errorf("%s is readable or writable by group or others (mode %04o): restrict it with `chmod 600 %s` (and keep its owner the user Tokamak Lite runs as), then start again", path, info.Mode().Perm(), path)
	}
	sc := bufio.NewScanner(f)
	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		k, v, ok := strings.Cut(line, "=")
		if ok {
			out[strings.TrimSpace(k)] = strings.TrimSpace(v)
		}
	}
	return out, sc.Err()
}

// mkdirDurable creates dir and any missing ancestors, from the nearest
// existing ancestor down, syncing each parent after creating its child so
// every new directory entry survives a power loss (a no-op on Windows).
func mkdirDurable(dir string) error {
	dir = filepath.Clean(dir)
	var missing []string
	for d := dir; ; {
		info, err := os.Stat(d)
		if err == nil {
			if !info.IsDir() {
				return fmt.Errorf("create directory %s: %s is not a directory", dir, d)
			}
			break
		}
		if !errors.Is(err, os.ErrNotExist) {
			return fmt.Errorf("create directory %s: %w", dir, err)
		}
		missing = append(missing, d)
		parent := filepath.Dir(d)
		if parent == d {
			break
		}
		d = parent
	}
	for i := len(missing) - 1; i >= 0; i-- {
		d := missing[i]
		if err := os.Mkdir(d, 0o700); err != nil && !errors.Is(err, os.ErrExist) {
			return fmt.Errorf("create directory %s: %w", d, err)
		}
		if err := syncDirFn(filepath.Dir(d)); err != nil {
			return fmt.Errorf("sync %s: %w", filepath.Dir(d), err)
		}
	}
	return nil
}

// writeEnvFile publishes the secrets atomically and durably: a synced
// temporary file, a rename, then a sync of the directory so the rename
// itself survives a power loss.
func writeEnvFile(path string, values map[string]string) error {
	if err := mkdirDurable(filepath.Dir(path)); err != nil {
		return err
	}
	keys := make([]string, 0, len(values))
	for k := range values {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	var b strings.Builder
	b.WriteString("# Generated by Tokamak Lite on first boot. Back this file up with the database:\n")
	b.WriteString("# losing it signs everyone out and makes stored provider keys unreadable.\n")
	for _, k := range keys {
		fmt.Fprintf(&b, "%s=%s\n", k, values[k])
	}
	// A unique temporary name, published with an atomic rename.
	f, err := os.CreateTemp(filepath.Dir(path), filepath.Base(path)+".*.tmp")
	if err != nil {
		return fmt.Errorf("write secrets: %w", err)
	}
	tmp := f.Name()
	_, werr := f.WriteString(b.String())
	if werr == nil {
		werr = f.Chmod(0o600)
	}
	if werr == nil {
		werr = f.Sync()
	}
	if cerr := f.Close(); werr == nil {
		werr = cerr
	}
	if werr == nil {
		werr = os.Rename(tmp, path)
	}
	if werr != nil {
		_ = os.Remove(tmp)
		return fmt.Errorf("write secrets: %w", werr)
	}
	if err := syncDirFn(filepath.Dir(path)); err != nil {
		return fmt.Errorf("write secrets: sync directory: %w", err)
	}
	return nil
}
