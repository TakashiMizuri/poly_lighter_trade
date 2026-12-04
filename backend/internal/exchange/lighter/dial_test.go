package lighter

import (
	"context"
	"net"
	"testing"
	"time"
)

func TestHostFromURL(t *testing.T) {
	cases := map[string]string{
		"https://mainnet.zklighter.elliot.ai": "mainnet.zklighter.elliot.ai",
		"http://127.0.0.1:8080/api":           "127.0.0.1",
		"mainnet.zklighter.elliot.ai":         "mainnet.zklighter.elliot.ai",
		"":                                    "",
	}
	for raw, want := range cases {
		if got := hostFromURL(raw); got != want {
			t.Fatalf("hostFromURL(%q)=%q want %q", raw, got, want)
		}
	}
}

func TestWarmResolveSkipsIP(t *testing.T) {
	if err := WarmResolve(context.Background(), "http://127.0.0.1:9"); err != nil {
		t.Fatal(err)
	}
}

func TestDialUsesCachedIPWhenBudgetIsShort(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			c.Close()
		}
	}()
	_, port, err := net.SplitHostPort(ln.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	host := "cache-first.invalid"
	rememberIP(host, "127.0.0.1")
	t.Cleanup(func() { forgetIP(host, "127.0.0.1") })

	ctx, cancel := context.WithTimeout(context.Background(), 250*time.Millisecond)
	defer cancel()
	start := time.Now()
	conn, err := DialContext(ctx, "tcp", net.JoinHostPort(host, port))
	if err != nil {
		t.Fatal(err)
	}
	conn.Close()
	if elapsed := time.Since(start); elapsed > 200*time.Millisecond {
		t.Fatalf("cached dial took %s", elapsed)
	}
}

func TestDialDropsRefusedCachedIP(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	_, port, err := net.SplitHostPort(ln.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	ln.Close()

	host := "stale-cache.invalid"
	rememberIP(host, "127.0.0.1")
	t.Cleanup(func() { forgetIP(host, "127.0.0.1") })

	ctx, cancel := context.WithTimeout(context.Background(), 300*time.Millisecond)
	defer cancel()
	if _, err := DialContext(ctx, "tcp", net.JoinHostPort(host, port)); err == nil {
		t.Fatal("expected dial error")
	}
	if ip, ok := cachedIP(host); ok && ip == "127.0.0.1" {
		t.Fatal("refused cached address was kept")
	}
}
