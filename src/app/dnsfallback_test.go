package main

import (
	"context"
	"errors"
	"net"
	"strings"
	"testing"
	"time"
)

type fakeTimeout struct{}

func (fakeTimeout) Error() string   { return "i/o timeout" }
func (fakeTimeout) Timeout() bool   { return true }
func (fakeTimeout) Temporary() bool { return true }

func nxdomain(host string) error {
	return &net.DNSError{Err: "no such host", Name: host, IsNotFound: true}
}

// withDNSFallbackStubs stubs the base dialer, the server list and the probe.
// dialOK lists the addresses (host:port) the fake network accepts; any
// other Google hostname dial fails with "no such host". Returns the dial log.
func withDNSFallbackStubs(t *testing.T, servers []dnsServer, answers map[string]dnsProbeResult, dialOK map[string]bool) *[]string {
	t.Helper()
	withDNSHealStubs(t)
	var dialed []string
	origDial, origServers, origProbe := baseDialFn, systemDNSServersFn, probeDNSServerFn
	baseDialFn = func(ctx context.Context, network, addr string) (net.Conn, error) {
		dialed = append(dialed, addr)
		if dialOK[addr] {
			c1, c2 := net.Pipe()
			t.Cleanup(func() { c1.Close(); c2.Close() })
			return c1, nil
		}
		host, _, _ := net.SplitHostPort(addr)
		if net.ParseIP(host) == nil {
			return nil, &net.OpError{Op: "dial", Net: network, Err: nxdomain(host)}
		}
		return nil, &net.OpError{Op: "dial", Net: network, Err: errors.New("connection refused")}
	}
	systemDNSServersFn = func() ([]dnsServer, error) { return servers, nil }
	probeDNSServerFn = func(ctx context.Context, server net.IP, host string) ([]net.IP, error) {
		r := answers[server.String()]
		return r.IPs, r.Err
	}
	dnsProbeLogMu.Lock()
	dnsProbeLogLast = map[string]time.Time{}
	dnsProbeLogMu.Unlock()
	t.Cleanup(func() {
		baseDialFn, systemDNSServersFn, probeDNSServerFn = origDial, origServers, origProbe
	})
	return &dialed
}

func TestDNSFallbackHost(t *testing.T) {
	for host, want := range map[string]bool{
		"oauth2.googleapis.com":  true,
		"www.googleapis.com":     true,
		"GMAIL.googleapis.com.":  true,
		"accounts.google.com":    true,
		"api.github.com":         false,
		"googleapis.com.evil.io": false,
		"mail.google.com":        false,
	} {
		if got := dnsFallbackHost(host); got != want {
			t.Errorf("dnsFallbackHost(%q) = %v, want %v", host, got, want)
		}
	}
}

func TestDNSFallback_DialsAddressFromWorkingServer(t *testing.T) {
	dc1, dc2 := net.ParseIP("172.17.19.10"), net.ParseIP("172.17.19.11")
	servers := []dnsServer{{"Ethernet 2", dc2}, {"Ethernet 6", dc1}}
	answers := map[string]dnsProbeResult{
		dc2.String(): {Err: nxdomain("oauth2.googleapis.com")},
		dc1.String(): {IPs: []net.IP{net.ParseIP("2607:f8b0::1"), net.ParseIP("142.250.1.1")}},
	}
	dialed := withDNSFallbackStubs(t, servers, answers, map[string]bool{"142.250.1.1:443": true})

	conn, err := dnsFallbackDial(context.Background(), "tcp", "oauth2.googleapis.com:443")
	if err != nil {
		t.Fatalf("expected the fallback to connect, got %v", err)
	}
	conn.Close()
	want := []string{"oauth2.googleapis.com:443", "142.250.1.1:443"}
	if strings.Join(*dialed, " ") != strings.Join(want, " ") {
		t.Errorf("dialed %v, want %v (IPv4 first, from the server that answered)", *dialed, want)
	}
}

func TestDNSFallback_AllServersNXDOMAINReturnsOriginalError(t *testing.T) {
	dc1 := net.ParseIP("172.17.19.10")
	withDNSFallbackStubs(t, []dnsServer{{"Ethernet 6", dc1}},
		map[string]dnsProbeResult{dc1.String(): {Err: nxdomain("oauth2.googleapis.com")}}, nil)

	_, err := dnsFallbackDial(context.Background(), "tcp", "oauth2.googleapis.com:443")
	if !isDNSNotFound(err) {
		t.Fatalf("want the original no-such-host error, got %v", err)
	}
}

func TestDNSFallback_FlushesResolverCache(t *testing.T) {
	dc1 := net.ParseIP("172.17.19.10")
	withDNSFallbackStubs(t, []dnsServer{{"Ethernet 6", dc1}},
		map[string]dnsProbeResult{dc1.String(): {Err: nxdomain("x")}}, nil)
	// withDNSFallbackStubs installed withDNSHealStubs; count through a fresh stub.
	n := 0
	flushDNSCacheFn = func() error { n++; return nil }

	_, _ = dnsFallbackDial(context.Background(), "tcp", "www.googleapis.com:443")
	if n != 1 {
		t.Errorf("flush calls = %d, want 1", n)
	}
}

func TestDNSFallback_OtherHostsUntouched(t *testing.T) {
	probed := false
	withDNSFallbackStubs(t, nil, nil, nil)
	probeDNSServerFn = func(context.Context, net.IP, string) ([]net.IP, error) { probed = true; return nil, nil }
	systemDNSServersFn = func() ([]dnsServer, error) { probed = true; return nil, nil }

	_, err := dnsFallbackDial(context.Background(), "tcp", "api.github.com:443")
	if !isDNSNotFound(err) {
		t.Fatalf("want the original error, got %v", err)
	}
	if probed {
		t.Error("non-Google host must not trigger a DNS probe")
	}
}

func TestDNSFallback_OtherErrorsUntouched(t *testing.T) {
	probed := false
	withDNSFallbackStubs(t, nil, nil, nil)
	systemDNSServersFn = func() ([]dnsServer, error) { probed = true; return nil, nil }

	_, err := dnsFallbackDial(context.Background(), "tcp", "10.0.0.1:443") // refused, not DNS
	if err == nil || isDNSNotFound(err) {
		t.Fatalf("want connection refused, got %v", err)
	}
	if probed {
		t.Error("a non-DNS failure must not trigger a DNS probe")
	}
}

func TestDNSProbeLine(t *testing.T) {
	results := []dnsProbeResult{
		{Server: dnsServer{"Ethernet 6", net.ParseIP("172.17.19.10")}, IPs: []net.IP{net.ParseIP("142.250.1.1")}},
		{Server: dnsServer{"Ethernet 6", net.ParseIP("172.17.19.11")}, Err: nxdomain("h")},
		{Server: dnsServer{"Ethernet 2", net.ParseIP("fec0:0:0:ffff::1")}, Err: &net.OpError{Op: "read", Err: fakeTimeout{}}},
	}
	got := dnsProbeLine("oauth2.googleapis.com", results)
	want := "dns: no such host for oauth2.googleapis.com; direct answers: " +
		"Ethernet 6 172.17.19.10 ok (1 addr), Ethernet 6 172.17.19.11 NXDOMAIN, Ethernet 2 fec0:0:0:ffff::1 timeout"
	if got != want {
		t.Errorf("got  %q\nwant %q", got, want)
	}
	if !strings.Contains(dnsProbeLine("h", nil), "no DNS servers configured") {
		t.Error("empty server list should say so")
	}
}

func TestFallbackIPs_SkipsFailedServersAndDedupes(t *testing.T) {
	got := fallbackIPs([]dnsProbeResult{
		{Err: nxdomain("h")},
		{IPs: []net.IP{net.ParseIP("::1"), net.ParseIP("1.2.3.4"), net.ParseIP("1.2.3.4")}},
		{IPs: []net.IP{net.ParseIP("9.9.9.9")}},
	})
	if len(got) != 2 || got[0].String() != "1.2.3.4" || got[1].String() != "::1" {
		t.Errorf("got %v, want [1.2.3.4 ::1]", got)
	}
}
