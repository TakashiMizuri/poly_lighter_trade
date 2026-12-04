package engine

import (
	"context"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"poly-lighter.trade/bot/internal/exchange/lighter"
)

func TestVenuePreflightRetriesThenSucceeds(t *testing.T) {
	var hits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if hits.Add(1) == 1 {
			time.Sleep(600 * time.Millisecond)
		}
		w.Write([]byte(`{"code":200}`))
	}))
	defer srv.Close()

	cfg := testConfig()
	cfg.DryRun = false
	e := New(cfg, nil, lighter.NewHTTP(srv.URL), nil, nil, nil, nil, nil, nil)
	start := time.Now()
	err := e.venuePreflight(context.Background(), time.Now().Add(2*time.Second))
	elapsed := time.Since(start)
	if err != nil {
		t.Fatal(err)
	}
	if hits.Load() < 2 {
		t.Fatalf("hits=%d want a retry", hits.Load())
	}
	if elapsed > 1500*time.Millisecond {
		t.Fatalf("preflight took %s", elapsed)
	}
}

func TestVenuePreflightDoesNotRetryWithoutSendReserve(t *testing.T) {
	var hits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		time.Sleep(time.Second)
		w.Write([]byte(`{"code":200}`))
	}))
	defer srv.Close()

	cfg := testConfig()
	cfg.DryRun = false
	e := New(cfg, nil, lighter.NewHTTP(srv.URL), nil, nil, nil, nil, nil, nil)
	start := time.Now()
	err := e.venuePreflight(context.Background(), time.Now().Add(450*time.Millisecond))
	elapsed := time.Since(start)
	if err == nil {
		t.Fatal("expected unreachable")
	}
	if hits.Load() != 1 {
		t.Fatalf("hits=%d want 1", hits.Load())
	}
	if elapsed > 700*time.Millisecond {
		t.Fatalf("tight deadline took %s", elapsed)
	}
}

func TestVenuePreflightDryRunSkips(t *testing.T) {
	cfg := testConfig()
	e := New(cfg, nil, lighter.NewHTTP("http://127.0.0.1:1"), nil, nil, nil, nil, nil, nil)
	if err := e.venuePreflight(context.Background(), time.Now()); err != nil {
		t.Fatal(err)
	}
}
