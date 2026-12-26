// Command notmuch-mcp is an MCP server that searches and reads email in a
// notmuch index, asks the host to synchronize it, sends email over SMTP, and
// moves email to the trash, or deletes it for good, over IMAP.
// Sending and moving take two steps: prepare a complete preview, then do it
// after the user approves.
package main

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/ricardoalcantara/notmuch-mcp/internal/config"
	"github.com/ricardoalcantara/notmuch-mcp/internal/server"
)

// version is set by the release build.
var version = "dev"

const usage = `usage: notmuch-mcp [command]

Without a command, runs the server. It is configured by environment variables; see the README.

commands:
  health    exit with 0 if the server on this machine is healthy
  version   print the version
`

func main() {
	var err error
	switch {
	case len(os.Args) == 1:
		err = serve()
	case len(os.Args) == 2 && os.Args[1] == "health":
		err = health()
	case len(os.Args) == 2 && os.Args[1] == "version":
		fmt.Println(version)
	default:
		fmt.Fprint(os.Stderr, usage)
		os.Exit(2)
	}
	if err != nil {
		fmt.Fprintln(os.Stderr, "notmuch-mcp:", err)
		os.Exit(1)
	}
}

func serve() error {
	cfg, err := config.Load(os.Getenv)
	if err != nil {
		return fmt.Errorf("invalid configuration:\n%w", err)
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	log := slog.New(slog.NewJSONHandler(os.Stderr, nil))
	app := server.New(cfg, version, log)
	if err := app.CheckIndex(ctx); err != nil {
		return err
	}
	go app.Sweep(ctx)
	srv := &http.Server{
		Addr:              cfg.ListenAddress(),
		Handler:           app.Handler(),
		ReadHeaderTimeout: 10 * time.Second,
		ReadTimeout:       2 * time.Minute,
		IdleTimeout:       2 * time.Minute,
		ErrorLog:          slog.NewLogLogger(log.Handler(), slog.LevelWarn),
	}
	srv.RegisterOnShutdown(app.StopWaiting)
	failed := make(chan error, 1)
	go func() { failed <- srv.ListenAndServe() }()
	log.Info("listening", "address", cfg.ListenAddress(), "version", version, "read", cfg.Read, "sync", cfg.SyncDir != "", "send", cfg.Send, "trash", cfg.Trash, "delete", cfg.Delete)
	select {
	case err := <-failed:
		return err
	case <-ctx.Done():
	}

	stop() // a second signal ends the process at once
	log.Info("shutting down")
	// Leave time for an email that is being sent or moved.
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	if err := srv.Shutdown(ctx); err != nil && !errors.Is(err, http.ErrServerClosed) {
		return fmt.Errorf("shutdown: %w", err)
	}
	return nil
}

func health() error {
	url, err := config.HealthURL(os.Getenv)
	if err != nil {
		return err
	}
	client := http.Client{Timeout: 3 * time.Second}
	resp, err := client.Get(url)
	if err != nil {
		return err
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("unhealthy: status %d", resp.StatusCode)
	}
	return nil
}
