package engine

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"math"
	"time"

	"poly-lighter.trade/bot/internal/exchange/lighter"
	"poly-lighter.trade/bot/internal/store"
	"poly-lighter.trade/bot/internal/strategy"
)

func (e *Engine) arm(ctx context.Context, ts int64) error {
	if e.PM == nil {
		return fmt.Errorf("polymarket client is nil")
	}
	if e.HTTP != nil && !e.Cfg.DryRun {
		raw := e.HTTP.BaseURL
		go func() {
			wctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
			defer cancel()
			if err := lighter.WarmResolve(wctx, raw); err != nil {
				e.Log.Warn("lighter dns warm", "err", err)
			}
		}()
	}
	e.mu.Lock()
	holding := e.pos != nil
	e.mu.Unlock()
	if !holding {
		e.setState(StateArming)
	}
	slug := e.Cfg.EventSlug(ts)
	mkt, err := e.PM.Resolve(ctx, slug)
	if err != nil {
		e.mu.Lock()
		e.armedFor = 0
		e.mu.Unlock()
		return err
	}
	e.mu.Lock()
	e.armedFor = ts
	e.armedMarket = mkt
	e.mu.Unlock()
	e.PM.Arm(ts, mkt)
	warmCh := make(chan time.Duration, 1)
	go func() {
		wctx, cancel := context.WithTimeout(ctx, 1200*time.Millisecond)
		defer cancel()
		started := time.Now()
		e.PM.WarmREST(wctx, mkt)
		warmCh <- time.Since(started)
	}()
	if e.Signer != nil && !e.Cfg.DryRun {
		nctx, cancel := context.WithTimeout(ctx, 700*time.Millisecond)
		tNonce := time.Now()
		if err := e.Signer.PrepareNonce(nctx); err != nil {
			e.Log.Warn("prewarm nonce", "err", err, "ts", ts)
		}
		e.traceDur("nonce", tNonce)
		cancel()
	}
	select {
	case elapsed := <-warmCh:
		e.traceDurElapsed("warm_book", elapsed)
	case <-ctx.Done():
	}
	e.Log.Info("armed", "ts", ts, "slug", slug)
	return nil
}

func (e *Engine) decide(ctx context.Context, ts int64) error {
	e.beginTrace(ts)
	e.stampLateStart()
	if e.isHalted() {
		e.setState(StateHalt)
	} else {
		e.setState(StateDecide)
	}
	e.Log.Info("decide", "ts", ts, "elapsed_ms", e.now().Sub(time.Unix(ts, 0).UTC()).Milliseconds())
	if e.consumedTS == ts {
		return e.sleepToExit(ctx, ts)
	}
	tHas := time.Now()
	exists, err := e.Store.HasWindow(ctx, ts)
	e.traceDur("has_window", tHas)
	if err != nil {
		return err
	}
	if exists {
		e.consumedTS = ts
		return e.sleepToExit(ctx, ts)
	}
	e.consumedTS = ts

	w := store.Window{WindowTS: ts, Side: strategy.SideSkip, State: "decide"}
	e.stampClock(&w)

	if e.isHalted() {
		return e.finishSkip(ctx, w, "halt", "halted")
	}

	_, earliest, latest := e.entryElapsed(ts)
	if earliest < 0 {
		return e.finishSkip(ctx, w, "clock", "system UTC is still before window open")
	}
	if latest >= e.Cfg.EntryMaxLag {
		return e.finishSkip(ctx, w, "late", "past T+2s")
	}

	e.mu.Lock()
	mkt := e.armedMarket
	armed := e.armedFor == ts
	e.mu.Unlock()
	// Arm under the entry deadline. A resolve that starts after :00 must not
	// run the full prewarm budget and push the quote past T+2.
	deadline := e.entryDeadline(ts)
	if !armed {
		tArm := time.Now()
		actx, acancel := context.WithDeadline(ctx, deadline)
		err := e.arm(actx, ts)
		acancel()
		e.traceDur("arm", tArm)
		if err != nil {
			return e.finishSkip(ctx, w, "no_market", err.Error())
		}
		e.mu.Lock()
		mkt = e.armedMarket
		e.mu.Unlock()
	}
	if mkt.TokenUp == "" {
		return e.finishSkip(ctx, w, "no_market", "empty tokens")
	}

	qctx, qcancel := context.WithDeadline(ctx, deadline)
	tQ := time.Now()
	q, err := e.PM.SnapshotUp(qctx, mkt, e.now(), time.Second)
	qcancel()
	e.traceDur("quote", tQ)
	elapsed, _, _ := e.entryElapsed(ts)
	e.traceOpenTo("quote", time.Unix(ts, 0).Add(elapsed))
	if err != nil {
		if _, _, latest := e.entryElapsed(ts); latest >= e.Cfg.EntryMaxLag {
			return e.finishSkip(ctx, w, "late", "quote unavailable before T+2s: "+err.Error())
		}
		return e.finishSkip(ctx, w, "bad_quote", err.Error())
	}
	ok, why := strategy.QuoteOK(q, e.Cfg.MaxSpread, 1.0, e.now())
	if !ok {
		w.QuoteSource = q.Source
		w.PUp = q.MidUp()
		w.Spread = q.Spread()
		return e.finishSkip(ctx, w, why, why)
	}
	pUp := q.MidUp()
	pDown := 1 - pUp
	if q.HasDown && q.BidDown > 0 && q.AskDown > 0 {
		pDown = (q.BidDown + q.AskDown) / 2
	}
	side, skipReason, both := strategy.DecideSide(pUp, e.Cfg.Threshold)
	decisionTime := e.entryClock()
	w.DecisionTS = float64(decisionTime.UnixNano()) / 1e9
	quoteTime := e.correctedTime(q.Recv)
	w.QuoteTS = float64(quoteTime.UnixNano()) / 1e9
	w.PUp, w.PDown, w.Spread = pUp, pDown, q.Spread()
	w.QuoteSource = q.Source
	w.PMFav = sql.NullFloat64{Float64: math.Max(pUp, pDown), Valid: true}
	e.traceOpenTo("decide", e.correctedTime(time.Now()).UTC())
	e.mu.Lock()
	e.lastQuote = q
	e.mu.Unlock()
	e.Log.Info("quote", "ts", ts, "source", q.Source, "p_up", pUp, "p_down", pDown, "spread", q.Spread(), "side", side, "skip", skipReason, "bid_up", q.BidUp, "ask_up", q.AskUp)

	if both {
		e.alert(ctx, "error", "quote", fmt.Sprintf("обе стороны ≥ %.2f — skip", e.Cfg.Threshold))
		return e.finishSkip(ctx, w, "both_ge_th", "both >= threshold")
	}
	if side == strategy.SideSkip {
		return e.finishSkip(ctx, w, skipReason, skipReason)
	}
	w.EntryLagMS = sql.NullFloat64{Float64: (w.DecisionTS - float64(ts)) * 1000, Valid: true}

	if _, _, latest := e.entryElapsed(ts); latest >= e.Cfg.EntryMaxLag {
		return e.finishSkip(ctx, w, "late", "late after quote")
	}

	// One refresh inside the time left for the order. A stale prewarm snapshot
	// must not drop a signal that still fits in T+2 (the 23:30 / p_up 0.855 skip).
	eq, px, readyErr := e.ensureReady(ctx, deadline)
	if readyErr != nil {
		if errors.Is(readyErr, errAccountNotFlat) {
			return e.finishSkip(ctx, w, "not_flat", readyErr.Error())
		}
		return e.finishSkip(ctx, w, "ready", readyErr.Error())
	}
	meta := e.Markets[e.Cfg.Symbol]
	qty := strategy.FloorLot((eq*e.Cfg.EquityFraction*e.Cfg.Leverage)/px, meta.SizeDecimals)
	if meta.MinBaseAmount > 0 && qty < meta.MinBaseAmount {
		return e.finishSkip(ctx, w, "equity_too_small", fmt.Sprintf("qty=%v min=%v", qty, meta.MinBaseAmount))
	}
	if qty <= 0 {
		return e.finishSkip(ctx, w, "equity_too_small", "qty 0")
	}
	if qty*px < eq*e.Cfg.EquityFraction*0.95 {
		e.alert(ctx, "warn", "lot_rounding", fmt.Sprintf("notional=%.2f equity=%.2f", qty*px, eq))
	}

	clientIdx := e.nextClientIdx(ctx)
	buy := side == strategy.SideLong
	w.Side = side
	w.Qty = sql.NullFloat64{Float64: qty, Valid: true}
	w.Notional = sql.NullFloat64{Float64: qty * px, Valid: true}
	w.EquityBefore = sql.NullFloat64{Float64: eq, Valid: true}

	if e.Cfg.DryRun || e.Signer == nil {
		stopPx := strategy.StopPx(px, side, e.Cfg.StopPricePct)
		stopIdx := e.nextClientIdx(ctx)
		_ = e.Store.InsertOrder(ctx, ts, "entry", "dry_run", clientIdx, "", qty, px, map[string]any{"side": side})
		_ = e.Store.InsertOrder(ctx, ts, "stop_loss", "dry_run", stopIdx, "", qty, stopPx, map[string]any{"trigger_price": stopPx, "reduce_only": true, "paper": true})
		e.mu.Lock()
		e.pos = &livePos{
			WindowTS: ts, Side: side, Qty: qty, Notional: qty * px, EntryPx: px, EntryTS: e.unix(),
			EquityBefore: eq, ClientIdx: clientIdx, StopClientIdx: stopIdx, StopPx: stopPx, ArmedAt: time.Now(),
			// Paper path: treat as observed open so dry-run detectExit/stop can settle.
			SeenAcctOpen: true,
		}
		e.mu.Unlock()
		w.LighterEntryTS = sql.NullFloat64{Float64: e.unix(), Valid: true}
		w.LighterEntryPx = sql.NullFloat64{Float64: px, Valid: true}
		if stopPx > 0 {
			w.StopPx = sql.NullFloat64{Float64: stopPx, Valid: true}
		}
		w.State = StateInPosition
		e.saveWindow(ctx, w)
		e.setState(StateInPosition)
		e.flogWindow("entry", w)
		e.alert(ctx, "info", "entry", fmt.Sprintf("DRY %s qty=%.6f px=%.2f stop=%.2f p_up=%.3f", side, qty, px, stopPx, pUp))
		return nil
	}

	if _, _, latest := e.entryElapsed(ts); latest >= e.Cfg.EntryMaxLag {
		return e.finishSkip(ctx, w, "late", "deadline expired before order request")
	}
	// No account read here. Equity is the prewarm snapshot. A DNS/dial failure
	// on this send never reached the venue and is a clean skip below.
	sendCtx, sendCancel := context.WithDeadline(ctx, deadline)
	tSend := time.Now()
	e.traceOpenTo("send", e.correctedTime(tSend).UTC())
	res, err := e.Signer.MarketIOC(sendCtx, e.Cfg.Symbol, buy, qty, px, e.Cfg.MarketSlippage, clientIdx, false)
	sendCancel()
	e.traceDur("send", tSend)
	sendAckAt := e.correctedTime(time.Now()).UTC()
	e.traceOpenTo("send_ack", sendAckAt)
	w.State = "sent"
	e.saveWindow(ctx, w)
	txHash := hashOf(res)
	_ = e.Store.InsertOrder(ctx, ts, "entry", errString(err, "sent"), clientIdx, txHash, qty, px, nil)
	if err != nil {
		// DNS/dial failures never reached the venue → clean skip.
		// Timeout/reset after the POST may have left the process → reconcile.
		if !lighter.IsAmbiguousSubmit(err) {
			reason := "order_failed"
			if lighter.IsPreConnectFail(err) {
				reason = "venue"
			}
			return e.finishSkip(ctx, w, reason, err.Error())
		}
		e.Log.Warn("entry send ambiguous; reconciling", "err", err, "client_idx", clientIdx)
		e.alert(ctx, "warn", "entry_send_ambiguous", fmt.Sprintf("ack lost (%v); reconciling by client_idx=%d", err, clientIdx))
	}

	tFill := time.Now()
	fillPx, fillQty, fee, fillUnix, oversize, noFill := e.confirmLiveFill(ctx, meta, clientIdx, txHash, qty, px)
	e.traceDur("fill_wait", tFill)
	if oversize != nil {
		_ = e.ensureFlat(ctx, "unexpected_entry_size")
		e.halt(ctx, "unexpected_entry_size")
		return e.finishSkip(ctx, w, "unexpected_entry_size", oversize.Error())
	}
	if fillPx <= 0 {
		fillPx = px
	}
	if fillQty <= 0 {
		e.alert(ctx, "error", "entry", "ордер отправлен, филла нет — flatten")
		flat, _, flatErr := e.isFlat(ctx)
		var cancelErr error
		if flatErr != nil || !flat {
			flattenErr := e.ensureFlat(ctx, "entry_unfilled")
			if flattenErr != nil {
				e.Log.Error("flatten after unconfirmed entry failed", "err", flattenErr)
				e.alert(ctx, "error", "entry_unconfirmed", "не подтверждённый вход; аварийное закрытие не подтверждено, HALT")
			} else if err := e.Signer.CancelAll(ctx); err != nil {
				cancelErr = err
				e.Log.Error("cancel orders after unconfirmed entry failed", "err", err)
				e.alert(ctx, "error", "entry_unconfirmed", "позиция проверена flat, но отмена остаточных ордеров не подтверждена; HALT")
			}
		} else if err := e.Signer.CancelAll(ctx); err != nil {
			// Only cancel after the account read already said flat.
			cancelErr = err
			e.Log.Error("cancel orders after unconfirmed entry failed", "err", err)
			e.alert(ctx, "error", "entry_unconfirmed", "позиция проверена flat, но отмена остаточных ордеров не подтверждена; HALT")
		}
		w.SkipReason = "entry_unfilled_after_send"
		w.Side = strategy.SideSkip
		w.ExitReason = "skip"
		w.State = "skip"
		w.FillLagMS = sql.NullFloat64{}
		e.stampClock(&w)
		// Halt only while the order might still be live or might have filled.
		// A terminal zero-fill, or a completed read that finds no order, no
		// position and no matching print, is a missed IOC — the next window
		// may trade. A timeout is not that proof.
		certain := flatErr == nil && flat && cancelErr == nil && (noFill || e.entryOrderGone(ctx, clientIdx, txHash))
		if certain {
			e.Log.Info("entry order absent on venue; skip without halt", "client_idx", clientIdx, "tx", txHash)
			if e.Store != nil {
				_ = e.Store.UpdateOrderFill(ctx, clientIdx, "canceled", px)
			}
		} else {
			e.bumpLateStreak(ctx, true)
			e.halt(ctx, "entry_unconfirmed")
		}
		e.saveWindow(ctx, w)
		e.flogWindow("skip", w)
		return e.sleepToExit(ctx, ts)
	}
	if e.Store != nil {
		_ = e.Store.UpdateOrderFill(ctx, clientIdx, "filled", fillPx)
	}
	e.bumpLateStreak(ctx, false)
	usedQty := fillQty
	if usedQty > qty {
		usedQty = qty
	}
	fillTS := fillUnix
	stopPx := strategy.StopPx(fillPx, side, e.Cfg.StopPricePct)
	stopIdx := int64(0)
	stopHash := ""
	if stopPx > 0 {
		stopIdx = e.nextClientIdx(ctx)
		tStop := time.Now()
		sctx, scancel := context.WithTimeout(ctx, 1500*time.Millisecond)
		stopResult, stopErr := e.Signer.StopLoss(sctx, e.Cfg.Symbol, side == strategy.SideLong, usedQty, stopPx, e.Cfg.MarketSlippage, stopIdx)
		scancel()
		e.traceDur("stop", tStop)
		stopHash = hashOf(stopResult)
		stopStatus := "sent"
		if stopErr != nil && lighter.IsAmbiguousSubmit(stopErr) {
			e.Log.Warn("stop send ambiguous; reconciling", "err", stopErr, "client_idx", stopIdx)
			switch e.reconcileStopPlaced(ctx, stopIdx) {
			case stopPlaced:
				stopErr = nil
				if stopHash == "" {
					stopHash = fmt.Sprintf("reconciled:%d", stopIdx)
				}
			case stopUnknown:
				// The ack was lost and REST never showed the order as absent.
				// Cancelling or flattening here can strip a stop that is already live.
				// Hold the position: the exchange stop protects if it landed, the
				// local watchdog protects if it did not.
				e.Log.Warn("stop ack lost; holding position without cancel", "client_idx", stopIdx, "err", stopErr)
				e.alert(ctx, "warn", "stop_unconfirmed", fmt.Sprintf("ack стопа %d потерян, REST не подтвердил отсутствие; позицию не закрываю и стоп не снимаю", stopIdx))
				stopErr = nil
				stopStatus = "unconfirmed"
				if stopHash == "" {
					stopHash = fmt.Sprintf("unconfirmed:%d", stopIdx)
				}
			}
		}
		if stopErr != nil {
			stopStatus = errString(stopErr, "sent")
		}
		_ = e.Store.InsertOrder(ctx, ts, "stop_loss", stopStatus, stopIdx, stopHash, usedQty, stopPx, map[string]any{"trigger_price": stopPx, "reduce_only": true})
		if stopErr != nil {
			return e.abortMissingStop(ctx, w, side, fillPx, fillTS, usedQty, fee, eq, stopPx, stopIdx, stopErr)
		}
	}
	// Exchange created_at is telemetry. It is read after this function returns,
	// so a slow accountOrders call cannot delay the stop, the position, or the next window.
	// Whole-second stamps are not a lag: they collapse any fill in the open second to 0 ms.
	e.mu.Lock()
	e.pos = &livePos{
		WindowTS: ts, Side: side, Qty: usedQty, Notional: usedQty * fillPx,
		EntryPx: fillPx, EntryTS: fillTS, EquityBefore: eq, ClientIdx: clientIdx, Fees: fee,
		StopClientIdx: stopIdx, StopHash: stopHash, StopPx: stopPx,
		ArmedAt: time.Now(), EntryHash: txHash,
	}
	e.mu.Unlock()
	entryTS := fillTS
	if entryTS <= 0 {
		entryTS = e.unix()
	}
	w.LighterEntryTS = sql.NullFloat64{Float64: entryTS, Valid: true}
	w.LighterEntryPx = sql.NullFloat64{Float64: fillPx, Valid: true}
	w.Qty = sql.NullFloat64{Float64: usedQty, Valid: true}
	w.Notional = sql.NullFloat64{Float64: usedQty * fillPx, Valid: true}
	w.FeesUSD = sql.NullFloat64{Float64: fee, Valid: true}
	w.State = StateInPosition
	if stopPx > 0 {
		w.StopPx = sql.NullFloat64{Float64: stopPx, Valid: true}
	}
	e.stampClock(&w)
	e.saveWindow(ctx, w)
	e.setState(StateInPosition)
	e.flogWindow("entry", w)
	lagMS := sendAckAt.Sub(time.Unix(ts, 0).UTC()).Milliseconds()
	e.alert(ctx, "info", "entry", fmt.Sprintf("%s qty=%.6f px=%.2f p_up=%.3f lag=%dms", side, usedQty, fillPx, pUp, lagMS))
	go e.recordFillLag(ts, clientIdx)
	return nil
}

// recordFillLag asks Lighter for the entry order's created_at and stores the lag.
// It runs after the stop is already in. A whole-second stamp is not a measurement.
func (e *Engine) recordFillLag(windowTS, clientIdx int64) {
	if e == nil || e.HTTP == nil || e.Store == nil || e.Cfg == nil || windowTS == 0 || clientIdx == 0 {
		return
	}
	deadline := time.Now().Add(8 * time.Second)
	var created float64
	for {
		octx, cancel := context.WithTimeout(context.Background(), time.Second)
		o, err := e.HTTP.OrderByClient(octx, e.Cfg.AccountIndex, clientIdx)
		cancel()
		if err == nil {
			u, precise := o.CreatedUnix()
			if !precise || u <= 0 {
				e.Log.Info("fill lag skipped: whole-second created_at", "window_ts", windowTS, "client_idx", clientIdx)
				return
			}
			created = u
			break
		}
		if !time.Now().Before(deadline) {
			e.Log.Warn("fill lag unavailable", "window_ts", windowTS, "client_idx", clientIdx, "err", err)
			return
		}
		select {
		case <-time.After(350 * time.Millisecond):
		}
	}
	lagMS := math.Round((created - float64(windowTS)) * 1000)
	if lagMS <= 0 {
		e.Log.Info("fill lag skipped: created_at not after open", "window_ts", windowTS, "client_idx", clientIdx, "created", created)
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	if err := e.Store.UpdateWindowFillLag(ctx, windowTS, lagMS, created); err != nil {
		e.Log.Warn("fill lag book", "err", err, "window_ts", windowTS, "client_idx", clientIdx)
		return
	}
	e.Log.Info("fill lag booked", "window_ts", windowTS, "client_idx", clientIdx, "lag_ms", lagMS)
}

func (e *Engine) finishSkip(ctx context.Context, w store.Window, reason, msg string) error {
	w.Side = strategy.SideSkip
	w.SkipReason = reason
	w.ExitReason = "skip"
	w.State = "skip"
	w.EntryLagMS = sql.NullFloat64{}
	w.FillLagMS = sql.NullFloat64{}
	e.stampClock(&w)
	if w.DecisionTS == 0 {
		w.DecisionTS = float64(e.entryClock().UnixNano()) / 1e9
	}
	e.saveWindow(ctx, w)
	e.mu.Lock()
	e.lastSkip = reason
	e.lastWindow = w.WindowTS
	e.mu.Unlock()
	e.flogWindow("skip", w)
	e.Log.Info("skip", "ts", w.WindowTS, "reason", reason, "msg", msg)
	_ = e.ensureFlat(ctx, "skip")
	return e.sleepToExit(ctx, w.WindowTS)
}

const entryFillConfirm = 5 * time.Second

func (e *Engine) confirmLiveFill(ctx context.Context, meta lighter.MarketMeta, clientIdx int64, txHash string, wantQty, fallbackPx float64) (px, qty, fee, unix float64, oversized error, noFill bool) {
	if e.HTTP == nil {
		return fallbackPx, 0, 0, 0, nil, false
	}
	res := e.HTTP.ConfirmFill(ctx, lighter.ConfirmFillOpts{
		AccountIndex: e.Cfg.AccountIndex,
		MarketID:     meta.MarketID,
		Symbol:       e.Cfg.Symbol,
		ClientIdx:    clientIdx,
		TxHash:       txHash,
		WantQty:      wantQty,
		FallbackPx:   fallbackPx,
		SizeDecimals: meta.SizeDecimals,
		Budget:       entryFillConfirm,
		UsePosition:  true,
	})
	if res.Qty <= 0 {
		e.Log.Warn("fill not confirmed", "client_idx", clientIdx, "hash", txHash, "want_qty", wantQty, "no_fill", res.NoFill)
	}
	return res.Px, res.Qty, res.Fee, res.Unix, res.Oversize, res.NoFill
}

// entryOrderGone is true only after a completed read proves the entry is not
// live and did not trade. Transport errors and a bare timeout are false.
func (e *Engine) entryOrderGone(ctx context.Context, clientIdx int64, txHash string) bool {
	if e.HTTP == nil || e.Cfg == nil || clientIdx == 0 {
		return false
	}
	meta, ok := e.Markets[e.Cfg.Symbol]
	if !ok {
		return false
	}
	octx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	order, err := e.HTTP.OrderByClient(octx, e.Cfg.AccountIndex, clientIdx)
	cancel()
	if err == nil {
		return lighter.ZeroFillTerminal(order)
	}
	if !lighter.IsOrderAbsent(err) {
		e.Log.Warn("entry order lookup failed", "err", err, "client_idx", clientIdx)
		return false
	}
	actx, acancel := context.WithTimeout(context.Background(), 2*time.Second)
	acc, aerr := e.HTTP.AccountUrgent(actx, e.Cfg.AccountIndex)
	acancel()
	if aerr != nil {
		e.Log.Warn("entry flat check failed", "err", aerr, "client_idx", clientIdx)
		return false
	}
	if _, open := acc.Position(e.Cfg.Symbol, meta.MarketID); open {
		return false
	}
	tctx, tcancel := context.WithTimeout(context.Background(), 2*time.Second)
	fills, terr := e.HTTP.AccountTradesUrgent(tctx, e.Cfg.AccountIndex, meta.MarketID, 100)
	tcancel()
	if terr != nil {
		e.Log.Warn("entry tape check failed", "err", terr, "client_idx", clientIdx)
		return false
	}
	if _, q, _, _ := lighter.VWAP(lighter.FillsMatching(fills, clientIdx, txHash)); q > 0 {
		return false
	}
	return true
}

type stopLook int

const (
	stopUnknown stopLook = iota
	stopPlaced
	stopAbsent
)

// stopReconcileBudget is independent of the 1.5s send context. A slow accountOrders
// during that window is how a live stop was treated as missing on 2026-11-28.
const (
	stopReconcileBudget  = 6 * time.Second
	stopReconcileAttempt = 2 * time.Second
)

// reconcileStopPlaced reads the stop by client id on its own clock.
// Timeouts stay unknown. Absent only after a completed read that did not contain the id,
// and only if a later read in the budget did not find it.
func (e *Engine) reconcileStopPlaced(ctx context.Context, stopIdx int64) stopLook {
	if e.HTTP == nil || stopIdx == 0 {
		return stopUnknown
	}
	deadline := time.Now().Add(stopReconcileBudget)
	lastAbsent := false
	for {
		attempt := stopReconcileAttempt
		if remain := time.Until(deadline); remain < attempt {
			attempt = remain
		}
		if attempt <= 0 {
			break
		}
		octx, cancel := context.WithTimeout(context.Background(), attempt)
		_, err := e.HTTP.OrderByClient(octx, e.Cfg.AccountIndex, stopIdx)
		cancel()
		if err == nil {
			return stopPlaced
		}
		if lighter.IsOrderAbsent(err) {
			lastAbsent = true
		}
		if !time.Now().Before(deadline) {
			break
		}
		select {
		case <-ctx.Done():
			if lastAbsent {
				return stopAbsent
			}
			return stopUnknown
		case <-time.After(200 * time.Millisecond):
		}
	}
	if lastAbsent {
		return stopAbsent
	}
	return stopUnknown
}

// abortMissingStop runs only after REST has said the stop is not on the book.
// The fill stays a trade. CancelAll happens inside ensureFlat, and only once the account is flat.
func (e *Engine) abortMissingStop(ctx context.Context, w store.Window, side string, fillPx, fillTS, usedQty, fee, eq, stopPx float64, stopIdx int64, stopErr error) error {
	e.alert(ctx, "error", "stop_missing", fmt.Sprintf("не удалось поставить стоп %.2f после fill %.2f: %v; закрываю позицию", stopPx, fillPx, stopErr))
	entryTS := fillTS
	if entryTS <= 0 {
		entryTS = e.unix()
	}
	w.Side = side
	w.LighterEntryTS = sql.NullFloat64{Float64: entryTS, Valid: true}
	w.LighterEntryPx = sql.NullFloat64{Float64: fillPx, Valid: true}
	w.Qty = sql.NullFloat64{Float64: usedQty, Valid: true}
	w.Notional = sql.NullFloat64{Float64: usedQty * fillPx, Valid: true}
	w.FeesUSD = sql.NullFloat64{Float64: fee, Valid: true}
	w.StopPx = sql.NullFloat64{Float64: stopPx, Valid: true}
	w.State = StateInPosition
	w.ExitReason = ""
	w.SkipReason = ""
	e.stampClock(&w)
	e.saveWindow(ctx, w)
	e.mu.Lock()
	e.pos = &livePos{
		WindowTS: w.WindowTS, Side: side, Qty: usedQty, Notional: usedQty * fillPx,
		EntryPx: fillPx, EntryTS: entryTS, EquityBefore: eq, Fees: fee,
		StopClientIdx: stopIdx, StopPx: stopPx, ArmedAt: time.Now(),
	}
	e.mu.Unlock()
	closeErr := e.ensureFlat(ctx, "stop_missing")
	e.halt(ctx, "stop_missing")
	if closeErr != nil {
		// Halt retries flatten. Do not CancelAll while the account may still be open:
		// that is what removes a stop the reconcile read had not yet caught up to.
		e.Log.Error("flatten after missing stop failed", "err", closeErr)
		return fmt.Errorf("place stop: %w; emergency flatten: %v", stopErr, closeErr)
	}
	e.mu.Lock()
	e.pos = nil
	e.mu.Unlock()
	w.State = "exit_pending"
	w.ExitReason = "stop_missing"
	e.saveWindow(ctx, w)
	e.flogWindow("exit", w)
	e.Log.Info("stop_missing flat", "ts", w.WindowTS, "entry", fillPx, "stop", stopPx)
	return e.sleepToExit(ctx, w.WindowTS)
}
