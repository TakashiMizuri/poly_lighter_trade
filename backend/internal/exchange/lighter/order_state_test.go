package lighter

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"
)

func TestZeroFillTerminal(t *testing.T) {
	if !ZeroFillTerminal(ExchangeOrder{Status: "canceled-not-enough-liquidity", FilledBase: 0}) {
		t.Fatal("ioc miss")
	}
	if !ZeroFillTerminal(ExchangeOrder{Status: "canceled"}) {
		t.Fatal("canceled")
	}
	if ZeroFillTerminal(ExchangeOrder{Status: "canceled", FilledBase: 0.0002, FilledQuote: 8}) {
		t.Fatal("partial")
	}
	if ZeroFillTerminal(ExchangeOrder{Status: "filled", FilledBase: 0}) {
		t.Fatal("filled status")
	}
	if ZeroFillTerminal(ExchangeOrder{Status: "in-progress"}) {
		t.Fatal("open")
	}
	if ZeroFillTerminal(ExchangeOrder{}) {
		t.Fatal("empty")
	}
}

func TestOrderByClientReadsFillSize(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"code":200,"orders":[{
			"client_order_index":404800047,
			"status":"filled",
			"filled_base_amount":"0.00055",
			"filled_quote_amount":"24.633015"
		}]}`))
	}))
	defer srv.Close()
	c := NewHTTP(srv.URL)
	o, err := c.OrderByClient(context.Background(), 7, 404800047)
	if err != nil {
		t.Fatal(err)
	}
	if o.Status != "filled" || o.FilledBase != 0.00055 || o.FilledQuote != 24.633015 {
		t.Fatalf("%+v", o)
	}
	if ZeroFillTerminal(o) {
		t.Fatal("filled order is not a zero fill")
	}
}
