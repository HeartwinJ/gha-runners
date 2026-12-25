// Command gha-runners runs the controller: it registers a GitHub Actions runner scale set and starts
// one isolated, single-use runner container per job. Configuration: GHA_RUNNERS_* environment
// variables (see gha-runners.env.example).
package main

import (
	"context"
	"errors"
	"log/slog"
	"net"
	"net/http"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/HeartwinJ/gha-runners/internal/config"
	"github.com/HeartwinJ/gha-runners/internal/controller"
	"github.com/HeartwinJ/gha-runners/internal/web"
)

func main() {
	if len(os.Args) > 1 && os.Args[1] == "healthcheck" {
		os.Exit(healthcheck())
	}
	cfg, err := config.Load()
	level := slog.LevelInfo
	if cfg != nil {
		_ = level.UnmarshalText([]byte(cfg.LogLevel))
	}
	log := slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: level}))
	if err != nil {
		log.Error("configuration", "error", err)
		os.Exit(2)
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	c, err := controller.New(cfg, log)
	if err != nil {
		log.Error("startup", "error", err)
		os.Exit(1)
	}
	// BaseContext: live (SSE) streams end on SIGTERM instead of holding up Shutdown.
	srv := &http.Server{Addr: cfg.Listen, Handler: web.Handler(c, cfg.UIPassword, log), ReadHeaderTimeout: 10 * time.Second, IdleTimeout: 2 * time.Minute,
		BaseContext: func(net.Listener) context.Context { return ctx }}
	go func() {
		if err := srv.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
			log.Error("status page", "error", err)
			stop()
		}
	}()
	log.Info("gha-runners starting", "version", controller.Version, "scale_set", cfg.ScaleSetName, "labels", cfg.Labels, "max_runners", cfg.MaxRunners, "listen", cfg.Listen)

	if err := c.Run(ctx); err != nil {
		// Keep serving the status page so the reason is visible; exit on SIGTERM.
		log.Error("controller stopped; status page stays up", "error", err)
		<-ctx.Done()
	}
	shutdown, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	_ = srv.Shutdown(shutdown)
	log.Info("gha-runners stopped")
}

// healthcheck is used by the container HEALTHCHECK (the image has no shell or curl).
func healthcheck() int {
	addr := os.Getenv("GHA_RUNNERS_LISTEN")
	if addr == "" || addr[0] == ':' {
		addr = "127.0.0.1" + addr
		if addr == "127.0.0.1" {
			addr += ":8080"
		}
	}
	client := http.Client{Timeout: 5 * time.Second}
	resp, err := client.Get("http://" + addr + "/healthz")
	if err != nil {
		return 1
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return 1
	}
	return 0
}
