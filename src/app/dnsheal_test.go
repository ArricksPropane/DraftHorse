package main

import (
	"errors"
	"fmt"
	"net"
	"testing"
	"time"
)

func withDNSHealStubs(t *testing.T) (calls *int, now *time.Time) {
	t.Helper()
	c := 0
	n := time.Date(2026, 12, 4, 15, 0, 0, 0, time.UTC)
	origFn, origNow := flushDNSCacheFn, dnsHealNow
	flushDNSCacheFn = func() error { c++; return nil }
	dnsHealNow = func() time.Time { return n }
	dnsFlushMu.Lock()
	dnsFlushLast = time.Time{}
	dnsFlushMu.Unlock()
	t.Cleanup(func() {
		flushDNSCacheFn, dnsHealNow = origFn, origNow
		dnsFlushMu.Lock()
		dnsFlushLast = time.Time{}
		dnsFlushMu.Unlock()
	})
	return &c, &n
}

func notFoundErr() error {
	// Shape of the field error: refresh: Post "...": dial tcp: lookup ...: no such host
	dns := &net.DNSError{Err: "no such host", Name: "oauth2.googleapis.com", IsNotFound: true}
	op := &net.OpError{Op: "dial", Net: "tcp", Err: dns}
	return fmt.Errorf("refresh: %w", op)
}

func TestHealDNS_FlushesOnNoSuchHost(t *testing.T) {
	calls, _ := withDNSHealStubs(t)
	if !healDNSAfterFailure(notFoundErr()) {
		t.Fatal("expected a flush attempt for no such host")
	}
	if *calls != 1 {
		t.Fatalf("flush calls = %d, want 1", *calls)
	}
}

func TestHealDNS_RateLimited(t *testing.T) {
	calls, now := withDNSHealStubs(t)
	healDNSAfterFailure(notFoundErr())
	*now = now.Add(30 * time.Second)
	if healDNSAfterFailure(notFoundErr()) {
		t.Fatal("second flush within the interval should be suppressed")
	}
	*now = now.Add(31 * time.Second)
	if !healDNSAfterFailure(notFoundErr()) {
		t.Fatal("flush after the interval should run")
	}
	if *calls != 2 {
		t.Fatalf("flush calls = %d, want 2", *calls)
	}
}

func TestHealDNS_IgnoresOtherErrors(t *testing.T) {
	calls, _ := withDNSHealStubs(t)
	for _, err := range []error{
		nil,
		errors.New("gmail 500"),
		&net.DNSError{Err: "i/o timeout", Name: "x", IsTimeout: true},
		&net.OpError{Op: "dial", Net: "tcp", Err: errors.New("connection refused")},
	} {
		if healDNSAfterFailure(err) {
			t.Fatalf("unexpected flush for %v", err)
		}
	}
	if *calls != 0 {
		t.Fatalf("flush calls = %d, want 0", *calls)
	}
}

func TestHealDNS_StillClassifiedNetwork(t *testing.T) {
	if got := classifyAutomodeError(notFoundErr()); got != "network" {
		t.Fatalf("category = %q, want network", got)
	}
}
