// Package applog builds the application's logging pipeline.
//
// The demo deliberately emits logs three different ways at once, because each
// one exercises a different Bindplane source and a different set of
// processors:
//
//	stdout (JSON)   -> container/journald source, "everything is already parsed"
//	app.json (file) -> File source + JSON parsing, retention/rotation story
//	access.log      -> File source + regex/Apache parsing of *unstructured* text
//	OTLP            -> OTLP source, already-structured OTel log records with
//	                   trace correlation and full resource attributes
//
// The same event therefore shows up in Bindplane in several shapes, which
// makes it easy to demo parsing, masking, filtering and routing side by side.
package applog

import (
	"context"
	"fmt"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"sync"
	"time"

	"go.opentelemetry.io/contrib/bridges/otelslog"
	sdklog "go.opentelemetry.io/otel/sdk/log"
	"go.opentelemetry.io/otel/trace"
)

// Options configures the logging pipeline.
type Options struct {
	ServiceName string
	Level       slog.Level

	// Dir is where app.json and access.log are written. Empty disables file
	// logging (useful when you only want stdout + OTLP).
	Dir string

	// Stdout writes JSON logs to standard output as well.
	Stdout bool

	// LoggerProvider, when set, mirrors every slog record into OTLP.
	LoggerProvider *sdklog.LoggerProvider
}

// Pipeline is the constructed set of log sinks.
type Pipeline struct {
	Logger *slog.Logger
	Access *AccessLog
	// Raw is plain multi-line text (stack traces). Nothing parses it for
	// you -- that is the point.
	Raw *RawLog

	closers []io.Closer
}

// Close flushes and closes the file sinks.
func (p *Pipeline) Close() error {
	for _, c := range p.closers {
		_ = c.Close()
	}
	return nil
}

// Setup constructs the fan-out logger.
func Setup(opts Options) (*Pipeline, error) {
	p := &Pipeline{}

	handlerOpts := &slog.HandlerOptions{Level: opts.Level}
	var handlers []slog.Handler

	if opts.Stdout {
		handlers = append(handlers, slog.NewJSONHandler(os.Stdout, handlerOpts))
	}

	if opts.Dir != "" {
		if err := os.MkdirAll(opts.Dir, 0o755); err != nil {
			return nil, fmt.Errorf("create log dir: %w", err)
		}

		appFile, err := openAppend(filepath.Join(opts.Dir, "app.json"))
		if err != nil {
			return nil, err
		}
		p.closers = append(p.closers, appFile)
		handlers = append(handlers, slog.NewJSONHandler(appFile, handlerOpts))

		accessFile, err := openAppend(filepath.Join(opts.Dir, "access.log"))
		if err != nil {
			return nil, err
		}
		p.closers = append(p.closers, accessFile)
		p.Access = &AccessLog{w: accessFile}

		rawFile, err := openAppend(filepath.Join(opts.Dir, "runtime.log"))
		if err != nil {
			return nil, err
		}
		p.closers = append(p.closers, rawFile)
		p.Raw = &RawLog{w: rawFile}
	}

	if opts.LoggerProvider != nil {
		handlers = append(handlers, otelslog.NewHandler(opts.ServiceName,
			otelslog.WithLoggerProvider(opts.LoggerProvider)))
	}

	if p.Access == nil {
		// Still emit access lines somewhere so the demo never looks broken.
		p.Access = &AccessLog{w: io.Discard}
	}
	if p.Raw == nil {
		p.Raw = &RawLog{w: io.Discard}
	}

	h := &traceContextHandler{next: &fanoutHandler{handlers: handlers}}
	p.Logger = slog.New(h).With(slog.String("service", opts.ServiceName))
	return p, nil
}

func openAppend(path string) (*os.File, error) {
	f, err := os.OpenFile(path, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o644)
	if err != nil {
		return nil, fmt.Errorf("open %s: %w", path, err)
	}
	return f, nil
}

// ---------------------------------------------------------------------------
// fan-out handler
// ---------------------------------------------------------------------------

type fanoutHandler struct{ handlers []slog.Handler }

func (f *fanoutHandler) Enabled(ctx context.Context, l slog.Level) bool {
	for _, h := range f.handlers {
		if h.Enabled(ctx, l) {
			return true
		}
	}
	return false
}

func (f *fanoutHandler) Handle(ctx context.Context, r slog.Record) error {
	for _, h := range f.handlers {
		if !h.Enabled(ctx, r.Level) {
			continue
		}
		// Each handler gets its own copy; slog.Record is not safe to hand to
		// multiple consumers unmodified.
		if err := h.Handle(ctx, r.Clone()); err != nil {
			return err
		}
	}
	return nil
}

func (f *fanoutHandler) WithAttrs(attrs []slog.Attr) slog.Handler {
	next := make([]slog.Handler, len(f.handlers))
	for i, h := range f.handlers {
		next[i] = h.WithAttrs(attrs)
	}
	return &fanoutHandler{handlers: next}
}

func (f *fanoutHandler) WithGroup(name string) slog.Handler {
	next := make([]slog.Handler, len(f.handlers))
	for i, h := range f.handlers {
		next[i] = h.WithGroup(name)
	}
	return &fanoutHandler{handlers: next}
}

// ---------------------------------------------------------------------------
// trace correlation
// ---------------------------------------------------------------------------

// traceContextHandler stamps trace_id/span_id onto the text and file sinks.
// The OTLP bridge already carries trace context natively, but the flat JSON
// logs need the IDs inline so they can be correlated in a backend.
type traceContextHandler struct{ next slog.Handler }

func (t *traceContextHandler) Enabled(ctx context.Context, l slog.Level) bool {
	return t.next.Enabled(ctx, l)
}

func (t *traceContextHandler) Handle(ctx context.Context, r slog.Record) error {
	if sc := trace.SpanContextFromContext(ctx); sc.IsValid() {
		r.AddAttrs(
			slog.String("trace_id", sc.TraceID().String()),
			slog.String("span_id", sc.SpanID().String()),
		)
	}
	return t.next.Handle(ctx, r)
}

func (t *traceContextHandler) WithAttrs(attrs []slog.Attr) slog.Handler {
	return &traceContextHandler{next: t.next.WithAttrs(attrs)}
}

func (t *traceContextHandler) WithGroup(name string) slog.Handler {
	return &traceContextHandler{next: t.next.WithGroup(name)}
}

// ---------------------------------------------------------------------------
// raw text log
// ---------------------------------------------------------------------------

// RawLog appends free-form, genuinely multi-line text. A line-oriented
// collector turns one stack trace here into a dozen orphaned log records,
// which is the problem Bindplane's multiline / recombine settings fix.
type RawLog struct {
	mu sync.Mutex
	w  io.Writer
}

// Write appends a block of text, prefixed with an RFC3339 timestamp so a
// multiline rule has something to anchor "start of entry" on.
func (r *RawLog) Write(level, text string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	fmt.Fprintf(r.w, "%s %s %s\n", time.Now().Format(time.RFC3339), level, text)
}

// ---------------------------------------------------------------------------
// access log
// ---------------------------------------------------------------------------

// AccessLog writes Apache "combined" formatted lines. This is intentionally
// unstructured: it is the thing you point Bindplane's regex/Apache parser at.
type AccessLog struct {
	mu sync.Mutex
	w  io.Writer
}

// Entry is one HTTP request as seen by the access log.
type Entry struct {
	RemoteAddr string
	User       string
	Time       time.Time
	Method     string
	Path       string
	Proto      string
	Status     int
	Bytes      int
	Referer    string
	UserAgent  string
	Duration   time.Duration
}

// Write appends a combined-format line.
func (a *AccessLog) Write(e Entry) {
	user := e.User
	if user == "" {
		user = "-"
	}
	referer := e.Referer
	if referer == "" {
		referer = "-"
	}
	line := fmt.Sprintf("%s - %s [%s] \"%s %s %s\" %d %d \"%s\" \"%s\" %.3f\n",
		e.RemoteAddr,
		user,
		e.Time.Format("02/Jan/2006:15:04:05 -0700"),
		e.Method, e.Path, e.Proto,
		e.Status, e.Bytes,
		referer, e.UserAgent,
		e.Duration.Seconds(),
	)

	a.mu.Lock()
	defer a.mu.Unlock()
	_, _ = io.WriteString(a.w, line)
}
