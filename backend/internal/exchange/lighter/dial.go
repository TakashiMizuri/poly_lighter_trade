package lighter

import (
	"context"
	"fmt"
	"net"
	"net/url"
	"strings"
	"sync"
	"time"
)

// shortDialBudget is the remaining context below which a dial uses the last
// good IP immediately. A 400ms entry check cannot wait out a hung system
// resolver and still reach the public-DNS and cache fallbacks.
const shortDialBudget = 500 * time.Millisecond

// goDNS is used when the VPS resolver does not answer. 1.1.1.1 first, 8.8.8.8 if that dial fails.
var goDNS = &net.Resolver{
	PreferGo: true,
	Dial: func(ctx context.Context, _, _ string) (net.Conn, error) {
		d := net.Dialer{Timeout: 800 * time.Millisecond}
		c, err := d.DialContext(ctx, "udp", "1.1.1.1:53")
		if err == nil {
			return c, nil
		}
		return d.DialContext(ctx, "udp", "8.8.8.8:53")
	},
}

var ipCache struct {
	mu sync.Mutex
	ip map[string]string
}

func rememberIP(host, ip string) {
	if host == "" || ip == "" {
		return
	}
	ipCache.mu.Lock()
	defer ipCache.mu.Unlock()
	if ipCache.ip == nil {
		ipCache.ip = map[string]string{}
	}
	ipCache.ip[host] = ip
}

func cachedIP(host string) (string, bool) {
	ipCache.mu.Lock()
	defer ipCache.mu.Unlock()
	ip, ok := ipCache.ip[host]
	return ip, ok && ip != ""
}

func forgetIP(host, ip string) {
	ipCache.mu.Lock()
	defer ipCache.mu.Unlock()
	if ipCache.ip[host] == ip {
		delete(ipCache.ip, host)
	}
}

func hostFromURL(raw string) string {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return ""
	}
	if !strings.Contains(raw, "://") {
		raw = "https://" + raw
	}
	u, err := url.Parse(raw)
	if err != nil {
		return ""
	}
	return u.Hostname()
}

// WarmResolve fills the last-good IP cache. Call it during prewarm, outside
// the entry budget: a cold system resolver can take longer than that budget.
func WarmResolve(ctx context.Context, rawURL string) error {
	host := hostFromURL(rawURL)
	if host == "" || net.ParseIP(host) != nil {
		return nil
	}
	_, err := resolveHost(ctx, host)
	return err
}

func shortBudget(ctx context.Context) bool {
	deadline, ok := ctx.Deadline()
	if !ok {
		return false
	}
	return time.Until(deadline) < shortDialBudget
}

func resolveHost(ctx context.Context, host string) (string, error) {
	sctx, cancel := context.WithTimeout(ctx, 400*time.Millisecond)
	ips, err := net.DefaultResolver.LookupHost(sctx, host)
	cancel()
	if err != nil || len(ips) == 0 {
		ictx, cancel2 := context.WithTimeout(ctx, 1200*time.Millisecond)
		ips, err = goDNS.LookupHost(ictx, host)
		cancel2()
	}
	if len(ips) == 0 {
		if ip, ok := cachedIP(host); ok {
			return ip, nil
		}
		if err == nil {
			err = fmt.Errorf("no addresses for %s", host)
		}
		return "", err
	}
	rememberIP(host, ips[0])
	return ips[0], nil
}

// DialContext resolves host with a short system lookup, then public DNS, then the last good IP.
// A short deadline with a cached IP dials that IP first, so a hung resolver cannot consume the
// whole entry check. A refused cached address is dropped and resolved again while time remains.
// The TCP connect uses an 800ms dial timeout. IP literals are dialed as-is.
func DialContext(ctx context.Context, network, addr string) (net.Conn, error) {
	host, port, err := net.SplitHostPort(addr)
	if err != nil {
		return nil, err
	}
	if net.ParseIP(host) != nil {
		return dialAddr(ctx, network, addr)
	}
	if ip, ok := cachedIP(host); ok && shortBudget(ctx) {
		conn, derr := dialAddr(ctx, network, net.JoinHostPort(ip, port))
		if derr == nil {
			return conn, nil
		}
		if ctx.Err() != nil {
			return nil, derr
		}
		forgetIP(host, ip)
	}
	ip, rerr := resolveHost(ctx, host)
	if rerr != nil {
		return nil, rerr
	}
	return dialAddr(ctx, network, net.JoinHostPort(ip, port))
}

func dialAddr(ctx context.Context, network, addr string) (net.Conn, error) {
	d := net.Dialer{Timeout: 800 * time.Millisecond, KeepAlive: 30 * time.Second}
	return d.DialContext(ctx, network, addr)
}
