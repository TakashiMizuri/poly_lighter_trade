package engine

import (
	"context"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"poly-lighter.trade/bot/internal/exchange/lighter"
	"poly-lighter.trade/bot/internal/store"
	"poly-lighter.trade/bot/internal/strategy"
)

func TestStopHitKeepsFirstObservationAndWindow(t *testing.T) {
	e := New(testConfig(), nil, nil, nil, nil, nil, nil, nil, nil)
	e.noteStopHit(1, 100)
	e.noteStopHit(1, 99) // same breach: keep the first observed price
	h := e.takeStopHit(1)
	if h == nil || h.Px != 100 {
		t.Fatalf("hit=%+v want first price 100", h)
	}
	if e.takeStopHit(1) != nil {
		t.Fatal("hit must be one-shot")
	}
	e.noteStopHit(2, 50)
	if h := e.takeStopHit(1); h != nil {
		t.Fatalf("wrong window hit leaked: %+v", h)
	}
}

func TestWatchStopPricesRecordsBreachFromPriceUpdate(t *testing.T) {
	e := New(testConfig(), nil, nil, nil, nil, nil, nil, nil, nil)
	updates := make(chan struct{}, 1)
	e.priceWake = updates
	var probes atomic.Int32
	e.pxProbe = func(context.Context) (float64, error) {
		probes.Add(1)
		return 99.9, nil
	}
	e.pos = &livePos{
		WindowTS: 42, Side: strategy.SideLong, StopPx: 100,
		ArmedAt: time.Now().Add(-3 * time.Second),
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go e.watchStopPrices(ctx)
	updates <- struct{}{}
	select {
	case <-e.stopHitWake:
	case <-time.After(time.Second):
		t.Fatal("price update did not record a stop hit")
	}
	if h := e.takeStopHit(42); h == nil || h.Px != 99.9 {
		t.Fatalf("hit=%+v", h)
	}
	// A non-crossing update must not record anything.
	e.pxProbe = func(context.Context) (float64, error) { return 100.1, nil }
	updates <- struct{}{}
	select {
	case <-e.stopHitWake:
		t.Fatal("non-crossing price must not wake the stop path")
	case <-time.After(50 * time.Millisecond):
	}
}

func TestWaitForPositionTickWakesOnRecordedHit(t *testing.T) {
	e := New(testConfig(), nil, nil, nil, nil, nil, nil, nil, nil)
	e.noteStopHit(42, 100)
	start := time.Now()
	err := e.waitForPositionTick(context.Background(), time.Now().Add(time.Second), &livePos{WindowTS: 42})
	if err != nil {
		t.Fatal(err)
	}
	if elapsed := time.Since(start); elapsed > 250*time.Millisecond {
		t.Fatalf("woke after %s; want immediate wake, not the one-second deadline", elapsed)
	}
}

func TestDetectExitAccountReadIsBounded(t *testing.T) {
	slow := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		select {
		case <-time.After(2 * time.Second):
		case <-r.Context().Done():
		}
	}))
	defer slow.Close()

	e := New(testConfig(), nil, lighter.NewHTTP(slow.URL), nil, nil, nil, nil, nil, nil)
	pos := &livePos{
		WindowTS: 42, Side: strategy.SideLong, StopPx: 100,
		ArmedAt: time.Now().Add(-5 * time.Second), SeenAcctOpen: true,
	}
	start := time.Now()
	if _, _, _, ok := e.detectExit(context.Background(), pos); ok {
		t.Fatal("slow account read must not produce an exit")
	}
	if elapsed := time.Since(start); elapsed > 1500*time.Millisecond {
		t.Fatalf("passive account read blocked exit loop for %s", elapsed)
	}
}

func TestFinalizePersistsStopPathAndObservedPrice(t *testing.T) {
	st, err := store.Open(filepath.Join(t.TempDir(), "bot.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()

	ts := midWindowTS(t)
	ctx := context.Background()
	if err := st.InsertWindow(ctx, store.Window{WindowTS: ts, Side: strategy.SideLong, State: StateInPosition}); err != nil {
		t.Fatal(err)
	}
	e := New(testConfig(), st, nil, nil, nil, nil, nil, nil, nil)
	e.skipWaitNext = true
	e.flatProbe = func(context.Context) (bool, lighter.Position, error) {
		return true, lighter.Position{}, nil
	}
	pos := &livePos{
		WindowTS: ts, Side: strategy.SideLong, Qty: 0.001, Notional: 60,
		EntryPx: 60_100, EntryTS: float64(ts + 1), EquityBefore: 100,
		StopPx: 60_024.875, StopClientIdx: 42, ArmedAt: time.Now().Add(-30 * time.Second),
		SeenAcctOpen: true, StopPath: store.SLPathWatchdog, StopObservedPx: 60_019,
	}
	if err := e.finalizePosition(ctx, pos, "stop", 60_015, 0); err != nil {
		t.Fatal(err)
	}
	w, err := st.GetWindow(ctx, ts)
	if err != nil {
		t.Fatal(err)
	}
	if w.ExitReason != "sl" || w.SLPath != store.SLPathWatchdog {
		t.Fatalf("exit_reason=%q sl_path=%q", w.ExitReason, w.SLPath)
	}
	if !w.StopObservedPx.Valid || w.StopObservedPx.Float64 != 60_019 {
		t.Fatalf("stop_observed_px=%+v", w.StopObservedPx)
	}
	if !w.SLSlipBps.Valid {
		t.Fatal("sl_slip_bps missing")
	}
}
