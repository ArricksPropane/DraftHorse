//go:build windows

package main

// V4 two-account tests (docs/V4-PLAN.md Phase 2): per-slot credential
// isolation, active-slot switching + persistence, and per-slot signature
// caches. All through the fake keyring — no Credential Manager access.

import (
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

// newTwoAccountApp builds an App with both slots on fake keyring stores.
func newTwoAccountApp() (*App, *fakeKeyringStore, *fakeKeyringStore) {
	a := &App{trayRefreshCh: make(chan struct{}, 1)}
	k0, k1 := newFakeKeyringStore(), newFakeKeyringStore()
	a.accounts[0] = NewAuthManagerWithStore(k0)
	a.accounts[1] = NewAuthManagerWithStore(k1)
	a.accounts[1].user = keyringUser2
	a.auth = a.accounts[0]
	return a, k0, k1
}

func TestAccountSlotsPersistToDistinctCredentialEntries(t *testing.T) {
	a, k0, k1 := newTwoAccountApp()
	a.accounts[0].tokens = &OAuthTokens{AccessToken: "tok-0", RefreshToken: "r0"}
	a.accounts[1].tokens = &OAuthTokens{AccessToken: "tok-1", RefreshToken: "r1"}
	if err := a.accounts[0].SaveToKeyring(); err != nil {
		t.Fatal(err)
	}
	if err := a.accounts[1].SaveToKeyring(); err != nil {
		t.Fatal(err)
	}
	if _, err := k0.Get(keyringService, keyringUser); err != nil {
		t.Errorf("slot 0 must persist under %q: %v", keyringUser, err)
	}
	if _, err := k1.Get(keyringService, keyringUser2); err != nil {
		t.Errorf("slot 1 must persist under %q: %v", keyringUser2, err)
	}
	// Cross-check: slot 1 must NOT have written slot 0's entry name.
	if _, err := k1.Get(keyringService, keyringUser); err == nil {
		t.Error("slot 1 wrote the slot-0 credential name — the slots would clobber each other on one shared store")
	}
}

func TestSetActiveAccountSwitchesAndPersists(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("APPDATA", dir)
	a, _, _ := newTwoAccountApp()

	if err := a.SetActiveAccount(1); err != nil {
		t.Fatal(err)
	}
	if a.auth != a.accounts[1] {
		t.Error("a.auth must repoint at slot 1")
	}
	if a.activeSlot() != 1 {
		t.Errorf("activeSlot() = %d, want 1", a.activeSlot())
	}
	// Persisted: a fresh settings load must come back with slot 1.
	if got := loadSettings(); got.ActiveAccount != 1 {
		t.Errorf("persisted ActiveAccount = %d, want 1", got.ActiveAccount)
	}
	if err := a.SetActiveAccount(2); err == nil {
		t.Error("slot 2 must be rejected — only 0 and 1 exist")
	}
}

func TestActiveAccountSettingClampsToZero(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("APPDATA", dir)
	if err := os.MkdirAll(filepath.Join(dir, "DraftHorse"), 0o700); err != nil {
		t.Fatal(err)
	}
	write := func(body string) {
		t.Helper()
		if err := os.WriteFile(filepath.Join(dir, "DraftHorse", "settings.json"), []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	// Absent (pre-4.0 file) → 0.
	write(`{"mode":"manual"}`)
	if got := loadSettings(); got.ActiveAccount != 0 {
		t.Errorf("absent field = %d, want 0", got.ActiveAccount)
	}
	// Hand-edited nonsense → 0, never an index out of range.
	write(`{"mode":"manual","active_account":7}`)
	if got := loadSettings(); got.ActiveAccount != 0 {
		t.Errorf("out-of-range clamp = %d, want 0", got.ActiveAccount)
	}
	write(`{"mode":"manual","active_account":1}`)
	if got := loadSettings(); got.ActiveAccount != 1 {
		t.Errorf("valid slot 1 = %d, want 1", got.ActiveAccount)
	}
}

func TestSignatureCachesArePerSlot(t *testing.T) {
	withStubbedAnnounce(t)
	a, _, _ := newTwoAccountApp()

	// Slot 0 caches its signature.
	if got := a.draftSignature(func() (string, error) { return "sig-loc-1", nil }); got != "sig-loc-1" {
		t.Fatalf("slot 0 fetch = %q", got)
	}
	// Switch to slot 1 — its cache is cold, so the fetch runs and must not
	// see slot 0's value.
	a.auth = a.accounts[1]
	if got := a.draftSignature(func() (string, error) { return "sig-loc-2", nil }); got != "sig-loc-2" {
		t.Fatalf("slot 1 fetch = %q", got)
	}
	// Back to slot 0: cached value survives the round trip untouched.
	a.auth = a.accounts[0]
	calls := 0
	if got := a.draftSignature(func() (string, error) { calls++; return "MUST-NOT-FETCH", nil }); got != "sig-loc-1" {
		t.Errorf("slot 0 cache = %q, want sig-loc-1", got)
	}
	if calls != 0 {
		t.Error("switching accounts must not evict the other slot's signature cache")
	}
}

func TestSignOutAccountLeavesOtherSlotUntouched(t *testing.T) {
	withStubbedAnnounce(t)
	a, k0, k1 := newTwoAccountApp()
	a.accounts[0].tokens = &OAuthTokens{AccessToken: "tok-0"}
	a.accounts[1].tokens = &OAuthTokens{AccessToken: "tok-1"}
	_ = a.accounts[0].SaveToKeyring()
	_ = a.accounts[1].SaveToKeyring()

	if err := a.SignOutAccount(1); err != nil {
		t.Fatal(err)
	}
	if a.accounts[1].tokens != nil {
		t.Error("slot 1 tokens must clear")
	}
	if _, err := k1.Get(keyringService, keyringUser2); err == nil {
		t.Error("slot 1 credential entry must be deleted")
	}
	if a.accounts[0].tokens == nil {
		t.Error("slot 0 must remain signed in")
	}
	if _, err := k0.Get(keyringService, keyringUser); err != nil {
		t.Errorf("slot 0 credential entry must survive: %v", err)
	}
}

// Review 2026-08-28 fixes.

func TestSlotSuffixIsTheOnePerSlotNamingRule(t *testing.T) {
	if got := slotSuffix(0); got != "" {
		t.Errorf("slot 0 must keep the pre-V4 names, got suffix %q", got)
	}
	if keyringUser+slotSuffix(1) != keyringUser2 {
		t.Errorf("keyringUser2 %q must equal keyringUser+slotSuffix(1) %q", keyringUser2, keyringUser+slotSuffix(1))
	}
	// A slot beyond the configured pair must NOT alias slot 0's credential —
	// the two accounts would clobber each other's tokens.
	if slotSuffix(2) == "" || slotSuffix(2) == slotSuffix(1) {
		t.Errorf("slot 2 suffix %q collides", slotSuffix(2))
	}
	if NewAuthManagerForSlot(1).keyringUserName() != keyringUser2 {
		t.Error("slot 1 manager must persist under keyringUser2")
	}
}

func TestSetActiveAccountSetsTrayStateForTheSlot(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("APPDATA", dir)
	a, _, _ := newTwoAccountApp()
	a.accounts[0].tokens = &OAuthTokens{AccessToken: "tok-0"}
	a.accounts[0].email = "one@x.com"

	// Switch to the EMPTY slot: tray must say sign-in required, not stay idle.
	if err := a.SetActiveAccount(1); err != nil {
		t.Fatal(err)
	}
	if got := a.getLastError(); got != "sign in required" {
		t.Errorf("tray error after switching to empty slot = %q, want 'sign in required'", got)
	}
	// Back to the signed-in slot: the red state must clear.
	if err := a.SetActiveAccount(0); err != nil {
		t.Fatal(err)
	}
	if got := a.getLastError(); got != "" {
		t.Errorf("tray error after switching to a signed-in slot = %q, want cleared", got)
	}
}

func TestActivatingATokenOnlySlotHydratesItsIdentity(t *testing.T) {
	userinfoSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`{"email":"two@x.com","name":"Two"}`))
	}))
	defer userinfoSrv.Close()
	userinfoEndpointOverride = userinfoSrv.URL
	t.Cleanup(func() { userinfoEndpointOverride = "" })

	dir := t.TempDir()
	t.Setenv("APPDATA", dir)
	a, _, _ := newTwoAccountApp()
	// Slot 1 as startup leaves it: tokens loaded, identity unknown.
	a.accounts[1].tokens = &OAuthTokens{AccessToken: "tok-1", Expiry: time.Now().Add(time.Hour)}

	if err := a.SetActiveAccount(1); err != nil {
		t.Fatal(err)
	}
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if a.accounts[1].Status().Email == "two@x.com" {
			return
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Errorf("activated slot never learned its email: %+v", a.accounts[1].Status())
}

// ARRICKS-35: startup loads the inactive slot's tokens without refreshing
// them, so after a night off its access token is already expired. Hydrating
// must refresh first, or userinfo 401s and the slot shows as "Account 2"
// in the window and "(not signed in)" in the tray until a relaunch.
func TestHydrateRefreshesAnExpiredInactiveSlotToken(t *testing.T) {
	tokenSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`{"access_token":"fresh-1","expires_in":3600,"token_type":"Bearer"}`))
	}))
	defer tokenSrv.Close()
	tokenEndpointOverride = tokenSrv.URL
	t.Cleanup(func() { tokenEndpointOverride = "" })

	userinfoSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer fresh-1" {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		_, _ = w.Write([]byte(`{"email":"two@x.com","name":"Two"}`))
	}))
	defer userinfoSrv.Close()
	userinfoEndpointOverride = userinfoSrv.URL
	t.Cleanup(func() { userinfoEndpointOverride = "" })

	a, _, k1 := newTwoAccountApp()
	a.accounts[0].tokens = &OAuthTokens{AccessToken: "tok-0", Expiry: time.Now().Add(time.Hour)}
	a.accounts[0].email = "one@x.com"
	// Slot 1 as startup leaves it the morning after: stale access token.
	a.accounts[1].tokens = &OAuthTokens{AccessToken: "stale-1", RefreshToken: "r1", Expiry: time.Now().Add(-10 * time.Hour)}

	a.hydrateAccount(a.accounts[1])
	waitForEmail(t, a.accounts[1], "two@x.com")

	if raw, err := k1.Get(keyringService, keyringUser2); err != nil || !strings.Contains(raw, "fresh-1") {
		t.Errorf("refreshed slot-1 token not persisted to its own entry: %q %v", raw, err)
	}
	if got := trayAccountLabel(1, a.GetAccounts()); got != "Draft to: two@x.com" {
		t.Errorf("tray row = %q", got)
	}
}

// A failed fetch (network not up yet at logon) is retried instead of
// leaving the identity blank until the next launch.
func TestHydrateRetriesAfterATransientFailure(t *testing.T) {
	oldDelays, oldEvery := hydrateRetryDelays, hydrateRetryEvery
	hydrateRetryDelays = []time.Duration{0, 10 * time.Millisecond}
	hydrateRetryEvery = 10 * time.Millisecond
	t.Cleanup(func() { hydrateRetryDelays, hydrateRetryEvery = oldDelays, oldEvery })

	var calls atomic.Int32
	userinfoSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if calls.Add(1) == 1 {
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		_, _ = w.Write([]byte(`{"email":"two@x.com"}`))
	}))
	defer userinfoSrv.Close()
	userinfoEndpointOverride = userinfoSrv.URL
	t.Cleanup(func() { userinfoEndpointOverride = "" })

	a, _, _ := newTwoAccountApp()
	a.accounts[1].tokens = &OAuthTokens{AccessToken: "tok-1", Expiry: time.Now().Add(time.Hour)}

	a.hydrateAccount(a.accounts[1])
	waitForEmail(t, a.accounts[1], "two@x.com")
}

// A revoked grant found while hydrating clears the slot, so it honestly
// reads "not signed in" everywhere instead of a nameless signed-in row.
func TestHydrateClearsASlotWhoseGrantIsRevoked(t *testing.T) {
	tokenSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusBadRequest)
		_, _ = w.Write([]byte(`{"error":"invalid_grant"}`))
	}))
	defer tokenSrv.Close()
	tokenEndpointOverride = tokenSrv.URL
	t.Cleanup(func() { tokenEndpointOverride = "" })

	a, _, _ := newTwoAccountApp()
	a.accounts[1].tokens = &OAuthTokens{AccessToken: "stale-1", RefreshToken: "r1", Expiry: time.Now().Add(-time.Hour)}

	a.hydrateAccount(a.accounts[1])
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) && a.accounts[1].Status().Authenticated {
		time.Sleep(10 * time.Millisecond)
	}
	if a.accounts[1].Status().Authenticated {
		t.Fatal("slot with a revoked grant still reads as signed in")
	}
	if got := trayAccountLabel(1, a.GetAccounts()); got != "Draft to: (not signed in)" {
		t.Errorf("tray row = %q", got)
	}
}

func TestTrayAccountLabelMatchesTheWindow(t *testing.T) {
	cases := []struct {
		info AccountInfo
		want string
	}{
		{AccountInfo{Slot: 1}, "Draft to: (not signed in)"},
		{AccountInfo{Slot: 1, Authenticated: true}, "Draft to: Account 2"},
		{AccountInfo{Slot: 1, Authenticated: true, Name: "Two"}, "Draft to: Two"},
		{AccountInfo{Slot: 1, Authenticated: true, Email: "two@x.com", Name: "Two"}, "Draft to: two@x.com"},
	}
	for _, c := range cases {
		accts := []AccountInfo{{Slot: 0}, c.info}
		if got := trayAccountLabel(1, accts); got != c.want {
			t.Errorf("trayAccountLabel(%+v) = %q, want %q", c.info, got, c.want)
		}
	}
	if got := trayAccountLabel(1, nil); got != "Draft to: (not signed in)" {
		t.Errorf("missing slot = %q", got)
	}
}

func waitForEmail(t *testing.T, am *AuthManager, want string) {
	t.Helper()
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		if am.Status().Email == want {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("slot never learned its email: %+v", am.Status())
}

// ARRICKS-37: the loop must not give up after the fixed delays. The fleet's
// DNS negative cache can outlast them, and giving up left the accounts
// nameless until a relaunch.
func TestHydrateKeepsRetryingPastTheFixedDelays(t *testing.T) {
	oldDelays, oldEvery := hydrateRetryDelays, hydrateRetryEvery
	hydrateRetryDelays = []time.Duration{0}
	hydrateRetryEvery = 5 * time.Millisecond
	t.Cleanup(func() { hydrateRetryDelays, hydrateRetryEvery = oldDelays, oldEvery })

	var calls atomic.Int32
	userinfoSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if calls.Add(1) <= 6 {
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		_, _ = w.Write([]byte(`{"email":"two@x.com"}`))
	}))
	defer userinfoSrv.Close()
	userinfoEndpointOverride = userinfoSrv.URL
	t.Cleanup(func() { userinfoEndpointOverride = "" })

	a, _, _ := newTwoAccountApp()
	a.accounts[1].tokens = &OAuthTokens{AccessToken: "tok-1", Expiry: time.Now().Add(time.Hour)}

	a.hydrateAccount(a.accounts[1])
	waitForEmail(t, a.accounts[1], "two@x.com")
}

// Showing the window wakes a loop that is sleeping out a long backoff.
func TestHydrateAllAccountsWakesASleepingRetry(t *testing.T) {
	oldDelays, oldEvery := hydrateRetryDelays, hydrateRetryEvery
	hydrateRetryDelays = []time.Duration{0}
	hydrateRetryEvery = time.Hour
	t.Cleanup(func() { hydrateRetryDelays, hydrateRetryEvery = oldDelays, oldEvery })

	var calls atomic.Int32
	userinfoSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if calls.Add(1) == 1 {
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		_, _ = w.Write([]byte(`{"email":"two@x.com"}`))
	}))
	defer userinfoSrv.Close()
	userinfoEndpointOverride = userinfoSrv.URL
	t.Cleanup(func() { userinfoEndpointOverride = "" })

	a, _, _ := newTwoAccountApp()
	a.accounts[1].tokens = &OAuthTokens{AccessToken: "tok-1", Expiry: time.Now().Add(time.Hour)}

	a.hydrateAccount(a.accounts[1])
	deadline := time.Now().Add(2 * time.Second)
	for calls.Load() < 1 && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
	}
	// First attempt failed; the loop now sleeps an hour unless woken.
	a.hydrateAllAccounts()
	waitForEmail(t, a.accounts[1], "two@x.com")
}
