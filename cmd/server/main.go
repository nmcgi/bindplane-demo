// Command server runs the checkout-service demo: a small storefront API that
// emits logs, metrics and traces continuously so a Bindplane pipeline has
// something realistic to chew on.
package main

import (
	"context"
	"errors"
	"log"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"strconv"
	"syscall"
	"time"

	"go.opentelemetry.io/contrib/instrumentation/net/http/otelhttp"
	"go.opentelemetry.io/otel"

	"github.com/nmcgi/bindplane-demo/internal/api"
	"github.com/nmcgi/bindplane-demo/internal/applog"
	"github.com/nmcgi/bindplane-demo/internal/scenario"
	"github.com/nmcgi/bindplane-demo/internal/telemetry"
)

func main() {
	if err := run(); err != nil {
		log.Fatalf("fatal: %v", err)
	}
}

func run() error {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	cfg := telemetry.ConfigFromEnv()

	providers, err := telemetry.Setup(ctx, cfg)
	if err != nil {
		return err
	}
	defer func() {
		shutdownCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		if err := providers.Shutdown(shutdownCtx); err != nil {
			log.Printf("telemetry shutdown: %v", err)
		}
	}()

	pipeline, err := applog.Setup(applog.Options{
		ServiceName:    cfg.ServiceName,
		Level:          parseLevel(env("LOG_LEVEL", "debug")),
		Dir:            env("LOG_DIR", "./logs"),
		Stdout:         env("LOG_STDOUT", "true") == "true",
		LoggerProvider: providers.Logger,
	})
	if err != nil {
		return err
	}
	defer pipeline.Close()

	knobs := scenario.NewKnobs(knobsFromEnv())

	srv, err := api.New(
		pipeline.Logger,
		pipeline.Access,
		pipeline.Raw,
		knobs,
		providers.Tracer.Tracer("checkout-service"),
		providers.Meter.Meter("checkout-service"),
	)
	if err != nil {
		return err
	}

	// otelhttp gives us http.server.request.duration and a server span per
	// request without writing any of it by hand.
	handler := otelhttp.NewHandler(srv.Routes(), "http.server",
		otelhttp.WithServerName(cfg.ServiceName))

	addr := ":" + env("PORT", "8080")
	httpSrv := &http.Server{
		Addr:              addr,
		Handler:           handler,
		ReadHeaderTimeout: 5 * time.Second,
	}

	go backgroundJobs(ctx, pipeline.Logger, srv)

	pipeline.Logger.Info("checkout-service starting",
		slog.String("addr", addr),
		slog.String("otlp_endpoint", cfg.Endpoint),
		slog.String("log_dir", env("LOG_DIR", "./logs")),
		slog.String("version", cfg.ServiceVersion),
		slog.String("environment", cfg.Environment))

	errCh := make(chan error, 1)
	go func() {
		if err := httpSrv.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
			errCh <- err
		}
	}()

	select {
	case err := <-errCh:
		return err
	case <-ctx.Done():
		pipeline.Logger.Info("shutdown signal received, draining")
		shutdownCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		return httpSrv.Shutdown(shutdownCtx)
	}
}

// backgroundJobs emits telemetry that is not tied to an HTTP request:
// scheduled work, warnings, and the occasional operational error. Without
// this, every log in the pipeline has a trace ID and the demo looks too tidy.
func backgroundJobs(ctx context.Context, logger *slog.Logger, srv *api.Server) {
	tracer := otel.Tracer("checkout-service/jobs")
	ticker := time.NewTicker(15 * time.Second)
	defer ticker.Stop()

	jobs := []string{"reconcile-payments", "expire-abandoned-carts", "sync-inventory", "rotate-session-keys"}
	i := 0

	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			job := jobs[i%len(jobs)]
			i++

			jobCtx, span := tracer.Start(ctx, "job."+job)
			processed := 50 + i*7

			logger.InfoContext(jobCtx, "scheduled job started", slog.String("job", job))
			time.Sleep(scenario.Jitter(120 * time.Millisecond))

			// sync-inventory is the one job that actually does something: it
			// puts units back, so the inventory metric oscillates instead of
			// ramping negative for the length of the demo.
			if job == "sync-inventory" {
				logger.InfoContext(jobCtx, "inventory replenished",
					slog.String("job", job),
					slog.Int64("units_added", srv.Restock(jobCtx)))
			}

			switch {
			case scenario.Chance(0.15):
				logger.ErrorContext(jobCtx, "scheduled job failed",
					slog.String("job", job),
					slog.String("error_code", "JOB_TIMEOUT"),
					slog.Int("processed", processed/2))
			case scenario.Chance(0.25):
				logger.WarnContext(jobCtx, "scheduled job completed with warnings",
					slog.String("job", job),
					slog.Int("processed", processed),
					slog.Int("skipped", 3))
			default:
				logger.InfoContext(jobCtx, "scheduled job completed",
					slog.String("job", job),
					slog.Int("processed", processed))
			}
			span.End()
		}
	}
}

func knobsFromEnv() scenario.Values {
	v := scenario.Defaults()
	if f, err := strconv.ParseFloat(env("ERROR_RATE", ""), 64); err == nil {
		v.ErrorRate = f
	}
	if f, err := strconv.ParseFloat(env("PII_RATE", ""), 64); err == nil {
		v.PIIRate = f
	}
	if f, err := strconv.ParseFloat(env("PANIC_RATE", ""), 64); err == nil {
		v.PanicRate = f
	}
	if n, err := strconv.Atoi(env("NOISE_LOGS", "")); err == nil {
		v.NoiseLogsPerRequest = n
	}
	if n, err := strconv.Atoi(env("EXTRA_LATENCY_MS", "")); err == nil {
		v.ExtraLatencyMs = n
	}
	if env("HIGH_CARDINALITY", "") == "true" {
		v.HighCardinality = true
	}
	return v
}

func parseLevel(s string) slog.Level {
	var l slog.Level
	if err := l.UnmarshalText([]byte(s)); err != nil {
		return slog.LevelDebug
	}
	return l
}

func env(key, def string) string {
	if v := os.Getenv(key); v != "" {
		return v
	}
	return def
}
