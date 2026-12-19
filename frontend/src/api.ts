export type WindowTimings = {
  open_unix?: number;
  ms_late_start?: number;
  ms_arm?: number;
  ms_ready?: number;
  ms_warm_book?: number;
  ms_nonce?: number;
  ms_has_window?: number;
  ms_quote?: number;
  ms_equity?: number;
  ms_send?: number;
  ms_fill_wait?: number;
  ms_pos_check?: number;
  ms_order_get?: number;
  ms_stop?: number;
  ms_sqlite?: number;
  ms_open_to_quote?: number;
  ms_open_to_decide?: number;
  ms_open_to_send?: number;
  ms_open_to_send_ack?: number;
  ms_open_to_exchange?: number;
  ms_send_to_exchange?: number;
  quote_source?: string;
};

export type Status = {
  profile: string;
  instance_id: string;
  instance_name: string;
  network: string;
  dry_run: boolean;
  state: string;
  kill_switch: boolean;
  halted: boolean;
  halt_reason: string;
  clock_offset_ms: number;
  clock_ok: boolean;
  clock_rtt_ms: number;
  clock_age_ms: number;
  host_unix: number;
  synced_unix: number;
  secs_into_window: number;
  secs_to_close: number;
  window_ts: number;
  next_ts: number;
  p_up: number;
  p_down: number;
  spread: number;
  quote_source: string;
  quote_age_ms: number;
  position: string;
  qty: number;
  entry_px: number;
  stop_px: number;
  stop_price_pct: number;
  entry_window_ts: number;
  equity: number;
  peak_equity: number;
  shadow_equity: number;
  last_skip: string;
  uptime_sec: number;
  symbol: string;
  threshold: number;
  leverage: number;
  equity_fraction: number;
  last_timings?: WindowTimings | null;
};

export type Forecast = {
  ready: boolean;
  equity_now: number;
  mean_pnl_usd: number;
  mean_bps: number;
  wr: number;
  trades_per_day: number;
  trade_rate: number;
  n_trades: number;
  n_windows: number;
  sample_hours: number;
  sample_from_ts: number;
  sample_to_ts: number;
  equity_1w: number;
  equity_1m: number;
  equity_1y: number;
  ret_1w_pct: number;
  ret_1m_pct: number;
  ret_1y_pct: number;
  confidence: "low" | "medium" | "high" | string;
  confidence_score: number;
  note: string;
};

export type Stats = {
  n_windows: number;
  n_quoted: number;
  n_trades: number;
  n_skip: number;
  n_paired: number;
  coverage: number;
  wr: number;
  mean_bps: number;
  mean_pnl_usd: number;
  shadow_mean_bps: number;
  gap_bps: number;
  match_coef: number | null;
  p50_lag_ms: number;
  p90_lag_ms: number;
  p50_fill_lag_ms: number;
  p90_fill_lag_ms: number;
  mean_fill_lag_ms: number;
  n_fill_lag: number;
  n_clock_skip: number;
  n_sl: number;
  sl_mean_bps: number;
  sl_p50_bps: number;
  sl_p90_bps: number;
  sl_max_bps: number;
  sl_cost_usd: number;
  sl_watchdog_n: number;
  sl_watchdog_mean_bps: number;
  sl_exchange_n: number;
  sl_exchange_mean_bps: number;
  sl_seen_n: number;
  sl_seen_mean_bps: number;
  sl_after_seen_mean_bps: number;
  forecast: Forecast;
};

export type NullF = { Float64: number; Valid: boolean } | number | null;

export type WindowRow = {
  window_ts: number;
  decision_ts: number;
  quote_ts: number;
  p_up: number;
  p_down: number;
  spread: number;
  quote_source: string;
  side: string;
  skip_reason: string;
  lighter_entry_ts: NullF;
  lighter_entry_px: NullF;
  lighter_exit_ts: NullF;
  lighter_exit_px: NullF;
  qty: NullF;
  notional: NullF;
  equity_before: NullF;
  equity_after: NullF;
  pnl_usd: NullF;
  ret_bps: NullF;
  fees_usd: NullF;
  entry_lag_ms: NullF;
  fill_lag_ms: NullF;
  shadow_binance_px_t1: NullF;
  shadow_ret_bps: NullF;
  pm_fav: NullF;
  state: string;
  stop_px: NullF;
  exit_reason: string;
  sl_slip_bps: NullF;
  sl_path: string;
  stop_observed_px: NullF;
  clock_offset_ms: NullF;
  clock_rtt_ms: NullF;
  timings?: WindowTimings | null;
};

export type EquityPoint = { ts: number; live: number; shadow: number };
export type EventRow = { ts: number; level: string; kind: string; message: string };
export type OrderRow = {
  id: number;
  window_ts: number;
  kind: string;
  status: string;
  client_order_index: number;
  tx_hash: string;
  qty: number;
  price: number;
  created_at: number;
};

export function num(v: NullF | undefined): number | null {
  if (v == null) return null;
  if (typeof v === "number") return v;
  return v.Valid ? v.Float64 : null;
}

async function req<T>(path: string, init?: RequestInit): Promise<T> {
  const r = await fetch(path, { credentials: "include", ...init });
  if (r.status === 401) throw new Error("auth");
  if (!r.ok) {
    const t = await r.text();
    throw new Error(t || r.statusText);
  }
  return r.json() as Promise<T>;
}

export const api = {
  login: (password: string) =>
    req<{ ok: string }>("/api/login", {
      method: "POST",
      headers: { "Content-Type": "application/json" },
      body: JSON.stringify({ password }),
    }),
  logout: () => req("/api/logout", { method: "POST" }),
  status: () => req<Status>("/api/status"),
  stats: () => req<Stats>("/api/stats"),
  windows: () => req<WindowRow[]>("/api/windows"),
  trades: () => req<WindowRow[]>("/api/trades"),
  orders: () => req<OrderRow[]>("/api/orders"),
  equity: () => req<EquityPoint[]>("/api/equity"),
  events: () => req<EventRow[]>("/api/events"),
  kill: () => req("/api/kill", { method: "POST" }),
  resume: () => req("/api/resume", { method: "POST" }),
};
