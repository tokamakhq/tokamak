// Command tokamak-lite runs Tokamak Lite: one container with the gateway,
// core and auth services, the customer app on TOKAMAK_LITE_WEB_PORT and the
// platform console on TOKAMAK_LITE_ADMIN_PORT, against one PostgreSQL.
//
//	tokamak-lite                       run everything (the container default)
//	tokamak-lite user set-password --email a@b.c [--name N] [--create] [--platform-owner]
//
// The user command sets a local password (read from stdin, or from
// TOKAMAK_LOCAL_USER_PASSWORD) for an existing or new account. Run it inside
// the running container: docker compose -f infra/docker/tokamak/compose.lite.yml exec -T tokamak-lite tokamak-lite user ...
package main

import (
	"context"
	"errors"
	"fmt"
	"log"
	"net/http"
	"os"
	"os/signal"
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

// Shutdown budget. Everything fits in shutdownBudget, which is below the
// Compose stop_grace_period (60s): HTTP draining may use at most httpDrain,
// and the children get whatever remains (at least 15 seconds).
const (
	shutdownBudget = 40 * time.Second
	httpDrain      = 25 * time.Second
)

// loadForUser reads the configuration and the already-initialized secrets
// for the user command, which never generates secrets.
func loadForUser() (launcher.Config, launcher.Secrets, error) {
	cfg, err := launcher.LoadConfig(launcher.Getenv)
	if err != nil {
		return launcher.Config{}, launcher.Secrets{}, err
	}
	sec, err := launcher.ReadSecrets(cfg.SecretsPath(), launcher.Getenv)
	return cfg, sec, err
}

// user forwards to auth-local-user with the auth database settings.
func user(args []string) error {
	if len(args) == 0 || args[0] != "set-password" {
		return errors.New("usage: tokamak-lite user set-password --email EMAIL [--name NAME] [--create] [--platform-owner]")
	}
	cfg, sec, err := loadForUser()
	if err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	return launcher.RunUserCommand(ctx, cfg, sec, args, os.Getenv("TOKAMAK_LOCAL_USER_PASSWORD"), os.Stdin, os.Stdout, os.Stderr)
}

func run(logger *log.Logger) error {
	cfg, err := launcher.LoadConfig(launcher.Getenv)
	if err != nil {
		return err
	}
	logger.Printf("customer app %s (port %d), console %s (port %d), environment %s",
		cfg.PublicURL, cfg.WebPort, cfg.AdminPublicURL, cfg.AdminPort, cfg.Environment)

	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()

	// Keys are generated only for a database that is confirmed new: a lost
	// lite.env in front of an existing database must not get fresh keys.
	// LoadSecrets asks under its lock, only when it would generate.
	sec, err := launcher.LoadSecrets(cfg.SecretsPath(), launcher.Getenv, func() error {
		return launcher.RequireFreshInstall(ctx, cfg, logger)
	})
	if err != nil {
		return err
	}

	// Served directories must not expose the data directory.
	if err := launcher.CheckStaticRoots(cfg, os.Environ()); err != nil {
		return err
	}
	sup := launcher.NewSupervisor(cfg, sec, logger, os.Stdout)
	if err := sup.Bootstrap(ctx); err != nil {
		return err
	}

	// The front doors start before the services so a probe gets a clear
	// "starting" answer rather than a refused connection.
	api := launcher.NewGatewayProxy(fmt.Sprintf("http://127.0.0.1:%d", launcher.GatewayPort), cfg.TrustedProxies)
	web, err := launcher.WebSite(cfg.WebRoot, cfg.DocsRoot).Handler(api)
	if err != nil {
		return err
	}
	admin, err := launcher.AdminSite(cfg.AdminRoot).Handler(api)
	if err != nil {
		return err
	}
	servers := []*http.Server{
		launcher.NewServer(cfg.WebPort, web),
		launcher.NewServer(cfg.AdminPort, admin),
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
		deadline := time.Now().Add(shutdownBudget)
		drain, cancel := context.WithDeadline(context.Background(), time.Now().Add(httpDrain))
		defer cancel()
		// Both listeners drain together, and the children stop only after
		// both are done (or the drain budget ran out).
		launcher.ShutdownServers(drain, servers)
		sup.Stop(deadline)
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
