// Command loadgen drives steady, slightly bursty traffic at the checkout
// service so the Bindplane pipeline always has data flowing through it.
package main

import (
	"bytes"
	"context"
	"flag"
	"fmt"
	"io"
	"log"
	"math/rand/v2"
	"net/http"
	"os"
	"os/signal"
	"strconv"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/nmcgi/bindplane-demo/internal/scenario"
)

func main() {
	target := flag.String("target", env("TARGET", "http://localhost:8080"), "base URL of the checkout service")
	rps := flag.Float64("rps", envFloat("RPS", 5), "requests per second")
	workers := flag.Int("workers", envInt("WORKERS", 8), "concurrent workers")
	burst := flag.Bool("burst", env("BURST", "true") == "true", "periodically triple the rate for 20s")
	flag.Parse()

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	waitForService(ctx, *target)

	client := &http.Client{Timeout: 15 * time.Second}
	var sent, failed atomic.Int64

	interval := time.Duration(float64(time.Second) / *rps)
	ticker := time.NewTicker(interval)
	defer ticker.Stop()

	// A burst window makes throughput graphs in Bindplane actually interesting.
	if *burst {
		go func() {
			for {
				select {
				case <-ctx.Done():
					return
				case <-time.After(2 * time.Minute):
				}
				ticker.Reset(interval / 3)
				log.Printf("burst: rate tripled for 20s")
				select {
				case <-ctx.Done():
					return
				case <-time.After(20 * time.Second):
				}
				ticker.Reset(interval)
			}
		}()
	}

	jobs := make(chan struct{}, *workers)
	var wg sync.WaitGroup
	for i := 0; i < *workers; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for range jobs {
				if err := fire(client, *target); err != nil {
					failed.Add(1)
				}
				sent.Add(1)
			}
		}()
	}

	report := time.NewTicker(30 * time.Second)
	defer report.Stop()

	log.Printf("loadgen -> %s at %.1f rps (%d workers)", *target, *rps, *workers)

loop:
	for {
		select {
		case <-ctx.Done():
			break loop
		case <-report.C:
			log.Printf("sent=%d transport_errors=%d", sent.Load(), failed.Load())
		case <-ticker.C:
			select {
			case jobs <- struct{}{}:
			default: // workers are saturated; drop rather than queue forever
			}
		}
	}

	close(jobs)
	wg.Wait()
	log.Printf("done: sent=%d transport_errors=%d", sent.Load(), failed.Load())
}

// fire sends one request, weighted towards order creation.
func fire(client *http.Client, target string) error {
	switch n := rand.IntN(100); {
	case n < 60:
		body := fmt.Sprintf(`{"quantity":%d}`, 1+rand.IntN(4))
		return do(client, http.MethodPost, target+"/api/orders", body)
	case n < 80:
		return do(client, http.MethodGet, target+"/api/products", "")
	case n < 95:
		return do(client, http.MethodGet, fmt.Sprintf("%s/api/orders/ord-20260101-%06d", target, rand.IntN(1_000_000)), "")
	case n < 98:
		return do(client, http.MethodGet, target+"/healthz", "")
	default:
		// A few 404s keep the access log honest.
		return do(client, http.MethodGet, target+"/wp-admin/login.php", "")
	}
}

func do(client *http.Client, method, url, body string) error {
	var r io.Reader
	if body != "" {
		r = bytes.NewBufferString(body)
	}
	req, err := http.NewRequest(method, url, r)
	if err != nil {
		return err
	}
	if body != "" {
		req.Header.Set("Content-Type", "application/json")
	}
	// A different agent per request, so the access log's user_agent field is
	// worth pulling out with a regex.
	req.Header.Set("User-Agent", scenario.RandomUserAgent())
	resp, err := client.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	_, _ = io.Copy(io.Discard, resp.Body)
	return nil
}

func waitForService(ctx context.Context, target string) {
	client := &http.Client{Timeout: 2 * time.Second}
	for i := 0; i < 60; i++ {
		if ctx.Err() != nil {
			return
		}
		resp, err := client.Get(target + "/healthz")
		if err == nil {
			resp.Body.Close()
			return
		}
		time.Sleep(time.Second)
	}
	log.Printf("warning: %s never became healthy, sending anyway", target)
}

func env(key, def string) string {
	if v := os.Getenv(key); v != "" {
		return v
	}
	return def
}

func envInt(key string, def int) int {
	if n, err := strconv.Atoi(os.Getenv(key)); err == nil {
		return n
	}
	return def
}

func envFloat(key string, def float64) float64 {
	if f, err := strconv.ParseFloat(os.Getenv(key), 64); err == nil {
		return f
	}
	return def
}
