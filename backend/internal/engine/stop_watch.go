package engine

import (
	"context"
	"time"

	"poly-lighter.trade/bot/internal/strategy"
)

// stopHit is the first stream observation that crossed the live stop. It is
// intentionally kept as a one-shot value: the watchdog that handles it may run
// after the price has already moved back, and must still honour the observed
// breach.
type stopHit struct {
	WindowTS int64
	Px       float64
}

// watchStopPrices is the fast path that used to be hidden behind the one-second
// hold-loop sleep and its HTTP account read. It only reads the in-memory
// stream quote and records a hit; all exchange calls remain in the main loop.
func (e *Engine) watchStopPrices(ctx context.Context) {
	updates := e.priceUpdates()
	if updates == nil {
		return
	}
	for {
		select {
		case <-ctx.Done():
			return
		case <-updates:
			e.mu.Lock()
			pos := e.pos
			e.mu.Unlock()
			if pos == nil || pos.StopPx <= 0 || (!pos.ArmedAt.IsZero() && time.Since(pos.ArmedAt) < 2*time.Second) {
				continue
			}
			px, ok := e.fastPrice(ctx)
			if ok && strategy.StopHit(px, pos.Side, pos.StopPx) {
				e.noteStopHit(pos.WindowTS, px)
			}
		}
	}
}

func (e *Engine) priceUpdates() <-chan struct{} {
	if e.priceWake != nil {
		return e.priceWake
	}
	if e.HTTP != nil && e.HTTP.Stream != nil {
		return e.HTTP.Stream.PriceUpdates()
	}
	return nil
}

// fastPrice reads the already-received stream price without calling REST. A
// stale or absent quote is left to the regular watchdog in tick.
func (e *Engine) fastPrice(ctx context.Context) (float64, bool) {
	if e.pxProbe != nil {
		px, err := e.pxProbe(ctx)
		return px, err == nil && px > 0
	}
	if e.HTTP != nil && e.HTTP.Stream != nil {
		return e.HTTP.Stream.FreshLastPrice()
	}
	return 0, false
}

func (e *Engine) noteStopHit(windowTS int64, px float64) {
	if windowTS == 0 || px <= 0 {
		return
	}
	e.stopHitMu.Lock()
	if e.stopHit == nil || e.stopHit.WindowTS != windowTS {
		e.stopHit = &stopHit{WindowTS: windowTS, Px: px}
	}
	e.stopHitMu.Unlock()
	select {
	case e.stopHitWake <- struct{}{}:
	default:
	}
}

// takeStopHit consumes the hit for the current position. A hit left over from
// an earlier window is discarded; the next price update will create a fresh one.
func (e *Engine) takeStopHit(windowTS int64) *stopHit {
	e.stopHitMu.Lock()
	h := e.stopHit
	e.stopHit = nil
	e.stopHitMu.Unlock()
	if h == nil || h.WindowTS != windowTS {
		return nil
	}
	return h
}

// waitForPositionTick replaces the plain hold sleep. A stream price update
// wakes the main loop immediately, so the stop watchdog runs without waiting
// for the next one-second poll (or for an account read to time out first).
func (e *Engine) waitForPositionTick(ctx context.Context, until time.Time, pos *livePos) error {
	timer := time.NewTimer(time.Until(until))
	defer timer.Stop()
	for {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-timer.C:
			return nil
		case <-e.stopHitWake:
			if pos != nil {
				e.stopHitMu.Lock()
				hit := e.stopHit
				e.stopHitMu.Unlock()
				if hit != nil && hit.WindowTS == pos.WindowTS {
					return nil
				}
			}
		}
	}
}
