// Package scenario holds the live-tunable knobs that shape what telemetry the
// service produces, plus the fake data generators behind it.
//
// Everything here exists so that during a Bindplane demo you can change the
// *shape* of the incoming data at will -- spike the error rate, flood the
// pipeline with DEBUG noise, start leaking PII -- and then show a processor
// dealing with it in real time.
package scenario

import (
	"fmt"
	"math/rand/v2"
	"strings"
	"sync"
	"time"
)

// Knobs are the runtime-adjustable dials, safe for concurrent use.
type Knobs struct {
	mu sync.RWMutex
	v  Values
}

// Values is a snapshot of the dials.
type Values struct {
	// ErrorRate is the fraction of orders that fail (0.0 - 1.0).
	ErrorRate float64 `json:"error_rate"`
	// PanicRate is the fraction of orders that log a multi-line Go stack
	// trace. Great for demoing multiline parsing / recombine.
	PanicRate float64 `json:"panic_rate"`
	// NoiseLogsPerRequest is how many extra DEBUG lines each request emits.
	// Turn this up to make the "filter out the noise, cut your bill" point.
	NoiseLogsPerRequest int `json:"noise_logs_per_request"`
	// PIIRate is the fraction of requests that log unmasked customer PII.
	PIIRate float64 `json:"pii_rate"`
	// ExtraLatencyMs is added to every order to move the latency histogram.
	ExtraLatencyMs int `json:"extra_latency_ms"`
	// HighCardinality adds a per-customer attribute to metrics, which is how
	// you blow up a time-series database -- and a good excuse to show
	// Bindplane's attribute-deletion / aggregation processors.
	HighCardinality bool `json:"high_cardinality"`
}

// Defaults returns a sane starting point: mostly healthy traffic with a
// little bit of everything interesting mixed in.
func Defaults() Values {
	return Values{
		ErrorRate:           0.08,
		PanicRate:           0.02,
		NoiseLogsPerRequest: 3,
		PIIRate:             0.15,
		ExtraLatencyMs:      0,
		HighCardinality:     false,
	}
}

// NewKnobs creates dials seeded with v.
func NewKnobs(v Values) *Knobs { return &Knobs{v: v} }

// Get returns a snapshot.
func (k *Knobs) Get() Values {
	k.mu.RLock()
	defer k.mu.RUnlock()
	return k.v
}

// Set replaces the dials wholesale.
func (k *Knobs) Set(v Values) {
	k.mu.Lock()
	defer k.mu.Unlock()
	k.v = clamp(v)
}

func clamp(v Values) Values {
	clamp01 := func(f float64) float64 {
		switch {
		case f < 0:
			return 0
		case f > 1:
			return 1
		default:
			return f
		}
	}
	v.ErrorRate = clamp01(v.ErrorRate)
	v.PanicRate = clamp01(v.PanicRate)
	v.PIIRate = clamp01(v.PIIRate)
	if v.NoiseLogsPerRequest < 0 {
		v.NoiseLogsPerRequest = 0
	}
	if v.NoiseLogsPerRequest > 200 {
		v.NoiseLogsPerRequest = 200
	}
	if v.ExtraLatencyMs < 0 {
		v.ExtraLatencyMs = 0
	}
	if v.ExtraLatencyMs > 10_000 {
		v.ExtraLatencyMs = 10_000
	}
	return v
}

// Chance reports whether an event with probability p should happen.
func Chance(p float64) bool { return rand.Float64() < p }

// ---------------------------------------------------------------------------
// fake domain data
// ---------------------------------------------------------------------------

// Product is a catalog item.
type Product struct {
	SKU      string  `json:"sku"`
	Name     string  `json:"name"`
	Price    float64 `json:"price"`
	Category string  `json:"category"`
}

// Catalog is the fixed product list. Keeping it small keeps metric
// cardinality honest until you deliberately break it.
var Catalog = []Product{
	{"SKU-1001", "Mechanical Keyboard", 129.00, "peripherals"},
	{"SKU-1002", "27\" 4K Monitor", 449.99, "displays"},
	{"SKU-1003", "USB-C Dock", 189.50, "peripherals"},
	{"SKU-1004", "Noise Cancelling Headphones", 279.00, "audio"},
	{"SKU-1005", "Standing Desk Converter", 319.95, "furniture"},
	{"SKU-1006", "Webcam 1080p", 89.99, "peripherals"},
}

// Customer is a fake shopper, PII included on purpose.
type Customer struct {
	ID       string `json:"customer_id"`
	Name     string `json:"name"`
	Email    string `json:"email"`
	Phone    string `json:"phone"`
	CardNum  string `json:"credit_card"`
	SSN      string `json:"ssn"`
	IP       string `json:"ip_address"`
	Region   string `json:"region"`
	Tier     string `json:"tier"`
	AuthTok  string `json:"auth_token"`
	UserAgnt string `json:"user_agent"`
}

var (
	firstNames = []string{"Avery", "Jordan", "Riley", "Casey", "Rowan", "Quinn", "Sasha", "Devin", "Noor", "Kai"}
	lastNames  = []string{"Okafor", "Nakamura", "Silva", "Andersson", "Haddad", "Novak", "Fitzgerald", "Mbeki", "Reyes", "Kowalski"}
	regions    = []string{"us-east-1", "us-west-2", "eu-west-1", "ap-southeast-2"}
	tiers      = []string{"free", "plus", "enterprise"}
	agents     = []string{
		"Mozilla/5.0 (Macintosh; Intel Mac OS X 14_5) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/126.0 Safari/537.36",
		"Mozilla/5.0 (Windows NT 10.0; Win64; x64) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/125.0 Safari/537.36",
		"Mozilla/5.0 (iPhone; CPU iPhone OS 17_5 like Mac OS X) AppleWebKit/605.1.15 Version/17.5 Mobile/15E148 Safari/604.1",
		"checkout-mobile/3.2.1 (Android 14; Pixel 8)",
		"curl/8.7.1",
	}
	// Deliberately fake, Luhn-invalid test numbers -- they only need to *look*
	// like card numbers so a masking processor has something to match.
	cardPrefixes = []string{"4111", "5500", "3782", "6011"}
)

// NewCustomer generates a random shopper.
func NewCustomer() Customer {
	first := pick(firstNames)
	last := pick(lastNames)
	return Customer{
		ID:       fmt.Sprintf("cust-%06d", rand.IntN(250_000)),
		Name:     first + " " + last,
		Email:    fmt.Sprintf("%s.%s@example.com", strings.ToLower(first), strings.ToLower(last)),
		Phone:    fmt.Sprintf("(%03d) %03d-%04d", 200+rand.IntN(700), rand.IntN(1000), rand.IntN(10000)),
		CardNum:  fmt.Sprintf("%s-%04d-%04d-%04d", pick(cardPrefixes), rand.IntN(10000), rand.IntN(10000), rand.IntN(10000)),
		SSN:      fmt.Sprintf("%03d-%02d-%04d", 100+rand.IntN(800), 10+rand.IntN(89), rand.IntN(10000)),
		IP:       fmt.Sprintf("%d.%d.%d.%d", 10+rand.IntN(200), rand.IntN(256), rand.IntN(256), 1+rand.IntN(254)),
		Region:   pick(regions),
		Tier:     pick(tiers),
		AuthTok:  "Bearer sk_live_" + randString(28),
		UserAgnt: pick(agents),
	}
}

// RandomProduct returns a catalog item.
func RandomProduct() Product { return Catalog[rand.IntN(len(Catalog))] }

// RandomUserAgent returns one of the browser/mobile/CLI agents. The load
// generator sends these so the access log's user_agent field is worth
// extracting with a regex instead of being one constant string.
func RandomUserAgent() string { return pick(agents) }

// PaymentMethods are the ways an order can be paid for.
var PaymentMethods = []string{"credit_card", "paypal", "apple_pay", "gift_card"}

// RandomPaymentMethod picks one.
func RandomPaymentMethod() string { return pick(PaymentMethods) }

// FailureModes are the ways an order can go wrong, weighted by how boring
// they are in real life.
var FailureModes = []struct {
	Code    string
	Message string
	Status  int
	Retry   bool
}{
	{"PAYMENT_DECLINED", "payment declined by issuer", 402, false},
	{"INSUFFICIENT_INVENTORY", "requested quantity exceeds available stock", 409, false},
	{"UPSTREAM_TIMEOUT", "inventory-service did not respond within 800ms", 504, true},
	{"RATE_LIMITED", "downstream fraud-check rate limit exceeded", 429, true},
	{"INVALID_ADDRESS", "shipping address failed validation", 400, false},
	{"DB_CONN_RESET", "connection reset by peer while writing to orders_db", 500, true},
}

// RandomFailure picks a failure mode.
func RandomFailure() (code, message string, status int, retryable bool) {
	f := FailureModes[rand.IntN(len(FailureModes))]
	return f.Code, f.Message, f.Status, f.Retry
}

// NoiseMessages are the low-value DEBUG lines every real service is full of.
// These are the first thing you would filter or sample in Bindplane.
var NoiseMessages = []string{
	"cache lookup",
	"connection pool checkout",
	"serializing request body",
	"feature flag evaluated",
	"span context propagated",
	"config snapshot refreshed",
	"health probe accepted",
	"tls session resumed",
	"gc assist completed",
	"metric registry scraped",
}

// RandomNoise returns a chatty debug message and a couple of throwaway
// attributes to go with it.
func RandomNoise() (msg string, key string, value string) {
	return pick(NoiseMessages),
		pick([]string{"cache_key", "pool", "flag", "shard", "goroutine"}),
		fmt.Sprintf("%s-%d", pick([]string{"alpha", "beta", "gamma", "delta"}), rand.IntN(512))
}

// StackTrace returns a realistic multi-line Go panic. Written as one string
// with embedded newlines so that naive line-based collection splits it into
// a dozen useless log records -- which is exactly the problem Bindplane's
// multiline / recombine configuration solves on stage.
//
// When leak is non-nil the dump carries a "request context" line full of card
// numbers and tokens. That is the hardest masking case there is: the PII sits
// in the middle of a body that only exists after multiline recombination, so
// the two processors have to work in the right order.
func StackTrace(orderID string, leak *Customer) string {
	var reqCtx string
	if leak != nil {
		reqCtx = fmt.Sprintf(
			"request context: customer=%s email=%s card=%s ssn=%s authorization=%s\n",
			leak.ID, leak.Email, leak.CardNum, leak.SSN, leak.AuthTok)
	}
	return fmt.Sprintf(`panic: runtime error: invalid memory address or nil pointer dereference [order %s]
[signal SIGSEGV: segmentation violation code=0x1 addr=0x0 pc=0x4a1c2f]
%s
goroutine %d [running]:
github.com/storefront/checkout/internal/payment.(*Gateway).Authorize(0x0, {0xc0000b4120, 0x18})
	/src/internal/payment/gateway.go:214 +0x3f
github.com/storefront/checkout/internal/order.(*Service).Submit(0xc0001a4000, {0x7f2a40, 0xc0000a2010})
	/src/internal/order/service.go:88 +0x1c5
net/http.HandlerFunc.ServeHTTP(0xc0000d2040, {0x7f3120, 0xc0001b6000}, 0xc0001c2200)
	/usr/local/go/src/net/http/server.go:2166 +0x2f
net/http.(*ServeMux).ServeHTTP(0xc0000c8000, {0x7f3120, 0xc0001b6000}, 0xc0001c2200)
	/usr/local/go/src/net/http/server.go:2683 +0x1ae`, orderID, reqCtx, 1000+rand.IntN(9000))
}

// Jitter returns a duration around base, +/- 40 percent.
func Jitter(base time.Duration) time.Duration {
	f := 0.6 + rand.Float64()*0.8
	return time.Duration(float64(base) * f)
}

func pick(s []string) string { return s[rand.IntN(len(s))] }

const alphabet = "abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQRSTUVWXYZ0123456789"

func randString(n int) string {
	b := make([]byte, n)
	for i := range b {
		b[i] = alphabet[rand.IntN(len(alphabet))]
	}
	return string(b)
}
