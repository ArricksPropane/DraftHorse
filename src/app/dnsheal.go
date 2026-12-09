package main

import (
	"errors"
	"net"
	"sync"
	"time"
)

// ARRICKS-31: DNS negative-cache self-heal.
//
// Observed 2026-12-02 and again 2026-12-04 on one fleet PC: every Gmail call
// failed with `lookup oauth2.googleapis.com: no such host` for hours while
// nslookup against the DC resolved fine, and `ipconfig /flushdns` fixed it
// instantly both times. The Windows DNS Client had cached a "name does not
// exist" answer; Go on Windows resolves through that same client
// (GetAddrInfoW), so the app stayed stuck on it. The root cause is on the
// network side (see ENTERPRISE.md, "DNS: no such host"); this is the app-side
// mitigation so a stuck negative entry costs one retry, not a day of scans.
//
// On a not-found DNS failure we flush the resolver cache — what
// `ipconfig /flushdns` does, no elevation needed — at most once per
// dnsFlushMinInterval. Auto mode's next retry then resolves fresh; in manual
// mode the next "Create draft" click does.

const dnsFlushMinInterval = time.Minute

var (
	dnsFlushMu   sync.Mutex
	dnsFlushLast time.Time
	// flushDNSCacheFn is the platform flush (dnsheal_windows.go /
	// dnsheal_other.go); a var so tests can count calls.
	flushDNSCacheFn = flushDNSResolverCache
	dnsHealNow      = time.Now
)

// isDNSNotFound reports whether err is a "no such host" lookup failure — the
// only DNS failure a stale negative cache entry produces. Timeouts and
// server failures are left alone: flushing does not help them.
func isDNSNotFound(err error) bool {
	var dnsErr *net.DNSError
	if !errors.As(err, &dnsErr) {
		return false
	}
	return dnsErr.IsNotFound || dnsErr.Err == "no such host"
}

// healDNSAfterFailure flushes the OS resolver cache if err is a DNS
// not-found failure and the last flush was more than dnsFlushMinInterval ago.
// Returns true if a flush was attempted. Safe to call with any error.
func healDNSAfterFailure(err error) bool {
	if err == nil || !isDNSNotFound(err) {
		return false
	}
	dnsFlushMu.Lock()
	now := dnsHealNow()
	if !dnsFlushLast.IsZero() && now.Sub(dnsFlushLast) < dnsFlushMinInterval {
		dnsFlushMu.Unlock()
		return false
	}
	dnsFlushLast = now
	dnsFlushMu.Unlock()

	if ferr := flushDNSCacheFn(); ferr != nil {
		logError("dns: lookup failed (no such host); resolver cache flush failed: %v", ferr)
	} else {
		logInfo("dns: lookup failed (no such host); flushed the Windows DNS resolver cache, next attempt resolves fresh")
	}
	return true
}
