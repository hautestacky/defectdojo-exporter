package collector

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/iamhalje/defectdojo-exporter/lib/defectdojo"
)

// newProductsServer serves an empty product list and signals every products request on the returned channel.
// The first failFirst requests get HTTP 500
func newProductsServer(t *testing.T, failFirst int, delay time.Duration) (*httptest.Server, <-chan time.Time) {
	t.Helper()

	hits := make(chan time.Time, 100)
	requests := 0
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/v2/products/" {
			http.NotFound(w, r)
			return
		}
		hits <- time.Now()
		requests++ // collector makes products requests sequentially
		time.Sleep(delay)
		if requests <= failFirst {
			http.Error(w, "boom", http.StatusInternalServerError)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"next":"","results":[]}`))
	}))
	t.Cleanup(server.Close)

	return server, hits
}

// startCollector runs CollectMetrics and stops it when the test ends
func startCollector(t *testing.T, link string, interval time.Duration) {
	t.Helper()

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		defer close(done)
		CollectMetrics(ctx, link, "token", 1, interval, time.Second, false)
	}()
	t.Cleanup(func() {
		cancel()
		select {
		case <-done:
		case <-time.After(5 * time.Second):
			t.Error("CollectMetrics did not return after context cancel")
		}
	})
}

func waitHit(t *testing.T, hits <-chan time.Time, timeout time.Duration) time.Time {
	t.Helper()
	select {
	case at := <-hits:
		return at
	case <-time.After(timeout):
		t.Fatalf("no collection pass within %v", timeout)
		return time.Time{}
	}
}

func assertNoHit(t *testing.T, hits <-chan time.Time, d time.Duration) {
	t.Helper()
	select {
	case <-hits:
		t.Fatalf("unexpected collection pass within %v", d)
	case <-time.After(d):
	}
}

func TestCollectMetricsWaitsForInterval(t *testing.T) {
	server, hits := newProductsServer(t, 0, 0)
	startCollector(t, server.URL, time.Hour)

	waitHit(t, hits, 2*time.Second)
	assertNoHit(t, hits, 300*time.Millisecond)
}

func TestCollectMetricsRunsAgainAfterInterval(t *testing.T) {
	const interval = 200 * time.Millisecond
	server, hits := newProductsServer(t, 0, 0)
	startCollector(t, server.URL, interval)

	first := waitHit(t, hits, 2*time.Second)
	second := waitHit(t, hits, 2*time.Second)

	if gap := second.Sub(first); gap < interval/2 {
		t.Errorf("second pass started %v after the first, expected about %v", gap, interval)
	}
}

func TestCollectMetricsSlowPassNoBacklog(t *testing.T) {
	// Each pass takes 3 intervals: the next pass must start right away, one at a time, not in a burst
	const interval = 50 * time.Millisecond
	server, hits := newProductsServer(t, 0, 3*interval)
	startCollector(t, server.URL, interval)

	first := waitHit(t, hits, 2*time.Second)
	second := waitHit(t, hits, 2*time.Second)
	third := waitHit(t, hits, 2*time.Second)

	for i, gap := range []time.Duration{second.Sub(first), third.Sub(second)} {
		if gap < 3*interval {
			t.Errorf("gap %d is %v: passes overlap or burst, expected at least %v", i+1, gap, 3*interval)
		}
		if gap > 3*interval+interval*2 {
			t.Errorf("gap %d is %v: slow pass waited an extra interval", i+1, gap)
		}
	}
}

func TestCollectMetricsSurvivesFetchError(t *testing.T) {
	server, hits := newProductsServer(t, 1, 0)
	startCollector(t, server.URL, 100*time.Millisecond)

	waitHit(t, hits, 2*time.Second) // HTTP 500
	waitHit(t, hits, 2*time.Second) // collector is still running
}

func TestCollectMetricsStopsOnCancel(t *testing.T) {
	server, hits := newProductsServer(t, 0, 0)

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		defer close(done)
		CollectMetrics(ctx, server.URL, "token", 1, time.Hour, time.Second, false)
	}()

	waitHit(t, hits, 2*time.Second)
	cancel()

	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("CollectMetrics did not return after context cancel")
	}
}

func TestCollectMetricsRetriesProductAfterFailedFetch(t *testing.T) {
	// With the engagement update check on, a product whose findings fetch failed
	// must be fetched again on the next pass, even if its engagements did not change
	resetEngagementState(t, "retry-product")

	findingsHits := make(chan struct{}, 100)
	findingsRequests := 0
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/api/v2/products/":
			_, _ = w.Write([]byte(`{"next":"","results":[{"id":1,"prod_type":7,"name":"retry-product"}]}`))
		case "/api/v2/engagements/":
			_, _ = w.Write([]byte(`{"next":"","results":[{"id":1,"product":1,"updated":"2026-01-01T00:00:00Z"}]}`))
		case "/api/v2/product_types/":
			_, _ = w.Write([]byte(`{"results":[{"name":"type-7"}]}`))
		case "/api/v2/findings/":
			findingsRequests++ // one product and concurrency 1: requests are sequential
			findingsHits <- struct{}{}
			if findingsRequests == 1 {
				http.Error(w, "boom", http.StatusInternalServerError)
				return
			}
			_, _ = w.Write([]byte(`{"next":"","results":[]}`))
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(server.Close)

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		defer close(done)
		CollectMetrics(ctx, server.URL, "token", 1, 100*time.Millisecond, time.Second, true)
	}()
	t.Cleanup(func() {
		cancel()
		<-done
	})

	for i := 1; i <= 2; i++ {
		select {
		case <-findingsHits:
		case <-time.After(2 * time.Second):
			t.Fatalf("findings request %d did not happen: product was skipped after a failed fetch", i)
		}
	}
}

// resetEngagementState clears the package-level engagement state for product, which survives between tests and -count runs
func resetEngagementState(t *testing.T, product string) {
	t.Helper()
	clear := func() {
		defectdojo.MU.Lock()
		delete(defectdojo.PrevEngagementUpdateTimes, product)
		defectdojo.MU.Unlock()
	}
	clear()
	t.Cleanup(clear)
}
