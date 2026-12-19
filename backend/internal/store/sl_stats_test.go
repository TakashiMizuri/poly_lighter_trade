package store

import (
	"context"
	"database/sql"
	"math"
	"path/filepath"
	"testing"
)

func nf(v float64) sql.NullFloat64 { return sql.NullFloat64{Float64: v, Valid: true} }

func TestComputeSLStatsSplitsWatchdogDetectionAndFill(t *testing.T) {
	st, err := Open(filepath.Join(t.TempDir(), "bot.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	ctx := context.Background()

	// Watchdog long: entry 100, stop 99.875. The first observed last was
	// 99.8625 (1.25 bps past the stop), the fill was 99.867 (0.45 bps better
	// than that observed price, still 0.8 bps worse than the stop).
	if err := st.InsertWindow(ctx, Window{
		WindowTS: 1, Side: "long", State: "closed", ExitReason: "sl",
		LighterEntryPx: nf(100), LighterExitPx: nf(99.867), StopPx: nf(99.875),
		SLSlipBps: nf(0.8), StopObservedPx: nf(99.8625),
		SLPath: SLPathWatchdog, Notional: nf(100), Qty: nf(1), RetBps: nf(-13.3),
	}); err != nil {
		t.Fatal(err)
	}
	// Exchange-stop short: no local observed price, 1.5 bps worse than plan.
	if err := st.InsertWindow(ctx, Window{
		WindowTS: 301, Side: "short", State: "closed", ExitReason: "sl",
		LighterEntryPx: nf(100), LighterExitPx: nf(100.14), StopPx: nf(100.125),
		SLSlipBps: nf(1.5), SLPath: SLPathExchange, Notional: nf(100),
		Qty: nf(1), RetBps: nf(-14),
	}); err != nil {
		t.Fatal(err)
	}
	// A non-SL row must not leak into any stop-loss aggregate.
	if err := st.InsertWindow(ctx, Window{
		WindowTS: 601, Side: "long", State: "closed", ExitReason: "window_close",
		LighterEntryPx: nf(100), LighterExitPx: nf(101), SLSlipBps: nf(99),
		Notional: nf(100), RetBps: nf(100),
	}); err != nil {
		t.Fatal(err)
	}

	stt, err := st.ComputeStats(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if stt.NSL != 2 || stt.SLMeanBps < 1.1499 || stt.SLMeanBps > 1.1501 {
		t.Fatalf("n_sl=%d mean=%v", stt.NSL, stt.SLMeanBps)
	}
	if stt.SLP50Bps != 0.8 || stt.SLP90Bps != 0.8 || stt.SLMaxBps != 1.5 {
		t.Fatalf("p50=%v p90=%v max=%v", stt.SLP50Bps, stt.SLP90Bps, stt.SLMaxBps)
	}
	if math.Abs(stt.SLCostUSD-0.023) > 1e-9 {
		t.Fatalf("cost=%v", stt.SLCostUSD)
	}
	if stt.SLWatchdogN != 1 || stt.SLWatchdogBps != 0.8 || stt.SLExchangeN != 1 || stt.SLExchangeBps != 1.5 {
		t.Fatalf("paths: watchdog n=%d mean=%v, exchange n=%d mean=%v",
			stt.SLWatchdogN, stt.SLWatchdogBps, stt.SLExchangeN, stt.SLExchangeBps)
	}
	if stt.SLSeenN != 1 || math.Abs(stt.SLSeenBps-1.25) > 1e-9 || math.Abs(stt.SLAfterSeenBps-(-0.45)) > 1e-9 {
		t.Fatalf("seen n=%d mean=%v after=%v", stt.SLSeenN, stt.SLSeenBps, stt.SLAfterSeenBps)
	}
}

func TestListUnconfirmedExitsIncludesSLWithCanceledStop(t *testing.T) {
	st, err := Open(filepath.Join(t.TempDir(), "bot.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	ctx := context.Background()
	if err := st.InsertWindow(ctx, Window{
		WindowTS: 1, Side: "long", State: "exit_pending", ExitReason: "sl",
		LighterEntryPx: nf(100), StopPx: nf(99.875),
	}); err != nil {
		t.Fatal(err)
	}
	// A confirmed SL books the stop as canceled after CancelAll; its client id
	// must still be offered to repair so the actual fill can be read from tape.
	if err := st.InsertOrder(ctx, 1, "stop_loss", "canceled", 777, "stop-hash", 1, 99.875, nil); err != nil {
		t.Fatal(err)
	}
	// A canceled stop on a plain window_close is not its exit order.
	if err := st.InsertWindow(ctx, Window{
		WindowTS: 2, Side: "long", State: "exit_pending", ExitReason: "window_close",
		LighterEntryPx: nf(100), StopPx: nf(99.875),
	}); err != nil {
		t.Fatal(err)
	}
	if err := st.InsertOrder(ctx, 2, "stop_loss", "canceled", 888, "stop-hash2", 1, 99.875, nil); err != nil {
		t.Fatal(err)
	}
	rows, err := st.ListUnconfirmedExits(ctx, 0)
	if err != nil {
		t.Fatal(err)
	}
	if len(rows) != 1 || rows[0].WindowTS != 1 || rows[0].ClientIdx != 777 {
		t.Fatalf("rows=%+v", rows)
	}
	if err := st.UpdateWindowSLSlip(ctx, 1, 1.25); err != nil {
		t.Fatal(err)
	}
	w, err := st.GetWindow(ctx, 1)
	if err != nil {
		t.Fatal(err)
	}
	if !w.SLSlipBps.Valid || w.SLSlipBps.Float64 != 1.25 {
		t.Fatalf("sl_slip_bps=%+v", w.SLSlipBps)
	}
}
