package engine

import (
	"context"
	"errors"
	"fmt"
	"time"

	"poly-lighter.trade/bot/internal/clock"
	"poly-lighter.trade/bot/internal/strategy"
)

// errAccountNotFlat means a live position is still open, so this window cannot enter.
var errAccountNotFlat = errors.New("account not flat")

// readySendReserve is the time ensureReady leaves for the entry IOC after a refresh.
const readySendReserve = 700 * time.Millisecond

func (e *Engine) Bootstrap(ctx context.Context) error {
	g, err := e.Store.LoadGlobal(ctx)
	if err != nil {
		return err
	}
	if e.Cfg.KillSwitch {
		g.KillSwitch = true
	}
	if g.GoLiveTS == 0 {
		g.GoLiveTS = time.Now().Unix()
	}
	e.global = g
	e.bootWindow = clock.WindowOf(e.now())
	if e.Signer != nil && !e.Cfg.DryRun {
		if err := e.Signer.UpdateLeverage(ctx, e.Cfg.Symbol, e.Cfg.Leverage); err != nil {
			e.Log.Warn("update leverage", "err", err, "leverage", e.Cfg.Leverage)
			e.alert(ctx, "warn", "leverage", fmt.Sprintf("не выставили %gx на бирже: %v", e.Cfg.Leverage, err))
		} else {
			e.Log.Info("leverage set", "symbol", e.Cfg.Symbol, "leverage", e.Cfg.Leverage)
		}
	}
	e.restoreUnsettledWindow(ctx)
	if err := e.ensureFlat(ctx, "boot"); err != nil {
		e.Log.Error("boot flatten", "err", err)
		e.halt(ctx, "boot_flatten")
	}
	e.repairUnconfirmedExits(ctx)
	eq, _ := e.equity(ctx)
	if eq > 0 && g.StartEquity == 0 {
		g.StartEquity = eq
		g.PeakEquity = eq
		g.ShadowEquity = eq
	}
	if eq > g.PeakEquity {
		g.PeakEquity = eq
	}
	e.mu.Lock()
	e.global = g
	e.mu.Unlock()
	e.persistGlobal(ctx)
	_ = e.Store.InsertEquity(ctx, time.Now().Unix(), "live", eq)
	e.alert(ctx, "info", "boot", fmt.Sprintf("POLY_LIGHTER_1 онлайн · %s · lev=%.1fx · frac=%.2f · equity=%.2f", e.Cfg.Network, e.Cfg.Leverage, e.Cfg.EquityFraction, eq))
	go func() {
		if err := e.syncClock(context.Background(), 3); err != nil {
			e.Log.Debug("binance clock telemetry unavailable", "err", err)
		}
	}()
	return nil
}

func (e *Engine) Run(ctx context.Context) {
	go e.repairExitsLoop(ctx)
	go e.watchStopPrices(ctx)
	for {
		if ctx.Err() != nil {
			return
		}
		if err := e.tick(ctx); err != nil {
			if ctx.Err() != nil {
				return
			}
			e.Log.Error("tick", "err", err)
			time.Sleep(200 * time.Millisecond)
		}
	}
}

func (e *Engine) repairExitsLoop(ctx context.Context) {
	t := time.NewTicker(20 * time.Second)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			c, cancel := context.WithTimeout(context.Background(), 4*time.Second)
			e.repairUnconfirmedExits(c)
			cancel()
		}
	}
}

func (e *Engine) retryNakedFlatten(ctx context.Context) {
	e.mu.Lock()
	need := e.needsFlatten
	last := e.flattenTry
	e.mu.Unlock()
	if !need || time.Since(last) < 2*time.Second {
		return
	}
	e.mu.Lock()
	e.flattenTry = time.Now()
	e.mu.Unlock()
	if err := e.ensureFlat(ctx, "settle"); err != nil {
		e.Log.Warn("settle flatten", "err", err)
		return
	}
	e.mu.Lock()
	e.needsFlatten = false
	e.mu.Unlock()
}

func (e *Engine) tick(ctx context.Context) error {
	e.retryNakedFlatten(ctx)
	if e.isHalted() {
		e.setState(StateHalt)
		if err := e.ensureFlat(ctx, "halt"); err == nil {
			e.noteHaltedFlat(ctx)
		}
		return clock.SleepUntil(ctx, time.Now().Add(time.Second), time.Now)
	}
	now := e.now()
	ts := clock.WindowOf(now)

	e.mu.Lock()
	pos := e.pos
	e.mu.Unlock()
	if pos != nil {
		exitAt := time.Unix(pos.WindowTS, 0).UTC().Add(time.Duration(clock.WindowSec)*time.Second - e.Cfg.ExitEarly)
		// The scheduled close must not start with an account/price probe: those
		// calls can take seconds and used to push the reduce past the boundary.
		// A stop breach already observed by the stream watcher is still handled
		// first, using its saved price.
		if !now.Before(exitAt) {
			if !e.Cfg.DryRun && e.Signer != nil {
				if hit := e.takeStopHit(pos.WindowTS); hit != nil {
					if reason, px, fee, ok := e.resolveStopWatchdogAt(ctx, pos, hit.Px); ok {
						return e.settleWindow(ctx, pos, reason, px, fee)
					}
				}
			}
			return e.settleWindow(ctx, pos, "", 0, 0)
		}
		if !e.Cfg.DryRun && e.Signer != nil {
			// Price protection goes before any account read. A stream update
			// may have recorded the breach while this loop was busy elsewhere.
			if hit := e.takeStopHit(pos.WindowTS); hit != nil {
				if reason, px, fee, ok := e.resolveStopWatchdogAt(ctx, pos, hit.Px); ok {
					return e.settleWindow(ctx, pos, reason, px, fee)
				}
			}
			// Do not start a probe that could outlive the remaining lead. The
			// exchange-native stop stays live; the scheduled reduce runs at exitAt.
			if exitAt.Sub(now) <= 250*time.Millisecond {
				return e.waitForPositionTick(ctx, exitAt, pos)
			}
			// Local stop watchdog (SLA backup for native SL). Polls flatness first
			// so we do not CancelAll a live exchange stop on DNS flaps.
			if reason, px, fee, ok := e.resolveStopWatchdog(ctx, pos); ok {
				return e.settleWindow(ctx, pos, reason, px, fee)
			}
			if reason, px, fee, ok := e.detectExit(ctx, pos); ok {
				return e.settleWindow(ctx, pos, reason, px, fee)
			}
		} else if e.Cfg.DryRun && pos.StopPx > 0 {
			if px, err := e.btcPx(ctx); err == nil && strategy.StopHit(px, pos.Side, pos.StopPx) {
				e.Log.Info("dry-run stop hit", "px", px, "stop", pos.StopPx, "side", pos.Side)
				return e.settleWindow(ctx, pos, "stop", px, 0)
			}
		}
		now = e.now()
		if !now.Before(exitAt) {
			return e.settleWindow(ctx, pos, "", 0, 0)
		}
		if now.Sub(time.Unix(0, int64(pos.EntryTS*1e9))) > e.Cfg.HaltPositionMax && pos.EntryTS > 0 {
			e.halt(ctx, "position_over_6m")
			return e.settleWindow(ctx, pos, "halt_age", 0, 0)
		}
		nextTS := pos.WindowTS + clock.WindowSec
		nextOpen := time.Unix(nextTS, 0).UTC()
		prewarmNext := nextOpen.Add(-time.Duration(e.Cfg.PrewarmSeconds * float64(time.Second)))
		// Arm next until exitAt — do not stop 2s early; close still needs the loop,
		// but a late arm retry beats arriving at waitNextOpen with no market.
		if !now.Before(prewarmNext) && now.Before(exitAt) {
			e.mu.Lock()
			armedNext := e.armedFor == nextTS
			e.mu.Unlock()
			if !armedNext {
				if err := e.arm(ctx, nextTS); err != nil {
					e.Log.Warn("arm next", "err", err, "ts", nextTS)
				}
			}
		}
		pollAt := e.now().Add(time.Second)
		if pollAt.After(exitAt) {
			pollAt = exitAt
		}
		return e.waitForPositionTick(ctx, pollAt, pos)
	}

	// Restart mid-window: never enter the boot window.
	if ts == e.bootWindow && now.Unix() > ts {
		return e.waitNextOpen(ctx, ts+clock.WindowSec)
	}

	// Prewarm current if we arrived early (clock just crossed into last 15s of previous).
	if now.Unix() < ts {
		return e.waitNextOpen(ctx, ts)
	}

	return e.decide(ctx, ts)
}

func (e *Engine) waitNextOpen(ctx context.Context, next int64) error {
	e.beginTrace(next)
	serverOpen := time.Unix(next, 0).UTC()
	initialPrewarm := serverOpen.Add(-time.Duration(e.Cfg.PrewarmSeconds * float64(time.Second)))
	if e.now().Before(initialPrewarm) {
		e.setState(StateIdle)
		if err := clock.SleepUntil(ctx, initialPrewarm, e.now); err != nil {
			return err
		}
	}
	if e.now().Before(serverOpen.Add(-3 * time.Second)) {
		// Binance remains a best-effort reference for the dashboard. Never wait
		// on it while scheduling or preparing a live entry.
		go func() {
			cctx, cancel := context.WithTimeout(ctx, 4*time.Second)
			defer cancel()
			if err := e.syncClock(cctx, 3); err != nil {
				e.Log.Debug("binance clock telemetry unavailable", "err", err)
			}
		}()
	}
	// Chrony/NTP disciplines the host's system UTC clock. Binance API time is
	// not used to move the boundary or determine the entry deadline.
	scheduleOpen := serverOpen
	prewarm := scheduleOpen.Add(-time.Duration(e.Cfg.PrewarmSeconds * float64(time.Second)))
	if e.now().Before(prewarm) {
		if err := clock.SleepUntil(ctx, prewarm, e.now); err != nil {
			return err
		}
	}
	e.mu.Lock()
	alreadyArmed := e.armedFor == next
	e.mu.Unlock()
	// Once :00 has passed, a blocking arm here is what pushes decide past T+2.
	// decide arms under the entry deadline instead.
	if !alreadyArmed && e.now().Before(serverOpen) {
		tArm := time.Now()
		if err := e.arm(ctx, next); err != nil {
			e.Log.Warn("arm", "err", err, "ts", next)
		}
		e.traceDur("arm", tArm)
	}
	// After a window close we often arrive past :00. Do not spend REST budget
	// here — decide must still fit in T+2s. Ready state was set in settle.
	if e.now().Before(scheduleOpen) {
		tReady := time.Now()
		rctx, cancel := context.WithDeadline(ctx, scheduleOpen.Add(-200*time.Millisecond))
		_ = e.refreshReady(rctx)
		cancel()
		e.traceDur("ready", tReady)
		for e.now().Before(scheduleOpen.Add(-1200 * time.Millisecond)) {
			rctx, cancel := context.WithDeadline(ctx, scheduleOpen.Add(-800*time.Millisecond))
			_ = e.refreshReady(rctx)
			cancel()
			wake := e.now().Add(time.Second)
			if wake.After(scheduleOpen.Add(-1200 * time.Millisecond)) {
				wake = scheduleOpen.Add(-1200 * time.Millisecond)
			}
			if err := clock.SleepUntil(ctx, wake, e.now); err != nil {
				return err
			}
		}
		if err := clock.SleepUntil(ctx, scheduleOpen, e.now); err != nil {
			return err
		}
	}
	return e.decide(ctx, next)
}

func (e *Engine) refreshReady(ctx context.Context) error {
	var eq float64
	var flat bool
	if e.HTTP != nil {
		acc, err := e.HTTP.Account(ctx, e.Cfg.AccountIndex)
		if err != nil {
			return err
		}
		eq = acc.Equity()
		_, open := acc.Position(e.Cfg.Symbol, e.Markets[e.Cfg.Symbol].MarketID)
		flat = !open
	} else {
		var err error
		eq, err = e.equity(ctx)
		if err != nil {
			return err
		}
		flat = true
	}
	px, err := e.btcPx(ctx)
	if err != nil {
		return err
	}
	if px <= 0 || eq <= 0 {
		return fmt.Errorf("invalid ready values: equity=%v price=%v", eq, px)
	}
	e.mu.Lock()
	e.readyEq, e.readyPx, e.readyAt = eq, px, time.Now()
	e.readyOK = flat || e.Cfg.DryRun
	e.mu.Unlock()
	if !flat && !e.Cfg.DryRun {
		go func() {
			fctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			if err := e.ensureFlat(fctx, "prewarm"); err != nil {
				e.Log.Error("prewarm flatten", "err", err)
			}
		}()
		return errAccountNotFlat
	}
	return nil
}

// ensureReady returns equity and price for an entry. A snapshot older than 5s
// gets one account+price read, capped so the IOC still fits before deadline.
func (e *Engine) ensureReady(ctx context.Context, deadline time.Time) (float64, float64, error) {
	if eq, px, ok := e.readySnapshot(); ok && !e.closeInFlight() {
		return eq, px, nil
	}
	budget := time.Until(deadline) - readySendReserve
	if budget < 80*time.Millisecond {
		return 0, 0, fmt.Errorf("equity/price/flat state is not fresh and no time to refresh")
	}
	if budget > 450*time.Millisecond {
		budget = 450 * time.Millisecond
	}
	rctx, cancel := context.WithTimeout(ctx, budget)
	defer cancel()
	if err := e.refreshReady(rctx); err != nil {
		return 0, 0, err
	}
	e.clearPendingClose()
	eq, px, ok := e.readySnapshot()
	if !ok {
		return 0, 0, fmt.Errorf("equity/price/flat state is not fresh from prewarm")
	}
	return eq, px, nil
}

func (e *Engine) readySnapshot() (eq, px float64, ok bool) {
	e.mu.Lock()
	defer e.mu.Unlock()
	ok = e.readyOK && e.readyEq > 0 && e.readyPx > 0 && !e.readyAt.IsZero() && time.Since(e.readyAt) <= 5*time.Second
	return e.readyEq, e.readyPx, ok
}

func (e *Engine) markReadyAfterClose(px, eq float64, flat bool) {
	e.mu.Lock()
	defer e.mu.Unlock()
	if eq > 0 {
		e.readyEq = eq
	}
	if px > 0 {
		e.readyPx = px
		e.readyAt = time.Now()
	}
	e.readyOK = flat && e.readyEq > 0 && e.readyPx > 0 && !e.readyAt.IsZero() && time.Since(e.readyAt) <= 5*time.Second
}

func (e *Engine) sleepToExit(ctx context.Context, ts int64) error {
	e.shadowAsync(ts)
	if e.isHalted() {
		// Stay in HALT and return to the Run/tick halt loop — do not arm/decide
		// the next window (that would flash DECIDE/IDLE while kill-switch is on).
		e.setState(StateHalt)
		return clock.SleepUntil(ctx, e.now().Add(time.Second), e.now)
	}
	e.setState(StateIdle)
	return e.waitNextOpen(ctx, ts+clock.WindowSec)
}

func (e *Engine) setState(s string) {
	e.mu.Lock()
	prev := e.state
	e.state = s
	e.mu.Unlock()
	if prev != s && e.Log != nil {
		e.Log.Info("state", "from", prev, "to", s)
	}
}
