package launcher

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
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
func (s *Supervisor) Bootstrap(ctx context.Context) error {
	for _, dir := range []string{"capture", "media", "usage-journal"} {
		if err := os.MkdirAll(filepath.Join(s.cfg.DataDir, dir), 0o700); err != nil {
			return fmt.Errorf("create data directory: %w", err)
		}
	}
	s.logger.Printf("database %s", redactDSN(s.cfg.DatabaseURL))
	deadline := time.Now().Add(s.cfg.StartTimeout)
	for attempt := 1; ; attempt++ {
		err := s.localUser(ctx, nil, nil, "migrate")
		if err == nil {
			break
		}
		if time.Now().After(deadline) {
			return fmt.Errorf("auth schema migration did not succeed before TOKAMAK_LITE_START_TIMEOUT: %w", err)
		}
		if attempt == 1 {
			s.logger.Printf("waiting for the database: %v", err)
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(2 * time.Second):
		}
	}
	if err := s.localUser(ctx, map[string]string{"TOKAMAK_LOCAL_SERVICE_TOKEN": s.sec.ServiceToken}, nil,
		"seed-service-token", "--name", "tokamak-core", "--audience", "tokamak-auth",
		"--scopes", "provider:read,provider:write,api_keys:system:issue", "--ttl", "87600h"); err != nil {
		return fmt.Errorf("register core's service token: %w", err)
	}
	if s.cfg.AdminEmail != "" {
		if err := s.localUser(ctx, map[string]string{"TOKAMAK_LOCAL_USER_PASSWORD": s.cfg.AdminPassword}, nil,
			"set-password", "--email", s.cfg.AdminEmail, "--name", s.cfg.AdminName,
			"--create", "--if-missing", "--platform-owner"); err != nil {
			return fmt.Errorf("create the administrator: %w", err)
		}
	}
	return nil
}

// localUser runs the auth-local-user command with the auth database settings.
func (s *Supervisor) localUser(ctx context.Context, extra map[string]string, stdin io.Reader, args ...string) error {
	cmd := exec.CommandContext(ctx, filepath.Join(s.cfg.BinDir, "auth-local-user"), args...)
	cmd.Env = LocalUserEnviron(s.cfg, s.sec, os.Environ(), extra)
	cmd.Stdin = stdin
	var buf bytes.Buffer
	cmd.Stdout = &buf
	cmd.Stderr = &buf
	err := cmd.Run()
	for _, line := range bytes.Split(bytes.TrimSpace(buf.Bytes()), []byte("\n")) {
		if len(line) > 0 && err == nil {
			s.logger.Printf("auth-local-user: %s", line)
		}
	}
	if err != nil {
		return fmt.Errorf("%w: %s", err, bytes.TrimSpace(buf.Bytes()))
	}
	return nil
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
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return err
	}
	cmd.Stderr = cmd.Stdout
	if err := cmd.Start(); err != nil {
		return fmt.Errorf("start %s: %w", svc, err)
	}
	c := &child{name: string(svc), cmd: cmd, done: make(chan error, 1)}
	go s.pipe(stdout)
	go func() { c.done <- cmd.Wait() }()
	s.mu.Lock()
	s.children = append(s.children, c)
	s.mu.Unlock()
	s.logger.Printf("started %s (pid %d)", svc, cmd.Process.Pid)
	return nil
}

// pipe forwards a child's output line by line, so lines from different
// services never interleave mid-line. Services log JSON; it is passed on
// unchanged for log collectors.
func (s *Supervisor) pipe(r io.Reader) {
	sc := bufio.NewScanner(r)
	sc.Buffer(make([]byte, 64*1024), 1024*1024)
	for sc.Scan() {
		s.outMu.Lock()
		_, _ = s.out.Write(append(sc.Bytes(), '\n'))
		s.outMu.Unlock()
	}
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
// still running after grace.
func (s *Supervisor) Stop(grace time.Duration) {
	s.mu.Lock()
	children := append([]*child(nil), s.children...)
	s.mu.Unlock()
	for i := len(children) - 1; i >= 0; i-- {
		c := children[i]
		if c.cmd.Process != nil {
			_ = c.cmd.Process.Signal(syscall.SIGTERM)
		}
	}
	timer := time.NewTimer(grace)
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
