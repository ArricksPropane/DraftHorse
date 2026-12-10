package main

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"sort"
	"strings"
	"sync"
	"time"
)

// ARRICKS-42: DNS fallback + evidence for "no such host".
//
// ARRICKS-31 (dnsheal.go) flushes the Windows resolver cache after a
// "no such host" failure, but the test PCs kept failing until someone ran
// `ipconfig /flushdns` by hand, and nobody could say WHERE the bad answer
// came from, because by the time a person looked, the flush had erased it.
//
// So on a not-found failure for a Google endpoint, the dialer now:
//
//  1. asks every DNS server the PC is configured with, directly and in
//     parallel, bypassing the Windows DNS Client cache;
//  2. logs one line saying what each server answered (address count,
//     NXDOMAIN, timeout) — the root-cause evidence, captured at the moment
//     of failure, before anyone flushes;
//  3. connects to an address one of those servers returned, so the draft
//     goes through instead of failing.
//
// Safety: only hostnames in dnsFallbackHost (Google's OAuth/Gmail endpoints)
// are eligible, only the PC's OWN configured DNS servers are asked (no public
// resolvers, no DNS-over-HTTPS — that would bypass company DNS policy), and
// the connection still goes through normal TLS verification against the
// hostname, so a wrong address fails the handshake instead of leaking a
// token. Hostnames are logged; nothing about mail is (logging.go contract).

const (
	dnsProbeTimeout     = 2 * time.Second
	dnsProbeLogInterval = time.Minute
)

var (
	// systemDNSServersFn lists the DNS servers of adapters that are up, as
	// "adapter: ip" labels paired with addresses (dnsfallback_windows.go /
	// dnsfallback_other.go). A var so tests can stub it.
	systemDNSServersFn = systemDNSServers
	// probeDNSServerFn asks one server for host. A var so tests can stub it.
	probeDNSServerFn = probeDNSServer
	// baseDialFn is the dialer the fallback wraps.
	baseDialFn = (&net.Dialer{Timeout: 30 * time.Second, KeepAlive: 30 * time.Second}).DialContext

	dnsProbeLogMu   sync.Mutex
	dnsProbeLogLast = map[string]time.Time{}
)

// dnsServer is one configured DNS server and the adapter it belongs to.
type dnsServer struct {
	Adapter string
	Addr    net.IP
}

// dnsProbeResult is what one server said about one hostname.
type dnsProbeResult struct {
	Server dnsServer
	IPs    []net.IP
	Err    error
}

func (r dnsProbeResult) summary() string {
	label := r.Server.Addr.String()
	if r.Server.Adapter != "" {
		label = r.Server.Adapter + " " + label
	}
	switch {
	case r.Err == nil && len(r.IPs) > 0:
		return fmt.Sprintf("%s ok (%d addr)", label, len(r.IPs))
	case r.Err == nil:
		return label + " no addresses"
	case isDNSNotFound(r.Err):
		return label + " NXDOMAIN"
	default:
		var ne net.Error
		if errors.As(r.Err, &ne) && ne.Timeout() {
			return label + " timeout"
		}
		return label + " error: " + r.Err.Error()
	}
}

// dnsFallbackHost reports whether host may use the fallback: Google's OAuth
// and Gmail API endpoints only.
func dnsFallbackHost(host string) bool {
	host = strings.TrimSuffix(strings.ToLower(host), ".")
	return host == "accounts.google.com" || strings.HasSuffix(host, ".googleapis.com")
}

// installDNSFallback wraps http.DefaultTransport's dialer. Every Gmail,
// OAuth and userinfo call in the app uses a client with a nil Transport
// (and golang.org/x/oauth2 uses http.DefaultClient), so this one hook covers
// them all.
func installDNSFallback() {
	t, ok := http.DefaultTransport.(*http.Transport)
	if !ok {
		logError("dns: fallback not installed: DefaultTransport is %T", http.DefaultTransport)
		return
	}
	t.DialContext = dnsFallbackDial
}

// dnsFallbackDial dials normally; on a "no such host" failure for a Google
// endpoint it probes the configured DNS servers directly, logs what each
// said, flushes the resolver cache (ARRICKS-31), and dials an address a
// server returned.
func dnsFallbackDial(ctx context.Context, network, addr string) (net.Conn, error) {
	conn, err := baseDialFn(ctx, network, addr)
	if err == nil || !isDNSNotFound(err) {
		return conn, err
	}
	host, port, splitErr := net.SplitHostPort(addr)
	if splitErr != nil || !dnsFallbackHost(host) {
		return nil, err
	}

	results := probeAllDNSServers(ctx, host)
	logDNSProbe(host, results)
	healDNSAfterFailure(err)

	for _, ip := range fallbackIPs(results) {
		c, derr := baseDialFn(ctx, network, net.JoinHostPort(ip.String(), port))
		if derr == nil {
			logInfo("dns: connected to %s via an address from a direct DNS query (Windows resolver said no such host)", host)
			return c, nil
		}
		if ctx.Err() != nil {
			break
		}
	}
	return nil, err
}

// probeAllDNSServers asks every configured server for host in parallel and
// returns results in configuration order.
func probeAllDNSServers(ctx context.Context, host string) []dnsProbeResult {
	servers, err := systemDNSServersFn()
	if err != nil {
		logError("dns: could not list DNS servers: %v", err)
		return nil
	}
	results := make([]dnsProbeResult, len(servers))
	var wg sync.WaitGroup
	for i, s := range servers {
		wg.Add(1)
		go func(i int, s dnsServer) {
			defer wg.Done()
			pctx, cancel := context.WithTimeout(ctx, dnsProbeTimeout)
			defer cancel()
			ips, perr := probeDNSServerFn(pctx, s.Addr, host)
			results[i] = dnsProbeResult{Server: s, IPs: ips, Err: perr}
		}(i, s)
	}
	wg.Wait()
	return results
}

// fallbackIPs returns the addresses to try, from the first server (in
// configuration order) that answered, IPv4 first, de-duplicated.
func fallbackIPs(results []dnsProbeResult) []net.IP {
	for _, r := range results {
		if r.Err != nil || len(r.IPs) == 0 {
			continue
		}
		ips := append([]net.IP(nil), r.IPs...)
		sort.SliceStable(ips, func(i, j int) bool {
			return ips[i].To4() != nil && ips[j].To4() == nil
		})
		seen := map[string]bool{}
		out := ips[:0]
		for _, ip := range ips {
			if !seen[ip.String()] {
				seen[ip.String()] = true
				out = append(out, ip)
			}
		}
		return out
	}
	return nil
}

// logDNSProbe writes one line per host at most once per dnsProbeLogInterval,
// e.g. `dns: no such host for oauth2.googleapis.com; direct answers: Ethernet
// 6 172.17.19.10 ok (4 addr), Ethernet 6 172.17.19.11 NXDOMAIN`.
func logDNSProbe(host string, results []dnsProbeResult) {
	dnsProbeLogMu.Lock()
	now := dnsHealNow()
	if last, ok := dnsProbeLogLast[host]; ok && now.Sub(last) < dnsProbeLogInterval {
		dnsProbeLogMu.Unlock()
		return
	}
	dnsProbeLogLast[host] = now
	dnsProbeLogMu.Unlock()

	logError("%s", dnsProbeLine(host, results))
}

// dnsProbeLine renders the evidence line logDNSProbe writes.
func dnsProbeLine(host string, results []dnsProbeResult) string {
	if len(results) == 0 {
		return fmt.Sprintf("dns: no such host for %s; no DNS servers configured on any connected adapter", host)
	}
	parts := make([]string, len(results))
	for i, r := range results {
		parts[i] = r.summary()
	}
	return fmt.Sprintf("dns: no such host for %s; direct answers: %s", host, strings.Join(parts, ", "))
}

// probeDNSServer asks one server for host's A and AAAA records with Go's
// own resolver, which sends the query straight to server:53 and never
// touches the Windows DNS Client cache.
func probeDNSServer(ctx context.Context, server net.IP, host string) ([]net.IP, error) {
	target := net.JoinHostPort(server.String(), "53")
	r := &net.Resolver{
		PreferGo: true,
		Dial: func(ctx context.Context, network, _ string) (net.Conn, error) {
			var d net.Dialer
			return d.DialContext(ctx, network, target)
		},
	}
	// Trailing dot: an absolute name, so no search suffix is appended.
	addrs, err := r.LookupIPAddr(ctx, strings.TrimSuffix(host, ".")+".")
	if err != nil {
		return nil, err
	}
	ips := make([]net.IP, 0, len(addrs))
	for _, a := range addrs {
		ips = append(ips, a.IP)
	}
	return ips, nil
}
