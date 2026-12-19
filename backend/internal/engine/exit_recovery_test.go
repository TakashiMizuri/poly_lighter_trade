package engine

import (
	"context"
	"database/sql"
	"math"
	"net/http"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"poly-lighter.trade/bot/internal/exchange/lighter"
	"poly-lighter.trade/bot/internal/store"
	"poly-lighter.trade/bot/internal/strategy"
)

func TestTickNearExitDoesNotStartAccountOrPriceProbes(t *testing.T) {
	now := time.Now().UTC()
	// exitAt is exactly 100ms from now, inside the no-probe guard.
	boundary := now.Truncate(time.Second).Add(2 * time.Second)
	cfg := testConfig()
	cfg.DryRun = false
	cfg.ExitEarly = boundary.Sub(now) - 100*time.Millisecond
	// A non-nil signer enables the live branch; the guard must return before
	// any signer or probe method is called.
	e := New(cfg, nil, nil, &lighter.Signer{}, nil, nil, nil, nil, nil)
	var flatCalls, pxCalls atomic.Int32
	e.flatProbe = func(context.Context) (bool, lighter.Position, error) {
		flatCalls.Add(1)
		return false, lighter.Position{}, nil
	}
	e.pxProbe = func(context.Context) (float64, error) {
		pxCalls.Add(1)
		return 60000, nil
	}
	e.pos = &livePos{
		WindowTS: boundary.Add(-300 * time.Second).Unix(), Side: strategy.SideLong,
		Qty: 0.001, EntryPx: 60100, EquityBefore: 100,
		StopPx: 60024, EntryTS: float64(now.Unix()), ArmedAt: now.Add(-30 * time.Second),
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Millisecond)
	defer cancel()
	err := e.tick(ctx)
	if err == nil {
		t.Fatal("tick should wait for exitAt, not finish before the deadline")
	}
	if flatCalls.Load() != 0 || pxCalls.Load() != 0 {
		t.Fatalf("probes before exitAt: flat=%d px=%d", flatCalls.Load(), pxCalls.Load())
	}
}

func TestTickAtExitAtSendsReduceBeforeFlatProbe(t *testing.T) {
	st, err := store.Open(filepath.Join(t.TempDir(), "bot.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	now := time.Now().UTC()
	boundary := now.Truncate(time.Second).Add(2 * time.Second)
	ts := boundary.Add(-300 * time.Second).Unix()
	ctx := context.Background()
	if err := st.InsertWindow(ctx, store.Window{WindowTS: ts, Side: strategy.SideLong, State: StateInPosition}); err != nil {
		t.Fatal(err)
	}

	cfg := testConfig()
	cfg.DryRun = false
	cfg.ExitEarly = boundary.Sub(now) + 50*time.Millisecond // exitAt is already past
	e := New(cfg, st, nil, nil, nil, nil, nil, nil, nil)
	e.skipWaitNext = true
	closed := false
	e.marketCloseProbe = func(p *livePos) (float64, float64, error) {
		if p.WindowTS != ts {
			t.Fatalf("close window=%d want %d", p.WindowTS, ts)
		}
		closed = true
		return 60010, 0, nil
	}
	e.flatProbe = func(context.Context) (bool, lighter.Position, error) {
		if !closed {
			t.Fatal("flatness probe ran before the planned reduce")
		}
		return true, lighter.Position{}, nil
	}
	e.pxProbe = func(context.Context) (float64, error) {
		if !closed {
			t.Fatal("price probe ran before the planned reduce")
		}
		return 60000, nil
	}
	e.pos = &livePos{
		WindowTS: ts, Side: strategy.SideLong, Qty: 0.001, Notional: 60,
		EntryPx: 60100, EntryTS: float64(now.Unix()), EquityBefore: 100,
		StopPx: 60024.875, ArmedAt: now.Add(-30 * time.Second), SeenAcctOpen: true,
	}
	if err := e.tick(ctx); err != nil {
		t.Fatal(err)
	}
	if !closed {
		t.Fatal("planned reduce was not sent")
	}
	w, err := st.GetWindow(ctx, ts)
	if err != nil {
		t.Fatal(err)
	}
	if w.State != "closed" || w.ExitReason != "window_close" {
		t.Fatalf("state=%q reason=%q", w.State, w.ExitReason)
	}
	if strings.Contains(w.SkipReason, "exit_late") || e.global.LateStreak != 0 {
		t.Fatalf("early close must not be late: skip=%q streak=%d", w.SkipReason, e.global.LateStreak)
	}
}

func TestFinalizePastBoundaryMarksExitLate(t *testing.T) {
	st, err := store.Open(filepath.Join(t.TempDir(), "bot.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	ctx := context.Background()
	ts := time.Now().UTC().Unix() - 301 // its boundary is already in the past
	if err := st.InsertWindow(ctx, store.Window{WindowTS: ts, Side: strategy.SideLong, State: StateInPosition}); err != nil {
		t.Fatal(err)
	}
	e := New(testConfig(), st, nil, nil, nil, nil, nil, nil, nil)
	e.skipWaitNext = true
	e.marketCloseProbe = func(*livePos) (float64, float64, error) { return 60010, 0, nil }
	pos := &livePos{
		WindowTS: ts, Side: strategy.SideLong, Qty: 0.001, Notional: 60,
		EntryPx: 60100, EntryTS: float64(ts + 1), EquityBefore: 100,
		StopPx: 60024.875, ArmedAt: time.Now().Add(-time.Minute), SeenAcctOpen: true,
	}
	if err := e.finalizePosition(ctx, pos, "", 0, 0); err != nil {
		t.Fatal(err)
	}
	w, err := st.GetWindow(ctx, ts)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(w.SkipReason, "exit_late") || e.global.LateStreak != 1 {
		t.Fatalf("skip=%q streak=%d", w.SkipReason, e.global.LateStreak)
	}
}

func TestFinalizeSlowReduceAcrossBoundaryMarksExitLate(t *testing.T) {
	st, err := store.Open(filepath.Join(t.TempDir(), "bot.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	now := time.Now().UTC()
	boundary := now.Truncate(time.Second).Add(2 * time.Second)
	ts := boundary.Add(-300 * time.Second).Unix()
	ctx := context.Background()
	if err := st.InsertWindow(ctx, store.Window{WindowTS: ts, Side: strategy.SideLong, State: StateInPosition}); err != nil {
		t.Fatal(err)
	}
	e := New(testConfig(), st, nil, nil, nil, nil, nil, nil, nil)
	e.skipWaitNext = true
	e.marketCloseProbe = func(*livePos) (float64, float64, error) {
		// The reduce was attempted before the boundary but its network round
		// trip finished after it: the window was not confirmed flat in time.
		time.Sleep(time.Until(boundary) + 20*time.Millisecond)
		return 60010, 0, nil
	}
	pos := &livePos{
		WindowTS: ts, Side: strategy.SideLong, Qty: 0.001, Notional: 60,
		EntryPx: 60100, EntryTS: float64(now.Unix()), EquityBefore: 100,
		StopPx: 60024.875, ArmedAt: now.Add(-time.Minute), SeenAcctOpen: true,
	}
	if err := e.finalizePosition(ctx, pos, "", 0, 0); err != nil {
		t.Fatal(err)
	}
	w, err := st.GetWindow(ctx, ts)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(w.SkipReason, "exit_late") || e.global.LateStreak != 1 {
		t.Fatalf("skip=%q streak=%d", w.SkipReason, e.global.LateStreak)
	}
}

func TestFinalizeStopWithoutConfirmedFillLeavesPending(t *testing.T) {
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
	e.pxProbe = func(context.Context) (float64, error) { return 60_010, nil }
	pos := &livePos{
		WindowTS: ts, Side: strategy.SideLong, Qty: 0.001, Notional: 60,
		EntryPx: 60_100, EntryTS: float64(ts + 1), EquityBefore: 100,
		StopPx: 60_024.875, ArmedAt: time.Now().Add(-30 * time.Second), SeenAcctOpen: true,
		StopPath: store.SLPathExchange,
	}
	if err := e.finalizePosition(ctx, pos, "stop", 0, 0); err != nil {
		t.Fatal(err)
	}
	w, err := st.GetWindow(ctx, ts)
	if err != nil {
		t.Fatal(err)
	}
	if w.State != "exit_pending" || w.PnLUSD.Valid || w.LighterExitPx.Valid {
		t.Fatalf("last/mark must not book as fill: state=%q exit=%+v pnl=%+v", w.State, w.LighterExitPx, w.PnLUSD)
	}
	if e.unsettledWindow != ts {
		t.Fatalf("unsettled window=%d want %d", e.unsettledWindow, ts)
	}
}

func TestEnsureFlatBooksFillToUnsettledWindow(t *testing.T) {
	dir := t.TempDir()
	st, err := store.Open(filepath.Join(dir, "bot.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	ctx := context.Background()
	const ts = int64(710)
	const exitIdx = int64(808000599)
	w := store.Window{
		WindowTS: ts, Side: strategy.SideLong, State: "exit_pending", ExitReason: "window_close",
		Qty: nfStore(0.00056), Notional: nfStore(25.3), SLSlipBps: sql.NullFloat64{},
	}
	w.LighterEntryPx = nfStore(45220.5)
	if err := st.InsertWindow(ctx, w); err != nil {
		t.Fatal(err)
	}
	if err := st.InsertOrder(ctx, ts, "exit", "sent", exitIdx, "hash599", 0.00056, 45235, nil); err != nil {
		t.Fatal(err)
	}
	// A newer skipped window is what the buggy code attributed the flatten to.
	if err := st.InsertWindow(ctx, store.Window{WindowTS: ts + 300, Side: "skip", State: "skip", ExitReason: "skip", SkipReason: "late"}); err != nil {
		t.Fatal(err)
	}

	e := testEngineHTTP(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if r.URL.Path == "/api/v1/trades" {
			_, _ = w.Write([]byte(`{"code":200,"trades":[{"market_id":1,"price":"45236","size":"0.00056","usd_amount":"25.33","timestamp":1700000000000,"tx_hash":"hash599","ask_client_order_index":808000599}]}`))
			return
		}
		http.NotFound(w, r)
	})
	e.Store = st
	e.noteUnsettledWindow(ts)
	e.marketCloseProbe = func(p *livePos) (float64, float64, error) {
		if p.WindowTS != ts {
			t.Fatalf("flatten order attributed to window %d, want original %d", p.WindowTS, ts)
		}
		p.ExitClientIdx = exitIdx
		p.ExitHash = "hash599"
		e.notePendingClose(p, exitIdx, "hash599")
		return 0, 0, nil
	}
	var flats atomic.Int32
	e.flatProbe = func(context.Context) (bool, lighter.Position, error) {
		// First read in waitOpenPosition sees the residual; after the reduce
		// the account is flat.
		if flats.Add(1) == 1 {
			return false, lighter.Position{Size: 0.00056, Sign: 1}, nil
		}
		return true, lighter.Position{}, nil
	}
	if err := e.ensureFlat(ctx, "skip"); err != nil {
		t.Fatal(err)
	}
	// With no stream in this unit test ConfirmFill waits its full trades-only
	// budget even after the tape row appears, then returns the fill.
	deadline := time.Now().Add(9 * time.Second)
	for time.Now().Before(deadline) {
		got, _ := st.GetWindow(ctx, ts)
		if got.State == "closed" {
			if got.LighterExitPx.Float64 != 45236 {
				t.Fatalf("exit px=%v", got.LighterExitPx)
			}
			if math.Abs(got.RetBps.Float64-3.4289) > 0.01 {
				t.Fatalf("ret bps=%v", got.RetBps.Float64)
			}
			if e.unsettledWindow != 0 {
				t.Fatalf("unsettled window not cleared: %d", e.unsettledWindow)
			}
			return
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatal("emergency reduce fill was not booked to the original exit_pending window")
}

func nfStore(v float64) sql.NullFloat64 {
	return sql.NullFloat64{Float64: v, Valid: true}
}
