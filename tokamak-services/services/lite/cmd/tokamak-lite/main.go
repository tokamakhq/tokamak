// Command tokamak-lite runs Tokamak Lite: one container with the gateway,
// core and auth services, the customer app on TOKAMAK_LITE_WEB_PORT and the
// platform console on TOKAMAK_LITE_ADMIN_PORT, against one PostgreSQL.
//
//	tokamak-lite                       run everything (the container default)
//	tokamak-lite user set-password --email a@b.c [--name N] [--create] [--platform-owner]
//
// The user command sets a local password (read from stdin, or from
// TOKAMAK_LOCAL_USER_PASSWORD) for an existing or new account. Run it inside
// the running container: docker exec -i tokamak-lite tokamak-lite user ...
package main

import (
	"context"
	"errors"
	"fmt"
	"log"
	"net/http"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"syscall"
	"time"

	"tokamak/lite/internal/launcher"
)

func main() {
	logger := log.New(os.Stderr, "tokamak-lite: ", log.LstdFlags|log.LUTC)
	if len(os.Args) > 1 && os.Args[1] == "user" {
		if err := user(os.Args[2:]); err != nil {
			fmt.Fprintln(os.Stderr, "tokamak-lite user:", err)
			os.Exit(1)
		}
		return
	}
	if len(os.Args) > 1 && os.Args[1] != "run" {
		fmt.Fprintln(os.Stderr, "usage: tokamak-lite [run] | tokamak-lite user set-password --email EMAIL [--name NAME] [--create] [--platform-owner]")
		os.Exit(2)
	}
	if err := run(logger); err != nil {
		logger.Printf("fatal: %v", err)
		os.Exit(1)
	}
}

func load() (launcher.Config, launcher.Secrets, error) {
	cfg, err := launcher.LoadConfig(launcher.Getenv)
	if err != nil {
		return launcher.Config{}, launcher.Secrets{}, err
	}
	sec, err := launcher.LoadSecrets(cfg.SecretsPath(), launcher.Getenv)
	if err != nil {
		return launcher.Config{}, launcher.Secrets{}, err
	}
	return cfg, sec, nil
}

// user forwards to auth-local-user with the auth database settings.
func user(args []string) error {
	if len(args) == 0 || args[0] != "set-password" {
		return errors.New("usage: tokamak-lite user set-password --email EMAIL [--name NAME] [--create] [--platform-owner]")
	}
	cfg, sec, err := load()
	if err != nil {
		return err
	}
	extra := map[string]string{}
	if v := os.Getenv("TOKAMAK_LOCAL_USER_PASSWORD"); v != "" {
		extra["TOKAMAK_LOCAL_USER_PASSWORD"] = v
	}
	cmd := exec.Command(filepath.Join(cfg.BinDir, "auth-local-user"), args...)
	cmd.Env = launcher.LocalUserEnviron(cfg, sec, os.Environ(), extra)
	cmd.Stdin, cmd.Stdout, cmd.Stderr = os.Stdin, os.Stdout, os.Stderr
	return cmd.Run()
}

func run(logger *log.Logger) error {
	cfg, sec, err := load()
	if err != nil {
		return err
	}
	logger.Printf("customer app %s (port %d), console %s (port %d), environment %s",
		cfg.PublicURL, cfg.WebPort, cfg.AdminPublicURL, cfg.AdminPort, cfg.Environment)

	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()

	sup := launcher.NewSupervisor(cfg, sec, logger, os.Stdout)
	if err := sup.Bootstrap(ctx); err != nil {
		return err
	}

	// The front doors start before the services so a probe gets a clear
	// "starting" answer rather than a refused connection.
	api := launcher.NewGatewayProxy(fmt.Sprintf("http://127.0.0.1:%d", launcher.GatewayPort))
	servers := []*http.Server{
		launcher.NewServer(cfg.WebPort, launcher.WebSite(cfg.WebRoot, cfg.DocsRoot).Handler(api)),
		launcher.NewServer(cfg.AdminPort, launcher.AdminSite(cfg.AdminRoot).Handler(api)),
	}
	serveErr := make(chan error, len(servers))
	for _, srv := range servers {
		go func(srv *http.Server) {
			if err := srv.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
				serveErr <- fmt.Errorf("listen %s: %w", srv.Addr, err)
			}
		}(srv)
	}

	defer func() {
		shutdown, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		for _, srv := range servers {
			_ = srv.Shutdown(shutdown)
		}
		sup.Stop(25 * time.Second)
		logger.Printf("stopped")
	}()

	if err := sup.Start(ctx); err != nil {
		return err
	}
	logger.Printf("ready: open %s", cfg.PublicURL)

	waitErr := make(chan error, 1)
	go func() { waitErr <- sup.Wait(ctx) }()
	select {
	case <-ctx.Done():
		logger.Printf("shutting down")
		return nil
	case err := <-serveErr:
		return err
	case err := <-waitErr:
		if err == nil {
			return nil
		}
		return err
	}
}
