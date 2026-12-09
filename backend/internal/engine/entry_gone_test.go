package engine

import (
	"context"
	"database/sql"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"testing"

	"poly-lighter.trade/bot/internal/exchange/lighter"
	"poly-lighter.trade/bot/internal/store"
)

func testEngineHTTP(t *testing.T, h http.HandlerFunc) *Engine {
	t.Helper()
	srv := httptest.NewServer(h)
	t.Cleanup(srv.Close)
	cfg := testConfig()
	cfg.AccountIndex = 7
	cfg.DryRun = false
	httpClient := lighter.NewHTTP(srv.URL)
	markets := map[string]lighter.MarketMeta{
		"BTC": {Symbol: "BTC", MarketID: 1, SizeDecimals: 5},
	}
	return New(cfg, nil, httpClient, nil, markets, nil, nil, nil, nil)
}

func TestEntryOrderGone(t *testing.T) {
	const clientIdx = int64(404800031)
	flat := `{"code":200,"accounts":[{"account_index":7,"positions":[{"market_id":1,"symbol":"BTC","position":"0","sign":0}]}]}`
	open := `{"code":200,"accounts":[{"account_index":7,"positions":[{"market_id":1,"symbol":"BTC","position":"0.00059","sign":1}]}]}`
	emptyTrades := `{"code":200,"trades":[]}`
	hit := `{"code":200,"trades":[{"market_id":1,"price":"43214","size":"0.00059","usd_amount":"25.5","timestamp":1700000000000,"tx_hash":"4a27aec8","ask_client_order_index":404800031}]}`

	cases := []struct {
		name string
		body func(path string) string
		want bool
	}{
		{
			name: "terminal zero",
			body: func(path string) string {
				if path == "/api/v1/accountOrders" {
					return `{"code":200,"orders":[{"client_order_index":404800031,"status":"canceled-not-enough-liquidity","filled_base_amount":"0","filled_quote_amount":"0"}]}`
				}
				return `{"code":500}`
			},
			want: true,
		},
		{
			name: "filled order",
			body: func(path string) string {
				if path == "/api/v1/accountOrders" {
					return `{"code":200,"orders":[{"client_order_index":404800031,"status":"filled","filled_base_amount":"0.00059","filled_quote_amount":"25.5"}]}`
				}
				return `{"code":500}`
			},
			want: false,
		},
		{
			name: "absent flat empty tape",
			body: func(path string) string {
				switch path {
				case "/api/v1/accountOrders":
					return `{"code":200,"orders":[]}`
				case "/api/v1/account":
					return flat
				case "/api/v1/trades":
					return emptyTrades
				default:
					return `{"code":500}`
				}
			},
			want: true,
		},
		{
			name: "absent but position open",
			body: func(path string) string {
				switch path {
				case "/api/v1/accountOrders":
					return `{"code":200,"orders":[]}`
				case "/api/v1/account":
					return open
				default:
					return `{"code":500}`
				}
			},
			want: false,
		},
		{
			name: "absent but tape has the fill",
			body: func(path string) string {
				switch path {
				case "/api/v1/accountOrders":
					return `{"code":200,"orders":[]}`
				case "/api/v1/account":
					return flat
				case "/api/v1/trades":
					return hit
				default:
					return `{"code":500}`
				}
			},
			want: false,
		},
		{
			name: "lookup timeout is not proof",
			body: func(path string) string {
				return ""
			},
			want: false,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			e := testEngineHTTP(t, func(w http.ResponseWriter, r *http.Request) {
				if tc.name == "lookup timeout is not proof" {
					w.WriteHeader(http.StatusInternalServerError)
					return
				}
				w.Header().Set("Content-Type", "application/json")
				_, _ = w.Write([]byte(tc.body(r.URL.Path)))
			})
			if got := e.entryOrderGone(context.Background(), clientIdx, "4a27aec8"); got != tc.want {
				t.Fatalf("gone=%v want %v", got, tc.want)
			}
		})
	}
}

func TestRepairExitFromOrderWhenTapeMisses(t *testing.T) {
	dir := t.TempDir()
	st, err := store.Open(filepath.Join(dir, "bot.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	ctx := context.Background()
	w := store.Window{WindowTS: 710, Side: "long", ExitReason: "window_close", State: "exit_pending"}
	w.LighterEntryPx = sql.NullFloat64{Float64: 44873.6, Valid: true}
	w.Notional = sql.NullFloat64{Float64: 25, Valid: true}
	if err := st.InsertWindow(ctx, w); err != nil {
		t.Fatal(err)
	}
	if err := st.InsertOrder(ctx, 710, "exit", "sent", 404800047, "cbf9dc2f", 0.00055, 44800, nil); err != nil {
		t.Fatal(err)
	}

	e := testEngineHTTP(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/api/v1/trades":
			_, _ = w.Write([]byte(`{"code":200,"trades":[]}`))
		case "/api/v1/accountOrders":
			_, _ = w.Write([]byte(`{"code":200,"orders":[{
				"client_order_index":404800047,
				"status":"filled",
				"filled_base_amount":"0.00055",
				"filled_quote_amount":"24.633015"
			}]}`))
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	})
	e.Store = st
	e.repairUnconfirmedExits(ctx)
	got, err := st.GetWindow(ctx, 710)
	if err != nil {
		t.Fatal(err)
	}
	if got.State != "closed" || !got.LighterExitPx.Valid {
		t.Fatalf("window %+v", got)
	}
	px := got.LighterExitPx.Float64
	if px < 44787 || px > 44788 {
		t.Fatalf("exit px %v", px)
	}
}
