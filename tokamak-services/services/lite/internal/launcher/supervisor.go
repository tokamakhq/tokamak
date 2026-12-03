package launcher

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"time"
)

// child is one supervised service process.
type child struct {
	name string
	cmd  *exec.Cmd
	done chan error
}

// Supervisor starts the services in order and stops them together: if any
// one exits, the others are stopped and Run returns, so the container's
// restart policy restarts Lite as a whole rather than limping on.
type Supervisor struct {
	cfg    Config
	sec    Secrets
	logger *log.Logger
	out    io.Writer

	mu       sync.Mutex
	children []*child
	outMu    sync.Mutex
}

func NewSupervisor(cfg Config, sec Secrets, logger *log.Logger, out io.Writer) *Supervisor {
	return &Supervisor{cfg: cfg, sec: sec, logger: logger, out: out}
}

// Bootstrap prepares the database before any service starts: the auth
// schema (which every later step writes into), core's service token, and
// the first administrator. Each step is idempotent, so it runs on every boot.
// The whole of it, every subprocess included, must finish within
// TOKAMAK_LITE_START_TIMEOUT.
func (s *Supervisor) Bootstrap(parent context.Context) error {
	for _, dir := range []string{"capture", "media", "usage-journal"} {
		if err := mkdirDurable(filepath.Join(s.cfg.DataDir, dir)); err != nil {
			return err
		}
	}
	s.logger.Printf("database %s", describeDSN(s.cfg.DatabaseURL))
	ctx, cancel := context.WithTimeout(parent, s.cfg.StartTimeout)
	defer cancel()
	timedOut := func(step string, err error) error {
		if parent.Err() != nil {
			return parent.Err()
		}
		if ctx.Err() != nil {
			return fmt.Errorf("%s did not finish within TOKAMAK_LITE_START_TIMEOUT (%s): %w", step, s.cfg.StartTimeout, err)
		}
		return nil
	}
	// A database that already carries another keyring's claim is refused
	// before migrating, so this image's pending migrations never touch it.
	if err := s.checkKeyringBeforeMigrating(ctx, timedOut); err != nil {
		return err
	}
	for attempt := 1; ; attempt++ {
		err := s.localUser(ctx, nil, nil, "migrate")
		if err == nil {
			break
		}
		if terr := timedOut("auth schema migration", err); terr != nil {
			return terr
		}
		if attempt == 1 {
			s.logger.Printf("waiting for the database: %v", err)
		}
		select {
		case <-ctx.Done():
			return timedOut("auth schema migration", err)
		case <-time.After(dbRetryInterval):
		}
	}
	// The secrets lock covers launchers sharing a data volume, not launchers
	// sharing only the database. The database records which keyring it
	// belongs to (a SHA-256 fingerprint, never the secrets): the first
	// launcher claims it, and a launcher holding any other keyring is
	// refused before it writes anything encrypted.
	out, err := s.localUserOutput(ctx, nil, "claim-keyring", "--fingerprint", s.sec.Fingerprint())
	if err != nil {
		if terr := timedOut("claiming the database for this keyring", err); terr != nil {
			return terr
		}
		return fmt.Errorf("claim the database for this keyring: %w", err)
	}
	switch status := strings.TrimSpace(out); status {
	case "claimed":
	case "mismatch":
		return fmt.Errorf("the database belongs to a different set of secrets than %s (and any TOKAMAK_LITE_* secrets) provide: another Tokamak Lite install uses this database, or its secrets were lost or changed. Restore the lite.env (and external secrets) that belong to this database, or point this install at its own database", s.cfg.SecretsPath())
	default:
		return fmt.Errorf("claim the database for this keyring: unexpected answer %q from auth-local-user claim-keyring", status)
	}
	if err := s.localUser(ctx, map[string]string{"TOKAMAK_LOCAL_SERVICE_TOKEN": s.sec.ServiceToken}, nil,
		"seed-service-token", "--name", "tokamak-core", "--audience", "tokamak-auth",
		"--scopes", "provider:read,provider:write,api_keys:system:issue", "--ttl", "87600h"); err != nil {
		if terr := timedOut("registering core's service token", err); terr != nil {
			return terr
		}
		return fmt.Errorf("register core's service token: %w", err)
	}
	if s.cfg.AdminEmail == "" && s.cfg.AdminPassword != "" {
		// A leftover password is harmless only once auth's durable record
		// says the first administrator exists; until then it is a broken
		// first-start configuration, on every retry.
		out, err := s.localUserOutput(ctx, nil, "bootstrap-status")
		if err != nil {
			if terr := timedOut("checking the administrator bootstrap", err); terr != nil {
				return terr
			}
			return fmt.Errorf("check the administrator bootstrap: %w", err)
		}
		status := strings.TrimSpace(out)
		switch {
		case status == "complete":
			s.logger.Printf("ignoring TOKAMAK_LITE_ADMIN_PASSWORD without TOKAMAK_LITE_ADMIN_EMAIL: the first administrator already exists")
		case status == "none" || strings.HasPrefix(status, "pending "):
			return fmt.Errorf("TOKAMAK_LITE_ADMIN_PASSWORD is set without TOKAMAK_LITE_ADMIN_EMAIL and the first administrator has not been created (bootstrap %s): set both", status)
		default:
			return fmt.Errorf("check the administrator bootstrap: unexpected answer %q", status)
		}
	}
	if s.cfg.AdminEmail != "" {
		// The first administrator is created once. auth-local-user records
		// completion in the auth database with the account, and every later
		// boot is a no-op, even if all local accounts were deleted since, so
		// credentials left in the environment never recreate a retired
		// owner. Later owners are an explicit `tokamak-lite user` operation.
		//
		// The password may be absent after the first start: bootstrap-admin
		// then succeeds when its completion record exists and fails asking
		// for a password when it does not, so a fresh install with an empty
		// password is refused rather than started without an owner.
		extra := map[string]string{}
		if s.cfg.AdminPassword != "" {
			extra["TOKAMAK_LOCAL_USER_PASSWORD"] = s.cfg.AdminPassword
		}
		if err := s.localUser(ctx, extra, nil,
			"bootstrap-admin", "--email", s.cfg.AdminEmail, "--name", s.cfg.AdminName); err != nil {
			if terr := timedOut("creating the administrator", err); terr != nil {
				return terr
			}
			if s.cfg.AdminPassword == "" {
				return fmt.Errorf("the first administrator has not been created and TOKAMAK_LITE_ADMIN_PASSWORD is empty: set it for the first start (it can be removed afterwards): %w", err)
			}
			return fmt.Errorf("create the administrator: %w", err)
		}
	}
	return nil
}

// checkKeyringBeforeMigrating waits for the database, asks install-status
// and, for an initialized database, runs the read-only check-keyring:
// `mismatch` refuses; `match` and `none` continue; a check-keyring failure
// (an older schema without the claim table, migrated below) continues. The
// atomic claim-keyring after migrate stays the authoritative step.
func (s *Supervisor) checkKeyringBeforeMigrating(ctx context.Context, timedOut func(string, error) error) error {
	var status string
	for attempt := 1; ; attempt++ {
		out, err := s.localUserOutput(ctx, nil, "install-status")
		if err == nil {
			status = strings.TrimSpace(out)
			break
		}
		if terr := timedOut("checking the database", err); terr != nil {
			return terr
		}
		if attempt == 1 {
			s.logger.Printf("waiting for the database: %v", err)
		}
		select {
		case <-ctx.Done():
			return timedOut("checking the database", err)
		case <-time.After(dbRetryInterval):
		}
	}
	switch status {
	case "fresh":
		return nil
	case "initialized":
	default:
		return fmt.Errorf("check the database: unexpected answer %q from auth-local-user install-status", status)
	}
	out, err := s.localUserOutput(ctx, nil, "check-keyring", "--fingerprint", s.sec.Fingerprint())
	if err != nil {
		if terr := timedOut("checking the database's keyring", err); terr != nil {
			return terr
		}
		return nil // not migrated to the claim table yet: claimed after migrate
	}
	switch answer := strings.TrimSpace(out); answer {
	case "match", "none":
		return nil
	case "mismatch":
		return fmt.Errorf("the database belongs to a different set of secrets than %s (and any TOKAMAK_LITE_* secrets) provide: another Tokamak Lite install uses this database, or its secrets were lost or changed. Nothing was migrated. Restore the lite.env (and external secrets) that belong to this database, or point this install at its own database", s.cfg.SecretsPath())
	default:
		return fmt.Errorf("check the database's keyring: unexpected answer %q from auth-local-user check-keyring", answer)
	}
}

// localUser runs the auth-local-user command with the auth database settings.
// ctx bounds it: on expiry the process is killed.
func (s *Supervisor) localUser(ctx context.Context, extra map[string]string, stdin io.Reader, args ...string) error {
	_, err := s.runLocalUser(ctx, extra, stdin, true, args...)
	return err
}

// localUserOutput runs auth-local-user and returns its standard output.
func (s *Supervisor) localUserOutput(ctx context.Context, extra map[string]string, args ...string) (string, error) {
	return s.runLocalUser(ctx, extra, nil, false, args...)
}

func (s *Supervisor) runLocalUser(ctx context.Context, extra map[string]string, stdin io.Reader, logOutput bool, args ...string) (string, error) {
	var logger *log.Logger
	if logOutput {
		logger = s.logger
	}
	return runAuthLocalUser(ctx, s.cfg.BinDir, LocalUserEnviron(s.cfg, s.sec, os.Environ(), extra), stdin, logger, args...)
}

// runAuthLocalUser runs auth-local-user with env and returns its standard
// output. A non-nil logger receives its output lines on success.
func runAuthLocalUser(ctx context.Context, binDir string, env []string, stdin io.Reader, logger *log.Logger, args ...string) (string, error) {
	cmd := exec.CommandContext(ctx, filepath.Join(binDir, "auth-local-user"), args...)
	cmd.Env = env
	cmd.Stdin = stdin
	// Return even if a stray descendant keeps the output pipe open.
	cmd.WaitDelay = 5 * time.Second
	// Standard output is the command's answer; errors go to stderr. Both
	// are reported on failure.
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	err := cmd.Run()
	if err != nil {
		combined := bytes.TrimSpace(append(append([]byte{}, stdout.Bytes()...), stderr.Bytes()...))
		return "", fmt.Errorf("%w: %s", err, combined)
	}
	if logger != nil {
		for _, b := range [][]byte{stdout.Bytes(), stderr.Bytes()} {
			for _, line := range bytes.Split(bytes.TrimSpace(b), []byte("\n")) {
				if len(line) > 0 {
					logger.Printf("auth-local-user: %s", line)
				}
			}
		}
	}
	return stdout.String(), nil
}

// VerifyKeyring checks, without claiming anything, that the database
// belongs to sec: `auth-local-user check-keyring --fingerprint F` prints
// `match`, `mismatch` or `none` (no claim yet). Only `match` passes.
func VerifyKeyring(ctx context.Context, cfg Config, sec Secrets) error {
	out, err := runAuthLocalUser(ctx, cfg.BinDir, LocalUserEnviron(cfg, sec, os.Environ(), nil), nil, nil,
		"check-keyring", "--fingerprint", sec.Fingerprint())
	if err != nil {
		return fmt.Errorf("check that the database belongs to this install: %w", err)
	}
	switch status := strings.TrimSpace(out); status {
	case "match":
		return nil
	case "mismatch":
		return fmt.Errorf("the database belongs to a different set of secrets than %s (and any TOKAMAK_LITE_* secrets) provide; refusing to change accounts in it", cfg.SecretsPath())
	case "none":
		return errors.New("the database has not been claimed by a Tokamak Lite install yet; start Tokamak Lite once, then retry")
	default:
		return fmt.Errorf("check that the database belongs to this install: unexpected answer %q from auth-local-user check-keyring", status)
	}
}

// RunUserCommand forwards a `tokamak-lite user` command to auth-local-user,
// only after VerifyKeyring confirms the database belongs to these secrets.
// password, when set, is passed as TOKAMAK_LOCAL_USER_PASSWORD.
func RunUserCommand(ctx context.Context, cfg Config, sec Secrets, args []string, password string, stdin io.Reader, stdout, stderr io.Writer) error {
	if err := VerifyKeyring(ctx, cfg, sec); err != nil {
		return err
	}
	extra := map[string]string{}
	if password != "" {
		extra["TOKAMAK_LOCAL_USER_PASSWORD"] = password
	}
	cmd := exec.CommandContext(ctx, filepath.Join(cfg.BinDir, "auth-local-user"), args...)
	cmd.Env = LocalUserEnviron(cfg, sec, os.Environ(), extra)
	cmd.Stdin, cmd.Stdout, cmd.Stderr = stdin, stdout, stderr
	return cmd.Run()
}

// dbRetryInterval is the pause between attempts while the database is not
// reachable yet.
var dbRetryInterval = 2 * time.Second

// RequireFreshInstall is the check LoadSecrets runs, under its lock, before
// it would generate secrets (no lite.env and at least one secret not
// supplied externally). It asks auth,
// with the database settings only, whether this database already belongs to
// an install: `auth-local-user install-status` prints `fresh` or
// `initialized`. Generating new keys for an initialized database would make
// everything encrypted with the lost keys unreadable, so that is refused.
// The database may still be starting: attempts repeat until
// TOKAMAK_LITE_START_TIMEOUT.
func RequireFreshInstall(parent context.Context, cfg Config, logger *log.Logger) error {
	ctx, cancel := context.WithTimeout(parent, cfg.StartTimeout)
	defer cancel()
	var env []string
	for _, kv := range LocalUserEnviron(cfg, Secrets{}, os.Environ(), nil) {
		if !strings.HasPrefix(kv, "TOKAMAK_AUTH_ENCRYPTION_SECRET=") {
			env = append(env, kv)
		}
	}
	for attempt := 1; ; attempt++ {
		out, err := runAuthLocalUser(ctx, cfg.BinDir, env, nil, nil, "install-status")
		if err == nil {
			switch status := strings.TrimSpace(out); status {
			case "fresh":
				return nil
			case "initialized":
				return fmt.Errorf("%s is missing, but the database already belongs to a Tokamak Lite install: refusing to generate new keys, which would make its stored credentials unreadable. Restore lite.env from your backup of the data volume, or supply every secret as its TOKAMAK_LITE_* variable, then start again", cfg.SecretsPath())
			default:
				return fmt.Errorf("check whether the database is new: unexpected answer %q from auth-local-user install-status", status)
			}
		}
		if parent.Err() != nil {
			return parent.Err()
		}
		if ctx.Err() != nil {
			return fmt.Errorf("could not check whether the database is new within TOKAMAK_LITE_START_TIMEOUT (%s): %w", cfg.StartTimeout, err)
		}
		if attempt == 1 {
			logger.Printf("waiting for the database: %v", err)
		}
		select {
		case <-ctx.Done():
		case <-time.After(dbRetryInterval):
		}
	}
}

// Start launches auth and core, waits for both, then the gateway. Core
// verifies delegation tokens against the gateway's JWKS, which it fetches
// lazily, so the gateway may come up after it.
func (s *Supervisor) Start(ctx context.Context) error {
	if err := s.spawn(Auth); err != nil {
		return err
	}
	if err := s.spawn(Core); err != nil {
		return err
	}
	if err := s.waitHealthy(ctx, "auth", local(AuthPort)+"/healthz"); err != nil {
		return err
	}
	if err := s.waitHealthy(ctx, "core", local(CorePort)+"/healthz"); err != nil {
		return err
	}
	if err := s.spawn(Gateway); err != nil {
		return err
	}
	return s.waitHealthy(ctx, "gateway", local(GatewayPort)+"/healthz")
}

func (s *Supervisor) spawn(svc Service) error {
	env, ignored := Environ(svc, s.cfg, s.sec, os.Environ())
	for _, k := range ignored {
		s.logger.Printf("%s: ignoring %s; Tokamak Lite sets it", svc, k)
	}
	cmd := exec.Command(filepath.Join(s.cfg.BinDir, string(svc)))
	cmd.Env = env
	cmd.Dir = s.cfg.BinDir
	// exec copies the child's output into the writer until EOF, and Wait
	// returns only after that copy finishes, so the pipe is always drained
	// and the last lines are not lost.
	w := s.lineWriter(svc)
	cmd.Stdout = w
	cmd.Stderr = w
	if err := cmd.Start(); err != nil {
		return fmt.Errorf("start %s: %w", svc, err)
	}
	c := &child{name: string(svc), cmd: cmd, done: make(chan error, 1)}
	go func() {
		err := cmd.Wait()
		w.Flush()
		c.done <- err
	}()
	s.mu.Lock()
	s.children = append(s.children, c)
	s.mu.Unlock()
	s.logger.Printf("started %s (pid %d)", svc, cmd.Process.Pid)
	return nil
}

// maxLine is the longest log record forwarded. A longer one is discarded
// through its newline and replaced by one structured notice, so a record
// never reaches the output in pieces.
const maxLine = 1 << 20

// LineWriter forwards one child's output a whole line at a time, so records
// from different services never interleave. Services log JSON; it is passed
// on unchanged for log collectors. Write never fails or blocks on the
// child's account, so the child never stalls on a full pipe.
type LineWriter struct {
	service string
	mu      sync.Mutex
	buf     []byte
	dropped int // >0 while discarding an oversized record
	out     io.Writer
	outMu   *sync.Mutex
}

// NewLineWriter forwards service's output to out, serializing whole lines
// with outMu, which every writer sharing out must share.
func NewLineWriter(service string, out io.Writer, outMu *sync.Mutex) *LineWriter {
	return &LineWriter{service: service, out: out, outMu: outMu}
}

func (s *Supervisor) lineWriter(svc Service) *LineWriter {
	return NewLineWriter(string(svc), s.out, &s.outMu)
}

func (w *LineWriter) Write(p []byte) (int, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	n := len(p)
	for len(p) > 0 {
		i := bytes.IndexByte(p, '\n')
		if w.dropped > 0 {
			if i < 0 {
				w.dropped += len(p)
				break
			}
			w.dropped += i
			w.notice()
			p = p[i+1:]
			continue
		}
		if i < 0 {
			if len(w.buf)+len(p) > maxLine {
				w.dropped = len(w.buf) + len(p)
				w.buf = w.buf[:0]
			} else {
				w.buf = append(w.buf, p...)
			}
			break
		}
		if len(w.buf)+i > maxLine {
			w.dropped = len(w.buf) + i
			w.buf = w.buf[:0]
			w.notice()
		} else {
			w.buf = append(w.buf, p[:i+1]...)
			w.emit(w.buf)
			w.buf = w.buf[:0]
		}
		p = p[i+1:]
	}
	if len(w.buf) == 0 && cap(w.buf) > 64*1024 {
		w.buf = nil
	}
	return n, nil
}

// Flush forwards an unterminated last line, or the notice for a record that
// was being discarded.
func (w *LineWriter) Flush() {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.dropped > 0 {
		w.notice()
	}
	if len(w.buf) > 0 {
		w.emit(append(w.buf, '\n'))
		w.buf = w.buf[:0]
	}
}

// notice reports a discarded record as one JSON line and ends discarding.
func (w *LineWriter) notice() {
	line, _ := json.Marshal(struct {
		Level   string `json:"level"`
		Service string `json:"service"`
		Message string `json:"message"`
		Bytes   int    `json:"bytes"`
	}{"warn", w.service, "tokamak-lite: dropped oversized log line", w.dropped})
	w.emit(append(line, '\n'))
	w.dropped = 0
}

func (w *LineWriter) emit(b []byte) {
	w.outMu.Lock()
	_, _ = w.out.Write(b)
	w.outMu.Unlock()
}

func (s *Supervisor) waitHealthy(ctx context.Context, name, url string) error {
	client := &http.Client{Timeout: 2 * time.Second}
	deadline := time.Now().Add(s.cfg.StartTimeout)
	for {
		if err := s.exited(); err != nil {
			return err
		}
		req, _ := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
		if resp, err := client.Do(req); err == nil {
			_ = resp.Body.Close()
			if resp.StatusCode == http.StatusOK {
				s.logger.Printf("%s is healthy", name)
				return nil
			}
		}
		if time.Now().After(deadline) {
			return fmt.Errorf("%s did not become healthy within %s", name, s.cfg.StartTimeout)
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(500 * time.Millisecond):
		}
	}
}

// exited reports a child that has already stopped.
func (s *Supervisor) exited() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, c := range s.children {
		select {
		case err := <-c.done:
			c.done <- err // keep it observable for Wait
			return fmt.Errorf("%s exited during start-up: %v", c.name, err)
		default:
		}
	}
	return nil
}

// Wait blocks until a child exits or ctx ends, and reports which.
func (s *Supervisor) Wait(ctx context.Context) error {
	s.mu.Lock()
	children := append([]*child(nil), s.children...)
	s.mu.Unlock()
	exited := make(chan error, len(children))
	for _, c := range children {
		go func(c *child) {
			err := <-c.done
			c.done <- err
			exited <- fmt.Errorf("%s exited: %v", c.name, err)
		}(c)
	}
	select {
	case <-ctx.Done():
		return nil
	case err := <-exited:
		return err
	}
}

// Stop signals every child with SIGTERM, newest first, and kills whatever is
// still running at deadline.
func (s *Supervisor) Stop(deadline time.Time) {
	s.mu.Lock()
	children := append([]*child(nil), s.children...)
	s.mu.Unlock()
	for i := len(children) - 1; i >= 0; i-- {
		c := children[i]
		if c.cmd.Process != nil {
			_ = c.cmd.Process.Signal(syscall.SIGTERM)
		}
	}
	timer := time.NewTimer(time.Until(deadline))
	defer timer.Stop()
	for _, c := range children {
		select {
		case err := <-c.done:
			c.done <- err
		case <-timer.C:
			for _, k := range children {
				if k.cmd.Process != nil {
					_ = k.cmd.Process.Kill()
				}
			}
			return
		}
	}
}

// ErrStopped is returned by Run when the launcher was asked to stop.
var ErrStopped = errors.New("stopped")
