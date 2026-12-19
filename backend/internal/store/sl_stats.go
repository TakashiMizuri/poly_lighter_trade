package store

import (
	"context"
	"database/sql"
)

// SLPathWatchdog means the local last-trade watchdog initiated the close.
// SLPathExchange means a passive flat check found the exchange stop already filled.
const (
	SLPathWatchdog = "watchdog"
	SLPathExchange = "exchange"
)

// computeSLStats fills the stop-loss execution block of Stats.
//
// sl_slip_bps is already stored relative to the planned stop distance. The
// watchdog-only split uses the last price at the moment the local watchdog
// fired: seen is how far price had already passed the stop, after is how much
// worse the actual fill was than that observed price. Leg prices are measured
// against the entry, so the two parts add up to stopRet - exitRet.
func (s *Store) computeSLStats(ctx context.Context, st *Stats) error {
	rows, err := s.DB.QueryContext(ctx, `
SELECT side, lighter_entry_px, stop_px, stop_observed_px, lighter_exit_px,
       sl_slip_bps, IFNULL(notional,0), IFNULL(sl_path,'')
FROM windows
WHERE exit_reason = 'sl' AND sl_slip_bps IS NOT NULL
ORDER BY window_ts`)
	if err != nil {
		return err
	}
	defer rows.Close()

	var slips, watchdog, exchange, seen, after []float64
	var costUSD float64
	for rows.Next() {
		var side, path string
		var entry, stop, observed, exit, notional sql.NullFloat64
		var slip float64
		if err := rows.Scan(&side, &entry, &stop, &observed, &exit, &slip, &notional, &path); err != nil {
			return err
		}
		slips = append(slips, slip)
		if notional.Valid {
			costUSD += notional.Float64 * slip / 1e4
		}
		switch path {
		case SLPathWatchdog:
			watchdog = append(watchdog, slip)
		case SLPathExchange:
			exchange = append(exchange, slip)
		}
		if !observed.Valid || observed.Float64 <= 0 || !entry.Valid || entry.Float64 <= 0 || !stop.Valid || !exit.Valid {
			continue
		}
		sign := 1.0
		if side == "short" {
			sign = -1
		} else if side != "long" {
			continue
		}
		entryPx := entry.Float64
		stopRet := sign * (stop.Float64/entryPx - 1) * 1e4
		seenRet := sign * (observed.Float64/entryPx - 1) * 1e4
		exitRet := sign * (exit.Float64/entryPx - 1) * 1e4
		seen = append(seen, stopRet-seenRet)
		after = append(after, seenRet-exitRet)
	}
	if err := rows.Err(); err != nil {
		return err
	}

	st.SLMeanBps = mean(slips)
	st.SLP50Bps = lagPercentile(slips, 0.50)
	st.SLP90Bps = lagPercentile(slips, 0.90)
	if len(slips) > 0 {
		st.SLMaxBps = slips[0]
		for _, v := range slips[1:] {
			if v > st.SLMaxBps {
				st.SLMaxBps = v
			}
		}
	}
	st.SLCostUSD = costUSD
	st.SLWatchdogN = len(watchdog)
	st.SLWatchdogBps = mean(watchdog)
	st.SLExchangeN = len(exchange)
	st.SLExchangeBps = mean(exchange)
	st.SLSeenN = len(seen)
	st.SLSeenBps = mean(seen)
	st.SLAfterSeenBps = mean(after)
	return nil
}

func mean(v []float64) float64 {
	if len(v) == 0 {
		return 0
	}
	var sum float64
	for _, x := range v {
		sum += x
	}
	return sum / float64(len(v))
}
