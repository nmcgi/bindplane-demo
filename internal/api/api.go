// Package api implements the storefront's HTTP surface and the
// instrumentation that hangs off it.
package api

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"math/rand/v2"
	"net"
	"net/http"
	"sync"
	"time"

	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"
	"go.opentelemetry.io/otel/metric"
	"go.opentelemetry.io/otel/trace"

	"github.com/nmcgi/bindplane-demo/internal/applog"
	"github.com/nmcgi/bindplane-demo/internal/scenario"
)

// Server holds everything the handlers need.
type Server struct {
	Log    *slog.Logger
	Access *applog.AccessLog
	Raw    *applog.RawLog
	Knobs  *scenario.Knobs
	Tracer trace.Tracer

	ordersTotal    metric.Int64Counter
	orderValue     metric.Float64Histogram
	paymentLatency metric.Float64Histogram
	inventory      metric.Int64UpDownCounter
	activeCarts    metric.Int64UpDownCounter

	// stock is the ledger behind the inventory counter. Without it the counter
	// only ever decrements and ramps negative for the rest of the demo.
	stockMu sync.Mutex
	stock   map[string]*stockLevel
}

type stockLevel struct{ available, target int64 }

// New builds the server and registers its metric instruments.
func New(log *slog.Logger, access *applog.AccessLog, raw *applog.RawLog, knobs *scenario.Knobs, tracer trace.Tracer, meter metric.Meter) (*Server, error) {
	s := &Server{
		Log: log, Access: access, Raw: raw, Knobs: knobs, Tracer: tracer,
		stock: make(map[string]*stockLevel, len(scenario.Catalog)),
	}

	var err error
	if s.ordersTotal, err = meter.Int64Counter(
		"checkout.orders.total",
		metric.WithDescription("Orders submitted, by outcome"),
		metric.WithUnit("{order}"),
	); err != nil {
		return nil, err
	}
	if s.orderValue, err = meter.Float64Histogram(
		"checkout.order.value",
		metric.WithDescription("Order value at checkout"),
		metric.WithUnit("USD"),
	); err != nil {
		return nil, err
	}
	if s.paymentLatency, err = meter.Float64Histogram(
		"checkout.payment.duration",
		metric.WithDescription("Time spent talking to the payment gateway"),
		metric.WithUnit("ms"),
	); err != nil {
		return nil, err
	}
	if s.inventory, err = meter.Int64UpDownCounter(
		"checkout.inventory.available",
		metric.WithDescription("Units left in stock, by SKU"),
		metric.WithUnit("{unit}"),
	); err != nil {
		return nil, err
	}
	if s.activeCarts, err = meter.Int64UpDownCounter(
		"checkout.carts.active",
		metric.WithDescription("Carts currently open"),
		metric.WithUnit("{cart}"),
	); err != nil {
		return nil, err
	}

	// Seed inventory so the gauge does not start at zero.
	for _, p := range scenario.Catalog {
		units := int64(200 + rand.IntN(800))
		s.stock[p.SKU] = &stockLevel{available: units, target: units}
		s.inventory.Add(context.Background(), units,
			metric.WithAttributes(attribute.String("sku", p.SKU), attribute.String("category", p.Category)))
	}

	return s, nil
}

// reserve takes units off a SKU, never below zero, and mirrors the delta it
// actually took onto the inventory counter. Returns the units reserved.
func (s *Server) reserve(ctx context.Context, p scenario.Product, qty int) int64 {
	s.stockMu.Lock()
	level := s.stock[p.SKU]
	taken := int64(qty)
	if taken > level.available {
		taken = level.available
	}
	level.available -= taken
	s.stockMu.Unlock()

	if taken > 0 {
		s.inventory.Add(ctx, -taken, metric.WithAttributes(
			attribute.String("sku", p.SKU),
			attribute.String("category", p.Category),
		))
	}
	return taken
}

// Restock tops every SKU back up towards its starting level, which is what
// keeps checkout.inventory.available oscillating in a plausible band instead of
// falling forever. Called by the sync-inventory background job.
func (s *Server) Restock(ctx context.Context) int64 {
	var total int64
	for _, p := range scenario.Catalog {
		s.stockMu.Lock()
		level := s.stock[p.SKU]
		added := min(int64(40+rand.IntN(120)), level.target-level.available)
		level.available += added
		s.stockMu.Unlock()

		if added > 0 {
			total += added
			s.inventory.Add(ctx, added, metric.WithAttributes(
				attribute.String("sku", p.SKU),
				attribute.String("category", p.Category),
			))
		}
	}
	return total
}

// Routes returns the mux with access logging wrapped around it.
func (s *Server) Routes() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /healthz", s.handleHealth)
	mux.HandleFunc("GET /api/products", s.handleProducts)
	mux.HandleFunc("POST /api/orders", s.handleCreateOrder)
	mux.HandleFunc("GET /api/orders/{id}", s.handleGetOrder)
	mux.HandleFunc("GET /admin/chaos", s.handleGetChaos)
	mux.HandleFunc("POST /admin/chaos", s.handleSetChaos)
	mux.HandleFunc("GET /", s.handleIndex)
	return s.withAccessLog(mux)
}

// ---------------------------------------------------------------------------
// handlers
// ---------------------------------------------------------------------------

func (s *Server) handleHealth(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, http.StatusOK, map[string]string{"status": "ok"})
}

func (s *Server) handleIndex(w http.ResponseWriter, r *http.Request) {
	if r.URL.Path != "/" {
		s.Log.WarnContext(r.Context(), "route not found",
			slog.String("path", r.URL.Path), slog.String("method", r.Method))
		writeJSON(w, http.StatusNotFound, map[string]string{"error": "not found"})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"service": "checkout-service",
		"endpoints": []string{
			"GET  /healthz",
			"GET  /api/products",
			"POST /api/orders",
			"GET  /api/orders/{id}",
			"GET  /admin/chaos",
			"POST /admin/chaos",
		},
	})
}

func (s *Server) handleProducts(w http.ResponseWriter, r *http.Request) {
	s.Log.DebugContext(r.Context(), "catalog listing served",
		slog.Int("count", len(scenario.Catalog)))
	writeJSON(w, http.StatusOK, scenario.Catalog)
}

func (s *Server) handleGetOrder(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	ctx, span := s.Tracer.Start(r.Context(), "orders.lookup",
		trace.WithAttributes(attribute.String("order.id", id)))
	defer span.End()

	time.Sleep(scenario.Jitter(8 * time.Millisecond))

	// A quarter of lookups miss, which gives the pipeline a steady trickle of
	// WARN-level records to filter on.
	if scenario.Chance(0.25) {
		s.Log.WarnContext(ctx, "order not found", slog.String("order_id", id))
		span.SetStatus(codes.Error, "not found")
		writeJSON(w, http.StatusNotFound, map[string]string{"error": "order not found", "order_id": id})
		return
	}

	s.Log.InfoContext(ctx, "order retrieved", slog.String("order_id", id))
	writeJSON(w, http.StatusOK, map[string]any{
		"order_id": id,
		"status":   "SHIPPED",
		"total":    float64(rand.IntN(50000)) / 100,
	})
}

type createOrderRequest struct {
	SKU      string `json:"sku"`
	Quantity int    `json:"quantity"`
}

// handleCreateOrder is the interesting one: a four-stage traced transaction
// that produces logs, metrics and spans, with failure and noise injected
// according to the live chaos knobs.
func (s *Server) handleCreateOrder(w http.ResponseWriter, r *http.Request) {
	knobs := s.Knobs.Get()
	customer := scenario.NewCustomer()

	var req createOrderRequest
	_ = json.NewDecoder(r.Body).Decode(&req)
	product := scenario.RandomProduct()
	if req.SKU != "" {
		for _, p := range scenario.Catalog {
			if p.SKU == req.SKU {
				product = p
			}
		}
	}
	quantity := req.Quantity
	if quantity <= 0 {
		quantity = 1 + rand.IntN(3)
	}

	orderID := fmt.Sprintf("ord-%s-%06d", time.Now().UTC().Format("20060102"), rand.IntN(1_000_000))
	paymentMethod := scenario.RandomPaymentMethod()
	total := product.Price * float64(quantity)

	ctx, span := s.Tracer.Start(r.Context(), "orders.create", trace.WithAttributes(
		attribute.String("order.id", orderID),
		attribute.String("order.sku", product.SKU),
		attribute.Int("order.quantity", quantity),
		attribute.String("payment.method", paymentMethod),
		attribute.String("customer.tier", customer.Tier),
		attribute.String("customer.region", customer.Region),
	))
	defer span.End()

	s.activeCarts.Add(ctx, 1)
	defer s.activeCarts.Add(ctx, -1)

	log := s.Log.With(
		slog.String("order_id", orderID),
		slog.String("sku", product.SKU),
		slog.String("region", customer.Region),
		slog.String("tier", customer.Tier),
	)

	log.InfoContext(ctx, "order received",
		slog.Int("quantity", quantity),
		slog.Float64("total_usd", total),
		slog.String("payment_method", paymentMethod))

	s.emitNoise(ctx, log, knobs.NoiseLogsPerRequest)

	// A slice of requests log full customer records including card numbers,
	// SSNs and bearer tokens. Point Bindplane's "Mask Sensitive Data"
	// processor at this and watch it disappear downstream.
	leaking := scenario.Chance(knobs.PIIRate)
	if leaking {
		log.InfoContext(ctx, "customer profile loaded for fraud scoring",
			slog.String("customer_id", customer.ID),
			slog.String("customer_name", customer.Name),
			slog.String("email", customer.Email),
			slog.String("phone", customer.Phone),
			slog.String("credit_card", customer.CardNum),
			slog.String("ssn", customer.SSN),
			slog.String("client_ip", customer.IP),
			slog.String("device", customer.UserAgnt),
			slog.String("authorization", customer.AuthTok))

		// Also name the shopper in the access log's user field, so there is
		// something to mask in the *unstructured* text surface too and not
		// only in the JSON one.
		setAccessUser(r.Context(), customer.Email)
	}

	// ---- stage 1: validate ----
	s.stage(ctx, "orders.validate", 5*time.Millisecond, func(ctx context.Context) {
		log.DebugContext(ctx, "cart validated", slog.Int("line_items", 1))
	})

	// ---- stage 2: inventory ----
	s.stage(ctx, "inventory.reserve", 18*time.Millisecond, func(ctx context.Context) {
		reserved := s.reserve(ctx, product, quantity)
		log.DebugContext(ctx, "inventory reserved",
			slog.String("warehouse", "wh-"+customer.Region), slog.Int64("units", reserved))
	})

	// ---- stage 3: payment ----
	// Timed across the whole stage, jitter included, so the histogram gets a
	// real distribution rather than a spike at one value.
	paymentDur := s.stage(ctx, "payment.authorize", 60*time.Millisecond, func(ctx context.Context) {
		if knobs.ExtraLatencyMs > 0 {
			time.Sleep(time.Duration(knobs.ExtraLatencyMs) * time.Millisecond)
		}
	})
	paymentMS := float64(paymentDur.Microseconds()) / 1000
	s.paymentLatency.Record(ctx, paymentMS, metric.WithAttributes(
		attribute.String("payment.method", paymentMethod),
		attribute.String("gateway", "stripe-sim"),
	))

	// ---- outcome ----
	if scenario.Chance(knobs.ErrorRate) {
		code, message, status, retryable := scenario.RandomFailure()

		span.SetStatus(codes.Error, code)
		span.SetAttributes(attribute.String("error.code", code))

		log.ErrorContext(ctx, "order failed: "+message,
			slog.String("error_code", code),
			slog.Bool("retryable", retryable),
			slog.Int("http_status", status),
			slog.Float64("payment_latency_ms", paymentMS),
			slog.String("upstream", "payments-api.internal:8443"))

		// Occasionally dump a stack trace. It goes to runtime.log as real
		// multi-line text (the multiline-parsing demo) and to the structured
		// logger as a single record (so it is still correlated to the trace).
		if scenario.Chance(knobs.PanicRate / max(knobs.ErrorRate, 0.0001)) {
			var leak *scenario.Customer
			if leaking {
				leak = &customer
			}
			stack := scenario.StackTrace(orderID, leak)
			s.Raw.Write("ERROR", stack)
			log.ErrorContext(ctx, "unhandled panic recovered",
				slog.String("error_code", "UNHANDLED_PANIC"),
				slog.String("stack_trace", stack))
		}

		s.recordOrder(ctx, "failed", paymentMethod, customer, product, knobs)
		writeJSON(w, status, map[string]any{
			"error": code, "message": message, "order_id": orderID, "retryable": retryable,
		})
		return
	}

	// ---- stage 4: persist ----
	s.stage(ctx, "orders.persist", 12*time.Millisecond, func(ctx context.Context) {
		log.DebugContext(ctx, "order written", slog.String("table", "orders"), slog.String("shard", "shard-"+customer.Region))
	})

	s.orderValue.Record(ctx, total, metric.WithAttributes(
		attribute.String("category", product.Category),
		attribute.String("tier", customer.Tier),
	))
	s.recordOrder(ctx, "completed", paymentMethod, customer, product, knobs)

	log.InfoContext(ctx, "order completed",
		slog.Float64("total_usd", total),
		slog.Float64("payment_latency_ms", paymentMS),
		slog.String("fulfillment", "wh-"+customer.Region))

	writeJSON(w, http.StatusCreated, map[string]any{
		"order_id": orderID,
		"status":   "CONFIRMED",
		"sku":      product.SKU,
		"quantity": quantity,
		"total":    total,
	})
}

// recordOrder increments the order counter. When the high-cardinality knob is
// on it attaches a per-customer attribute, which is the fastest legal way to
// create a few hundred thousand time series.
func (s *Server) recordOrder(ctx context.Context, outcome, paymentMethod string, c scenario.Customer, p scenario.Product, k scenario.Values) {
	attrs := []attribute.KeyValue{
		attribute.String("outcome", outcome),
		attribute.String("payment.method", paymentMethod),
		attribute.String("region", c.Region),
		attribute.String("tier", c.Tier),
		attribute.String("category", p.Category),
	}
	if k.HighCardinality {
		attrs = append(attrs,
			attribute.String("customer.id", c.ID),
			attribute.String("sku", p.SKU))
	}
	s.ordersTotal.Add(ctx, 1, metric.WithAttributes(attrs...))
}

// stage runs one child span with realistic jittered latency and reports how
// long the whole thing took.
func (s *Server) stage(ctx context.Context, name string, base time.Duration, fn func(context.Context)) time.Duration {
	ctx, span := s.Tracer.Start(ctx, name)
	defer span.End()
	start := time.Now()
	time.Sleep(scenario.Jitter(base))
	fn(ctx)
	return time.Since(start)
}

func (s *Server) emitNoise(ctx context.Context, log *slog.Logger, n int) {
	for i := 0; i < n; i++ {
		msg, k, v := scenario.RandomNoise()
		log.DebugContext(ctx, msg,
			slog.String(k, v),
			slog.Int("seq", i),
			slog.String("component", "runtime"))
	}
}

// ---------------------------------------------------------------------------
// chaos control
// ---------------------------------------------------------------------------

func (s *Server) handleGetChaos(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, http.StatusOK, s.Knobs.Get())
}

// handleSetChaos accepts a partial update, so `{"noise_logs_per_request":50}`
// changes only that dial. This is the demo's remote control.
func (s *Server) handleSetChaos(w http.ResponseWriter, r *http.Request) {
	current := s.Knobs.Get()
	if err := json.NewDecoder(r.Body).Decode(&current); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
		return
	}
	s.Knobs.Set(current)
	applied := s.Knobs.Get()
	s.Log.WarnContext(r.Context(), "chaos configuration changed",
		slog.Float64("error_rate", applied.ErrorRate),
		slog.Float64("panic_rate", applied.PanicRate),
		slog.Float64("pii_rate", applied.PIIRate),
		slog.Int("noise_logs_per_request", applied.NoiseLogsPerRequest),
		slog.Int("extra_latency_ms", applied.ExtraLatencyMs),
		slog.Bool("high_cardinality", applied.HighCardinality))
	writeJSON(w, http.StatusOK, applied)
}

// ---------------------------------------------------------------------------
// middleware & helpers
// ---------------------------------------------------------------------------

// accessInfo is a mutable box the access-log middleware puts in the request
// context before calling the handler. A handler that learns who the shopper is
// can then write it back for the log line, which the middleware alone could
// never know.
type accessInfo struct{ user string }

type accessInfoKey struct{}

func setAccessUser(ctx context.Context, user string) {
	if info, ok := ctx.Value(accessInfoKey{}).(*accessInfo); ok {
		info.user = user
	}
}

type statusRecorder struct {
	http.ResponseWriter
	status int
	bytes  int
}

func (s *statusRecorder) WriteHeader(code int) {
	s.status = code
	s.ResponseWriter.WriteHeader(code)
}

func (s *statusRecorder) Write(b []byte) (int, error) {
	n, err := s.ResponseWriter.Write(b)
	s.bytes += n
	return n, err
}

// withAccessLog writes an Apache-combined line per request to access.log.
func (s *Server) withAccessLog(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		start := time.Now()
		rec := &statusRecorder{ResponseWriter: w, status: http.StatusOK}
		info := &accessInfo{}
		next.ServeHTTP(rec, r.WithContext(context.WithValue(r.Context(), accessInfoKey{}, info)))

		host, _, err := net.SplitHostPort(r.RemoteAddr)
		if err != nil {
			host = r.RemoteAddr
		}
		s.Access.Write(applog.Entry{
			RemoteAddr: host,
			User:       info.user,
			Time:       start,
			Method:     r.Method,
			Path:       r.URL.RequestURI(),
			Proto:      r.Proto,
			Status:     rec.status,
			Bytes:      rec.bytes,
			Referer:    r.Referer(),
			UserAgent:  r.UserAgent(),
			Duration:   time.Since(start),
		})
	})
}

func writeJSON(w http.ResponseWriter, status int, body any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(body)
}
