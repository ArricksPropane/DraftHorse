package main

import (
	"strconv"
	"context"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/pkg/browser"
	"github.com/zalando/go-keyring"
	"golang.org/x/oauth2"
	"golang.org/x/oauth2/google"
	wruntime "github.com/wailsapp/wails/v2/pkg/runtime"
)

// Keyring service+user coordinates per CONTEXT D-11.
const (
	keyringService = "DraftHorse"
	// keyringUser is ACCOUNT SLOT 1's credential-manager username. V4
	// two-account support (docs/V4-PLAN.md Phase 2) stores slot 2 under
	// keyringUser2; the value for slot 1 is unchanged so a 3.x/4.0-single
	// token (and migrate.go's moved token) lands in slot 1 automatically.
	keyringUser  = "oauth-tokens"
	keyringUser2 = keyringUser + "-2" // == keyringUser + slotSuffix(1); kept as a named constant for the installer/tests
)

// KeyringStore abstracts the OS credential store so tests can inject a fake.
// The real implementation wraps zalando/go-keyring; the in-memory fake lives
// in auth_test.go. Methods must mirror zalando/go-keyring semantics:
// Get returns keyring.ErrNotFound when the entry is absent.
type KeyringStore interface {
	Get(service, user string) (string, error)
	Set(service, user, secret string) error
	Delete(service, user string) error
}

// realKeyringStore delegates to zalando/go-keyring package-level functions.
// Production code (via NewAuthManager) uses this; tests inject fakeKeyringStore.
type realKeyringStore struct{}

func (realKeyringStore) Get(service, user string) (string, error) {
	return keyring.Get(service, user)
}

func (realKeyringStore) Set(service, user, secret string) error {
	return keyring.Set(service, user, secret)
}

func (realKeyringStore) Delete(service, user string) error {
	return keyring.Delete(service, user)
}

// OAuth scopes (D-17 userinfo + AUTH-01 gmail).
const (
	scopeGmailCompose = "https://www.googleapis.com/auth/gmail.compose"
	// ARRICKS-07: gmail.send removed. Nothing in this codebase ever sends
	// mail — the only Gmail endpoint called is POST /users/me/drafts — so the
	// scope bought nothing while telling every user at the consent screen
	// that the app could send mail as them.
	//
	// ARRICKS-24 (deliberate house-rule-6 amendment, Dave's call): Gmail
	// never inserts the account signature into API-created drafts, so scan
	// drafts shipped unsigned. gmail.settings.basic is the NARROWEST scope
	// that can read users.settings.sendAs (there is no readonly variant);
	// it can manage Gmail settings but cannot read mail content. Used for
	// exactly one call: reading the default sendAs signature. Existing
	// installs must sign out/in once to grant it; until then the fetch
	// fails gracefully and drafts stay unsigned.
	scopeGmailSettingsBasic = "https://www.googleapis.com/auth/gmail.settings.basic"
	scopeUserinfoEmail      = "https://www.googleapis.com/auth/userinfo.email"
	scopeUserinfoProfile    = "https://www.googleapis.com/auth/userinfo.profile"
	loopbackFlowTimeout  = 5 * time.Minute // Claude discretion per CONTEXT
)

// userinfoEndpointOverride is empty in production (the real Google endpoint is
// used); tests set this to point at an httptest stub. Mirrors the
// tokenEndpointOverride / revokeEndpointOverride pattern.
var userinfoEndpointOverride = ""

func userinfoEndpoint() string {
	if userinfoEndpointOverride != "" {
		return userinfoEndpointOverride
	}
	return "https://www.googleapis.com/oauth2/v3/userinfo"
}

// ErrNotAuthenticated is returned when an auth-requiring operation runs
// against an AuthManager that has no tokens loaded.
var ErrNotAuthenticated = errors.New("not authenticated")

// ErrInvalidGrant signals that the refresh token was rejected by Google.
// Callers MUST treat this as "sign the user out and prompt re-auth"
// (CONTEXT D-05). Plan 04 wires the event emission.
var ErrInvalidGrant = errors.New("invalid_grant")

// OAuthTokens is the JSON blob stored in the Windows Credential Manager
// (single entry, no multi-account — D-11).
type OAuthTokens struct {
	AccessToken  string    `json:"access_token"`
	RefreshToken string    `json:"refresh_token"`
	TokenType    string    `json:"token_type"`
	Expiry       time.Time `json:"expiry"`
}

// AuthStatus is the Wails-bound payload consumed by the frontend for
// both GetAuthStatus() (pull) and the "auth-changed" event (push).
// Email / Name are in-memory only per D-17 (never persisted).
type AuthStatus struct {
	Authenticated bool   `json:"authenticated"`
	Email         string `json:"email,omitempty"`
	Name          string `json:"name,omitempty"`
}

// AuthManager owns the OAuth token lifecycle. Ref held on *App.
type AuthManager struct {
	// refresh serializes token refresh (D-13) AND sign-in (a user-initiated
	// sign-in with no token cannot race a refresh — draft buttons are
	// disabled per D-07, so contention is impossible in practice).
	refresh sync.Mutex

	// tokens is nil when signed out.
	tokens *OAuthTokens

	// email/name are fetched from userinfo after sign-in (D-17).
	// In-memory only — never written to disk.
	email string
	name  string

	// cancelFlow is set by SignIn while the loopback listener is running,
	// so a UI Cancel button can abort the flow. Plan 03 wires this.
	cancelFlow context.CancelFunc

	// keyring is the credential-store backend. Production uses realKeyringStore
	// (zalando/go-keyring); tests inject fakeKeyringStore for cross-platform
	// unit tests. Always non-nil — constructors set it.
	keyring KeyringStore

	// user is this manager's credential-manager username (keyringUser or
	// keyringUser2) — the only per-slot difference in persistence. Set by
	// the constructors; empty means keyringUser (pre-V4 constructors and
	// tests that build AuthManager structs directly).
	user string

	// hydrating is set while a hydrateAccount retry loop is running for
	// this manager, so a startup hydrate, a slot switch and a sign-in can
	// all ask for the identity without stacking goroutines.
	hydrating atomic.Bool

	// hydrateKick wakes a sleeping hydrate loop early (window shown), so a
	// user looking at a nameless account does not wait out the backoff.
	// Created on first use; see hydrateKickCh.
	hydrateKickOnce sync.Once
	hydrateKick     chan struct{}
}

// hydrateKickCh returns the manager's 1-slot wake channel.
func (am *AuthManager) hydrateKickCh() chan struct{} {
	am.hydrateKickOnce.Do(func() { am.hydrateKick = make(chan struct{}, 1) })
	return am.hydrateKick
}

// keyringUserName returns the slot's credential username, defaulting to the
// slot-1 name so zero-value/test-constructed managers keep pre-V4 behavior.
func (am *AuthManager) keyringUserName() string {
	if am.user == "" {
		return keyringUser
	}
	return am.user
}

// keyringStoreFactory is the seam for build-tag injection. Production code
// leaves it pointing at realKeyringStore (Windows Credential Manager via
// zalando/go-keyring); the //go:build e2e shim in auth_e2e.go swaps it for a
// fake populated from GOMAPI_E2E_FAKE_TOKEN_JSON so the Playwright harness can
// boot the app pre-authenticated without touching the real credential store.
var keyringStoreFactory func() KeyringStore = func() KeyringStore { return realKeyringStore{} }

// NewAuthManager constructs a fresh, signed-out slot-1 AuthManager backed by
// the real Windows Credential Manager (via zalando/go-keyring).
func NewAuthManager() *AuthManager {
	return NewAuthManagerWithStore(keyringStoreFactory())
}

// slotSuffix is THE per-slot naming rule for the credential entry (it also
// named the ARRICKS-21 browser profiles until ARRICKS-31 removed them):
// slot 0 keeps the pre-V4 names ("" suffix) so migration carries over;
// every other slot gets "-<n+1>". One function so a slot can never fail OPEN
// onto slot 0's names (review 2026-08-28: two independent `if slot == 1`
// checks defaulted any other value to slot 0's credential).
func slotSuffix(slot int) string {
	if slot <= 0 {
		return ""
	}
	return "-" + strconv.Itoa(slot+1)
}

// NewAuthManagerForSlot constructs the manager for an account slot,
// persisting to that slot's credential entry. V4 two-account support.
func NewAuthManagerForSlot(slot int) *AuthManager {
	am := NewAuthManagerWithStore(keyringStoreFactory())
	am.user = keyringUser + slotSuffix(slot)
	return am
}

// NewAuthManagerWithStore constructs an AuthManager with a custom keyring
// backend. Tests use this to inject an in-memory fakeKeyringStore; production
// code should use NewAuthManager. The store must not be nil.
func NewAuthManagerWithStore(store KeyringStore) *AuthManager {
	return &AuthManager{keyring: store}
}

// Status returns the current in-memory auth view. Safe to call concurrently.
func (am *AuthManager) Status() AuthStatus {
	am.refresh.Lock()
	defer am.refresh.Unlock()
	if am.tokens == nil {
		return AuthStatus{Authenticated: false}
	}
	return AuthStatus{
		Authenticated: true,
		Email:         am.email,
		Name:          am.name,
	}
}

// LoadFromKeyring reads persisted tokens out of Windows Credential Manager.
// keyring.ErrNotFound is converted to nil + tokens=nil (signed-out state,
// D-12 — not an error on first run or after sign-out).
func (am *AuthManager) LoadFromKeyring() error {
	am.refresh.Lock()
	defer am.refresh.Unlock()

	raw, err := am.keyring.Get(keyringService, am.keyringUserName())
	if errors.Is(err, keyring.ErrNotFound) {
		am.tokens = nil
		return nil
	}
	if err != nil {
		return fmt.Errorf("keyring load: %w", err)
	}
	var t OAuthTokens
	if err := json.Unmarshal([]byte(raw), &t); err != nil {
		return fmt.Errorf("keyring decode: %w", err)
	}
	am.tokens = &t
	return nil
}

// saveToKeyringLocked persists am.tokens. Caller must hold am.refresh OR be in
// a single-threaded context (e.g., inside SignIn which already locks).
// Separate exported variant is intentional — Plan 03 calls this while
// already holding the mutex. Do NOT add locking here.
func (am *AuthManager) saveToKeyringLocked() error {
	if am.tokens == nil {
		return errors.New("saveToKeyring: tokens is nil")
	}
	data, err := json.Marshal(am.tokens)
	if err != nil {
		return fmt.Errorf("keyring encode: %w", err)
	}
	if err := am.keyring.Set(keyringService, am.keyringUserName(), string(data)); err != nil {
		return fmt.Errorf("keyring save: %w", err)
	}
	return nil
}

// SaveToKeyring is the public wrapper that acquires the mutex.
// Used only by tests; production code paths call saveToKeyringLocked
// while already holding am.refresh.
func (am *AuthManager) SaveToKeyring() error {
	am.refresh.Lock()
	defer am.refresh.Unlock()
	return am.saveToKeyringLocked()
}

// clearTokensLocked wipes in-memory state AND the keyring entry. Caller must
// hold am.refresh. keyring.ErrNotFound on Delete is swallowed (signing out
// twice is a no-op — D-12). Mirrors the saveToKeyringLocked pattern so callers
// inside a critical section can invoke the clear without re-locking.
func (am *AuthManager) clearTokensLocked() error {
	am.tokens = nil
	am.email = ""
	am.name = ""
	if err := am.keyring.Delete(keyringService, am.keyringUserName()); err != nil && !errors.Is(err, keyring.ErrNotFound) {
		return fmt.Errorf("keyring delete: %w", err)
	}
	return nil
}

// ClearTokens wipes in-memory state AND the keyring entry. keyring.ErrNotFound
// on Delete is swallowed (signing out twice is a no-op — D-12).
func (am *AuthManager) ClearTokens() error {
	am.refresh.Lock()
	defer am.refresh.Unlock()
	return am.clearTokensLocked()
}

// newOAuthConfig builds a *oauth2.Config with the four required scopes and the
// Google endpoint. redirectURL must include the loopback port (e.g.,
// "http://127.0.0.1:12345/callback").
func newOAuthConfig(redirectURL string) *oauth2.Config {
	return &oauth2.Config{
		ClientID:     oauthClientID,
		ClientSecret: oauthClientSecret,
		RedirectURL:  redirectURL,
		Scopes: []string{
			scopeGmailCompose,
			scopeGmailSettingsBasic, // ARRICKS-24: signature read only
			scopeUserinfoEmail,
			scopeUserinfoProfile,
		},
		Endpoint: google.Endpoint,
	}
}

// randomState generates a 43-char URL-safe base64 state parameter (32 random
// bytes → 43 base64url chars). Used as CSRF token per T-08-20.
func randomState() (string, error) {
	b := make([]byte, 32)
	if _, err := rand.Read(b); err != nil {
		return "", fmt.Errorf("randomState: %w", err)
	}
	return base64.RawURLEncoding.EncodeToString(b), nil
}

// openBrowser launches the user's default browser via github.com/pkg/browser
// (D-02, AUTH-02). This avoids passing the auth URL as a rundll32 positional
// argument, removing a command-injection surface on Windows.
func openBrowser(authURL string) error {
	return browser.OpenURL(authURL)
}

// prepareLoopback binds a single-shot HTTP listener on 127.0.0.1:<ephemeral>,
// registers the callback handler, and returns the redirectURL before blocking.
// This split allows the caller to hand the redirectURL to newOAuthConfig and
// then call wait() after opening the browser.
//
// cleanup MUST be called regardless of wait() outcome (defer is recommended).
// wait() blocks until a callback arrives or ctx is cancelled.
func (am *AuthManager) prepareLoopback(ctx context.Context, expectedState string) (redirectURL string, wait func() (string, error), cleanup func(), err error) {
	lis, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return "", nil, nil, fmt.Errorf("loopback listen: %w", err)
	}
	port := lis.Addr().(*net.TCPAddr).Port
	redirectURL = fmt.Sprintf("http://127.0.0.1:%d/callback", port)

	codeCh := make(chan string, 1)
	errCh := make(chan error, 1)
	var once sync.Once
	send := func(c string, e error) {
		once.Do(func() {
			if e != nil {
				errCh <- e
			} else {
				codeCh <- c
			}
		})
	}

	const successHTML = `<!doctype html><html><head><meta charset="utf-8"><title>DraftHorse</title></head><body style="font-family:sans-serif;padding:2em"><h2>Signed in to DraftHorse</h2><p>You can close this tab and return to the app.</p></body></html>`
	const failureHTML = `<!doctype html><html><head><meta charset="utf-8"><title>DraftHorse</title></head><body style="font-family:sans-serif;padding:2em"><h2>Sign-in failed</h2><p>Return to DraftHorse to try again.</p></body></html>`

	srv := &http.Server{
		Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path != "/callback" {
				http.NotFound(w, r)
				return
			}
			q := r.URL.Query()
			if e := q.Get("error"); e != "" {
				w.Header().Set("Content-Type", "text/html; charset=utf-8")
				_, _ = w.Write([]byte(failureHTML))
				send("", fmt.Errorf("oauth error: %s", e))
				return
			}
			if q.Get("state") != expectedState {
				w.Header().Set("Content-Type", "text/html; charset=utf-8")
				_, _ = w.Write([]byte(failureHTML))
				send("", errors.New("state mismatch"))
				return
			}
			w.Header().Set("Content-Type", "text/html; charset=utf-8")
			_, _ = w.Write([]byte(successHTML))
			send(q.Get("code"), nil)
		}),
	}

	go func() { _ = srv.Serve(lis) }()

	cleanup = func() { _ = srv.Shutdown(context.Background()) }
	wait = func() (string, error) {
		select {
		case c := <-codeCh:
			return c, nil
		case e := <-errCh:
			return "", e
		case <-ctx.Done():
			return "", ctx.Err()
		}
	}
	return redirectURL, wait, cleanup, nil
}

// runLoopback is the convenience wrapper used by SignIn. It calls prepareLoopback,
// blocks until a callback arrives (or ctx cancels), then shuts down the listener.
func (am *AuthManager) runLoopback(ctx context.Context, expectedState string) (string, string, error) {
	redirectURL, wait, cleanup, err := am.prepareLoopback(ctx, expectedState)
	if err != nil {
		return "", "", err
	}
	defer cleanup()
	code, err := wait()
	return code, redirectURL, err
}

// userinfoResponse matches https://www.googleapis.com/oauth2/v3/userinfo.
// Only email + name are consumed; other fields are tolerated but ignored.
type userinfoResponse struct {
	Email string `json:"email"`
	Name  string `json:"name"`
}

// errUserinfoUnauthorized marks a 401 from userinfo: the access token was
// rejected even though its recorded expiry said it was still good.
var errUserinfoUnauthorized = errors.New("userinfo: status 401")

// fetchUserInfoLocked populates am.email / am.name from the userinfo endpoint.
// Non-fatal to its callers' sign-in state (the tokens stay valid either
// way), but the error is returned so hydrateAccount can retry — before
// ARRICKS-35 a single failed fetch left the identity blank until the next
// launch. Caller must hold am.refresh.
func (am *AuthManager) fetchUserInfoLocked(ctx context.Context) error {
	if am.tokens == nil {
		return ErrNotAuthenticated
	}
	req, err := http.NewRequestWithContext(ctx, "GET", userinfoEndpoint(), nil)
	if err != nil {
		logError("oauth userinfo: build request: %v", err)
		return err
	}
	req.Header.Set("Authorization", "Bearer "+am.tokens.AccessToken)
	client := &http.Client{Timeout: 10 * time.Second}
	resp, err := client.Do(req)
	if err != nil {
		logError("oauth userinfo: %v", err)
		healDNSAfterFailure(err) // ARRICKS-31: same stale-resolver failure as the token endpoint
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode == http.StatusUnauthorized {
		logError("oauth userinfo: status 401")
		return errUserinfoUnauthorized
	}
	if resp.StatusCode != http.StatusOK {
		logError("oauth userinfo: status %d", resp.StatusCode)
		return fmt.Errorf("userinfo: status %d", resp.StatusCode)
	}
	var u userinfoResponse
	if err := json.NewDecoder(resp.Body).Decode(&u); err != nil {
		logError("oauth userinfo decode: %v", err)
		return err
	}
	am.email = u.Email
	am.name = u.Name
	logInfo("oauth: signed in as %s", am.email)
	return nil
}

// hydrateIdentityLocked refreshes the access token if it is near or past
// expiry, then fetches userinfo; a 401 forces one refresh and one retry.
//
// The refresh is the ARRICKS-35 fix. The inactive slot's tokens are loaded
// from the credential store at startup WITHOUT a refresh, and nothing else
// refreshes them while the slot stays inactive (the draft path and the
// signature prime only touch the active manager). So whenever the app
// starts more than an hour after that slot's token was last saved — every
// morning, in practice — the stored access token is already expired,
// userinfo answers 401, and the slot showed as "Account 2" in the window
// and "(not signed in)" in the tray until something else happened to
// refresh it. Caller must hold am.refresh.
func (am *AuthManager) hydrateIdentityLocked(ctx context.Context) error {
	if err := am.refreshIfNeededLocked(ctx); err != nil {
		return err
	}
	err := am.fetchUserInfoLocked(ctx)
	if !errors.Is(err, errUserinfoUnauthorized) || am.tokens == nil {
		return err
	}
	am.tokens.Expiry = time.Now().Add(-time.Minute)
	if err := am.refreshIfNeededLocked(ctx); err != nil {
		return err
	}
	return am.fetchUserInfoLocked(ctx)
}

// signInLocked drives the full loopback + PKCE flow. Caller holds am.refresh.
func (am *AuthManager) signInLocked(parent context.Context) error {
	flowCtx, cancel := context.WithTimeout(parent, loopbackFlowTimeout)
	defer cancel()
	am.cancelFlow = cancel

	state, err := randomState()
	if err != nil {
		return err
	}
	verifier := oauth2.GenerateVerifier()

	redirectURL, wait, cleanup, err := am.prepareLoopback(flowCtx, state)
	if err != nil {
		return err
	}
	defer cleanup()

	cfg := newOAuthConfig(redirectURL)
	authURL := cfg.AuthCodeURL(
		state,
		oauth2.AccessTypeOffline,
		oauth2.S256ChallengeOption(verifier),
		oauth2.SetAuthURLParam("prompt", "consent"),
	)

	logInfo("oauth: opening browser for sign-in (redirect=%s)", redirectURL)
	if err := openBrowser(authURL); err != nil {
		return fmt.Errorf("open browser: %w", err)
	}

	code, err := wait()
	if err != nil {
		return fmt.Errorf("loopback wait: %w", err)
	}

	token, err := cfg.Exchange(flowCtx, code, oauth2.VerifierOption(verifier))
	if err != nil {
		return fmt.Errorf("token exchange: %w", err)
	}
	if token.RefreshToken == "" {
		return errors.New("token exchange: no refresh_token returned (consent may not have been re-granted)")
	}

	am.tokens = &OAuthTokens{
		AccessToken:  token.AccessToken,
		RefreshToken: token.RefreshToken,
		TokenType:    token.TokenType,
		Expiry:       token.Expiry,
	}
	if err := am.saveToKeyringLocked(); err != nil {
		// Keyring write failure: wipe in-memory so we don't pretend to be signed in.
		am.tokens = nil
		return fmt.Errorf("keyring save: %w", err)
	}

	// Userinfo is non-fatal — log if it fails, user is still signed in.
	_ = am.fetchUserInfoLocked(flowCtx)

	logInfo("oauth: sign-in complete, token expires %s", token.Expiry.Format(time.RFC3339))
	return nil
}

// ---- Wails bindings on *App (D-19). ----

// GetAuthStatus is called by the frontend on mount to render the
// welcome/sign-in screen vs the queue view. Never returns an error.
func (a *App) GetAuthStatus() AuthStatus {
	am := a.activeAuth()
	if am == nil {
		return AuthStatus{Authenticated: false}
	}
	return am.Status()
}

// SignIn runs the full desktop OAuth flow for the ACTIVE slot. Kept as the
// frontend's binding; the body lives in SignInAccount (review 2026-08-28:
// the two had drifted — one refreshed the tray rows, the other did not).
func (a *App) SignIn() error {
	am := a.activeAuth()
	if am == nil {
		return errors.New("auth manager not initialized")
	}
	// By manager, not by slot: tests (and the pre-V4 shape) may install an
	// active manager that is not in the roster, and activeSlot() would then
	// resolve to slot 0's manager instead of the one actually active.
	return a.signInManager(am, a.activeSlot())
}

// tokenEndpointOverride / revokeEndpointOverride are empty in production
// (the real Google endpoints are used); tests set these to point at httptest stubs.
var (
	tokenEndpointOverride  = ""
	revokeEndpointOverride = ""
)

func tokenEndpoint() string {
	if tokenEndpointOverride != "" {
		return tokenEndpointOverride
	}
	return "https://oauth2.googleapis.com/token"
}

func revokeEndpoint() string {
	if revokeEndpointOverride != "" {
		return revokeEndpointOverride
	}
	return "https://oauth2.googleapis.com/revoke"
}

// refreshIfNeededLocked implements the D-13 proactive refresh.
// Caller must hold am.refresh. Returns ErrNotAuthenticated when no tokens,
// nil when the current access token is still valid >5 minutes out,
// ErrInvalidGrant on 400 invalid_grant (tokens are cleared), or a wrapped
// error for transient failures (tokens are retained).
func (am *AuthManager) refreshIfNeededLocked(ctx context.Context) error {
	if am.tokens == nil {
		return ErrNotAuthenticated
	}
	if time.Until(am.tokens.Expiry) > 5*time.Minute {
		return nil
	}
	if am.tokens.RefreshToken == "" {
		return ErrInvalidGrant
	}

	form := url.Values{
		"client_id":     {oauthClientID},
		"client_secret": {oauthClientSecret},
		"refresh_token": {am.tokens.RefreshToken},
		"grant_type":    {"refresh_token"},
	}
	req, err := http.NewRequestWithContext(ctx, "POST", tokenEndpoint(), strings.NewReader(form.Encode()))
	if err != nil {
		return fmt.Errorf("refresh: build request: %w", err)
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	client := &http.Client{Timeout: 15 * time.Second}
	resp, err := client.Do(req)
	if err != nil {
		return fmt.Errorf("refresh: %w", err)
	}
	defer resp.Body.Close()

	body, _ := io.ReadAll(resp.Body)
	if resp.StatusCode == 400 {
		var e struct {
			Error            string `json:"error"`
			ErrorDescription string `json:"error_description"`
		}
		_ = json.Unmarshal(body, &e)
		if e.Error == "invalid_grant" || e.Error == "invalid_client" {
			// D-05 / D-12: clear tokens, clear keyring, bubble up classified error.
			// ARRICKS-40: log Google's description (a fixed phrase such as
			// "Token has been expired or revoked." — never mail content or
			// addresses, rule 7) so field logs can tell a revoked grant from
			// a wrong client secret.
			logError("oauth refresh: %s (%s) — clearing tokens", e.Error, logSafeOAuthDescription(e.ErrorDescription))
			am.tokens = nil
			am.email = ""
			am.name = ""
			_ = am.keyring.Delete(keyringService, am.keyringUserName())
			return ErrInvalidGrant
		}
		return fmt.Errorf("refresh: 400 %s", e.Error)
	}
	if resp.StatusCode != 200 {
		return fmt.Errorf("refresh: status %d", resp.StatusCode)
	}

	var r struct {
		AccessToken  string `json:"access_token"`
		ExpiresIn    int    `json:"expires_in"`
		TokenType    string `json:"token_type"`
		RefreshToken string `json:"refresh_token,omitempty"`
	}
	if err := json.Unmarshal(body, &r); err != nil {
		return fmt.Errorf("refresh: decode: %w", err)
	}
	if r.AccessToken == "" {
		return errors.New("refresh: empty access_token in response")
	}

	am.tokens.AccessToken = r.AccessToken
	am.tokens.Expiry = time.Now().Add(time.Duration(r.ExpiresIn) * time.Second)
	if r.TokenType != "" {
		am.tokens.TokenType = r.TokenType
	}
	if r.RefreshToken != "" {
		am.tokens.RefreshToken = r.RefreshToken
	}
	if err := am.saveToKeyringLocked(); err != nil {
		logError("oauth refresh: keyring save: %v", err)
		// Don't fail the refresh on keyring save error — in-memory token is good
		// for this process. Next restart will re-refresh.
	}
	logInfo("oauth: access token refreshed, new expiry %s", am.tokens.Expiry.Format(time.RFC3339))
	return nil
}

// revokeRefreshToken is best-effort per D-15 (5s timeout). Failures are
// logged. NOT called by sign-out since ARRICKS-40 (see signOutManager):
// revoking kills the account's grant on every machine, not just this one.
// Kept only for an explicit "revoke everywhere" action, should one be added.
func (am *AuthManager) revokeRefreshToken(parent context.Context) {
	if am.tokens == nil || am.tokens.RefreshToken == "" {
		return
	}
	ctx, cancel := context.WithTimeout(parent, 5*time.Second)
	defer cancel()

	body := "token=" + url.QueryEscape(am.tokens.RefreshToken)
	req, err := http.NewRequestWithContext(ctx, "POST", revokeEndpoint(), strings.NewReader(body))
	if err != nil {
		logError("oauth revoke: build request: %v", err)
		return
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	client := &http.Client{Timeout: 5 * time.Second}
	resp, err := client.Do(req)
	if err != nil {
		logError("oauth revoke: %v", err)
		return
	}
	defer resp.Body.Close()
	// 200 = revoked. 400 with invalid_token = already revoked (treat as success).
	if resp.StatusCode == 200 {
		logInfo("oauth: refresh token revoked")
		return
	}
	if resp.StatusCode == 400 {
		logInfo("oauth: revoke returned 400 (token likely already revoked) — treating as success")
		return
	}
	logError("oauth revoke: status %d", resp.StatusCode)
}

// GmailCall is the signature Phase 9's draft-creation code will satisfy.
// The statusCode return is ONLY inspected for 401 — it is the caller's signal
// that the access token was rejected and a refresh + retry should be attempted.
// Any other status with a non-nil err is bubbled up verbatim (no retry).
// Callers that return (non-401, nil) are treated as success regardless of the
// numeric status; callers must therefore always pair a failed HTTP response with
// a non-nil err. The (0, someErr) case (transport failure before any HTTP status
// is known) is safely handled: status 0 != 401, so the error is returned directly.
type GmailCall func(accessToken string) (statusCode int, err error)

// MakeAuthenticatedGmailCall is the public helper Phase 9 uses. It ensures
// a fresh access token (proactive D-13), invokes fn, and on a single 401
// forces a refresh and retries once. A second 401 — or any refresh error
// classifying as invalid_grant — triggers sign-out and emits auth-changed.
//
// Contract: fn must return (401, non-nil-err) to trigger the retry path.
// Any other (status, err) combination where err != nil is returned as-is.
// Any (status, nil) combination where status != 401 is treated as success.
func (a *App) MakeAuthenticatedGmailCall(ctx context.Context, fn GmailCall) error {
	// V4: pin the manager once — an account switch mid-call must not mix
	// slot A's refresh with slot B's token. Everything below reads `am`.
	am := a.activeAuth()
	if am == nil {
		return ErrNotAuthenticated
	}
	// Proactive refresh.
	am.refresh.Lock()
	if err := am.refreshIfNeededLocked(ctx); err != nil {
		am.refresh.Unlock()
		if errors.Is(err, ErrInvalidGrant) {
			a.emitAuthChanged()
			a.SetTrayError("sign-in expired")
		}
		return err
	}
	token := am.tokens.AccessToken
	am.refresh.Unlock()

	status, err := fn(token)
	if err == nil && status != 401 {
		return nil
	}
	if status != 401 {
		return err
	}

	// Reactive: force refresh and retry once. We hold am.refresh across the
	// retry fn() call AND the classify-and-clear that follows, so no concurrent
	// caller can observe the stale access token between the refresh result and
	// the clear. The retry is bounded by fn's own HTTP timeout.
	am.refresh.Lock()
	// Force refresh by backdating expiry.
	if am.tokens != nil {
		am.tokens.Expiry = time.Now().Add(-time.Minute)
	}
	if err := am.refreshIfNeededLocked(ctx); err != nil {
		am.refresh.Unlock()
		if errors.Is(err, ErrInvalidGrant) {
			a.emitAuthChanged()
			a.SetTrayError("sign-in expired")
		}
		return err
	}
	token = am.tokens.AccessToken

	status, err = fn(token)
	if status == 401 {
		// Second 401 after fresh token — classify as invalid_grant path.
		// Clear while still holding the lock to close the race window.
		_ = am.clearTokensLocked()
		am.refresh.Unlock()
		a.emitAuthChanged()
		a.SetTrayError("sign-in expired")
		return ErrInvalidGrant
	}
	am.refresh.Unlock()
	return err
}

// emitAuthChanged pushes the current Status() to the frontend.
func (a *App) emitAuthChanged() {
	am := a.activeAuth()
	if a.ctx == nil || am == nil {
		return
	}
	wruntime.EventsEmit(a.ctx, "auth-changed", am.Status())
}

// SignOut signs the ACTIVE slot out. Body lives in SignOutAccount.
// Does NOT quit the app (D-16) — watcher keeps running, tray stays.
func (a *App) SignOut() error {
	am := a.activeAuth()
	if am == nil {
		return errors.New("auth manager not initialized")
	}
	return a.signOutManager(am, a.activeSlot())
}

// bootstrapAuth loads any persisted tokens, triggers a proactive refresh if
// needed, and emits the initial auth-changed event. Runs under App.startup.
// On invalid_grant or any keyring error, proceeds as signed-out.
// Safe to call once per startup.
//
// Returns a channel that is closed when the async userinfo fetch goroutine
// completes so callers (tests) can wait deterministically. Production callers
// MAY discard the channel; discarding a receive-only channel is valid Go.
//
// WR-02 (2026-04-19): prior to this change, bootstrapAuth spawned a
// fire-and-forget goroutine that leaked under -race in TestBootstrapAuth*
// tests because tests exited before the goroutine contacted the real Google
// userinfo endpoint. The returned channel lets tests stub userinfoEndpointOverride
// and wait with a timeout select instead of relying on process-exit timing.
func (a *App) bootstrapAuth() <-chan struct{} {
	done := make(chan struct{})
	// Pinned once: everything below (including the async userinfo goroutine)
	// must talk to the manager that was active at bootstrap, not whatever
	// a.auth points at by the time the goroutine runs.
	am := a.activeAuth()
	if am == nil {
		close(done)
		return done
	}
	if err := am.LoadFromKeyring(); err != nil {
		logError("oauth bootstrap: keyring load: %v", err)
		a.SetTrayError("credential store unavailable")
		a.emitAuthChanged()
		close(done)
		return done
	}
	if am.tokens == nil {
		logInfo("oauth bootstrap: no tokens, signed-out state")
		a.SetTrayError("sign in required")
		a.emitAuthChanged()
		close(done)
		return done
	}
	// Proactive refresh if within 5 minutes of expiry.
	am.refresh.Lock()
	err := am.refreshIfNeededLocked(a.ctx)
	am.refresh.Unlock()
	if errors.Is(err, ErrInvalidGrant) {
		logInfo("oauth bootstrap: invalid_grant — prompting re-sign-in")
		a.SetTrayError("sign-in expired")
		a.emitAuthChanged()
		close(done)
		return done
	}
	if err != nil {
		// Transient: keep tokens (refreshIfNeededLocked did not clear them),
		// surface as signed-in with a warning log. First Gmail call will retry.
		logError("oauth bootstrap: refresh deferred: %v", err)
	}
	// Tokens present and valid (or transient-error kept) — tray should show idle
	// regardless of the async userinfo fetch outcome.
	a.SetTrayIdle("watching for emails")
	logInfo("oauth bootstrap: signed in, token expires %s", am.tokens.Expiry.Format(time.RFC3339))
	// Kick off async userinfo fetch and emit auth-changed ONCE after it settles.
	// We deliberately do NOT emit synchronously here — a pre-userinfo emission
	// would flash an authenticated header with empty email/name. The Svelte
	// frontend renders the queue view from the initial GetAuthStatus() pull
	// on mount, and updates email/name via this single async emit.
	// The returned done channel is closed when the goroutine completes (WR-02).
	go func() {
		defer close(done)
		am.refresh.Lock()
		_ = am.fetchUserInfoLocked(a.ctx)
		am.refresh.Unlock()
		a.emitAuthChanged()    // single emission, email/name populated
		a.signalTrayRefresh() // tray reads SignedIn from auth.Status() — refresh after auth settles
		// ARRICKS-35: a failed fetch (network not up yet at logon, a DNS
		// hiccup) used to leave the header blank until the next launch.
		a.hydrateAccount(am)
	}()
	return done
}

// ---------------------------------------------------------------------------
// V4 two-account support (docs/V4-PLAN.md Phase 2)
//
// Model (Dave's decision, 2026-08-26): both accounts stay signed in; exactly
// one is ACTIVE and every scan drafts to it. The chooser is a pair of radio
// rows in the tray menu AND a switch in the main window — set before
// scanning; no prompt ever enters the scan flow. a.auth remains the single
// pointer the whole draft path reads: switching accounts just repoints it,
// so automode, MakeAuthenticatedGmailCall, and the draft-open path needed no
// per-call changes.
//
// Known benign race, accepted deliberately: a switch DURING a queue drain
// can stamp one in-flight draft with the previous account's signature or
// open its Drafts list in the previous profile. The token itself is pinned
// per-call, so the draft always lands in the account whose token created it.
// ---------------------------------------------------------------------------

// AccountInfo is the Wails-bound per-slot view for the account switcher.
type AccountInfo struct {
	Slot          int    `json:"slot"`
	Authenticated bool   `json:"authenticated"`
	Email         string `json:"email,omitempty"`
	Name          string `json:"name,omitempty"`
	Active        bool   `json:"active"`
}

// activeAuth returns the ACTIVE manager. a.auth is written by
// SetActiveAccount on the tray/binding goroutines and read by automode,
// the draft path, the tray refresh and the signature prime — reads and
// writes go through authMu so the switch is a proper synchronized
// publication, not a data race (review 2026-08-28).
func (a *App) activeAuth() *AuthManager {
	a.authMu.RLock()
	defer a.authMu.RUnlock()
	return a.auth
}

func (a *App) setActiveAuth(am *AuthManager) {
	a.authMu.Lock()
	a.auth = am
	a.authMu.Unlock()
}

// account returns the manager for slot (0 or 1), nil on out-of-range.
func (a *App) account(slot int) *AuthManager {
	if slot < 0 || slot >= len(a.accounts) {
		return nil
	}
	return a.accounts[slot]
}

// activeSlot returns the index a.auth currently points at (0 when unset —
// the pre-V4 single-account shape used by most tests).
func (a *App) activeSlot() int {
	active := a.activeAuth()
	for i, am := range a.accounts {
		if am != nil && am == active {
			return i
		}
	}
	return 0
}

// GetAccounts is the Wails binding behind the account switcher UI.
func (a *App) GetAccounts() []AccountInfo {
	out := make([]AccountInfo, 0, len(a.accounts))
	for i, am := range a.accounts {
		info := AccountInfo{Slot: i, Active: i == a.activeSlot()}
		if am != nil {
			st := am.Status()
			info.Authenticated = st.Authenticated
			info.Email = st.Email
			info.Name = st.Name
		}
		out = append(out, info)
	}
	return out
}

// SetActiveAccount repoints a.auth at the chosen slot and persists the
// choice. Wails binding + tray click handler target. Choosing a signed-out
// slot is allowed — the UI then shows the sign-in screen for it, which is
// exactly the flow for adding the second account.
func (a *App) SetActiveAccount(slot int) error {
	am := a.account(slot)
	if am == nil {
		return fmt.Errorf("accounts: no slot %d", slot)
	}
	a.setActiveAuth(am)
	a.settingsMu.Lock()
	a.settings.ActiveAccount = slot
	snapshot := a.settings
	a.settingsMu.Unlock()
	if err := saveSettings(snapshot); err != nil {
		logError("accounts: persist active slot: %v", err)
	}
	logInfo("accounts: active slot -> %d", slot)
	// Tray state follows the slot (review 2026-08-28: it used to keep
	// whatever the previous slot left — a red "sign in required" icon over a
	// perfectly signed-in account, or idle over an empty one).
	if am.Status().Authenticated {
		a.SetTrayIdle("watching for emails")
	} else {
		a.SetTrayError("sign in required")
	}
	a.emitAuthChanged()
	a.signalTrayRefresh()
	// Identity for a slot that was only token-loaded arrives asynchronously
	// and re-emits — same shape as bootstrapAuth's userinfo fetch.
	a.hydrateAccount(am)
	return nil
}

// hydrateRetryDelays is the wait before each of the first hydrateAccount
// attempts: one immediately, then backing off for a network that is not up
// yet (logon, sleep/resume, a stale resolver). After the list runs out the
// loop keeps going every hydrateRetryEvery until it succeeds, the slot signs
// out, or the app quits. ARRICKS-35 first stopped after ~13 minutes, which
// is shorter than the Windows DNS negative-cache TTL (15 minutes by
// default) that the fleet's "no such host" problem runs into, so a bad
// logon could still leave the accounts nameless until a relaunch
// (ARRICKS-37). Vars so tests can shorten them.
var (
	hydrateRetryDelays = []time.Duration{0, 10 * time.Second, 30 * time.Second, 2 * time.Minute}
	hydrateRetryEvery  = 5 * time.Minute
)

// hydrateDelay is the wait before attempt n (0-based).
func hydrateDelay(n int) time.Duration {
	if n < len(hydrateRetryDelays) {
		return hydrateRetryDelays[n]
	}
	return hydrateRetryEvery
}

// hydrateAllAccounts asks every slot for its identity. Each call is a no-op
// for a slot that is signed out, already named, or already retrying, so it
// is cheap to call whenever the user looks at the app (window shown).
func (a *App) hydrateAllAccounts() {
	for _, am := range a.accounts {
		a.hydrateAccount(am)
	}
}

// hydrateAccount fetches userinfo for a manager that has tokens but no
// email yet — the inactive slot after startup, a slot just activated, or a
// sign-in whose own userinfo call failed — and re-emits so the tray rows,
// header and switcher show the address. Refreshes an expired access token
// first and retries on failure (ARRICKS-35; see hydrateIdentityLocked).
// No-op when there is nothing to fetch, the identity is already known, or a
// loop for this manager is already running.
// Async: never blocks the caller (tray goroutine, Wails binding, startup).
func (a *App) hydrateAccount(am *AuthManager) {
	if am == nil {
		return
	}
	st := am.Status()
	if !st.Authenticated || st.Email != "" {
		return
	}
	if !am.hydrating.CompareAndSwap(false, true) {
		// A loop is already running: cut its current wait short.
		select {
		case am.hydrateKickCh() <- struct{}{}:
		default:
		}
		return
	}
	kick := am.hydrateKickCh()
	ctx := a.shutdownCtx
	if ctx == nil {
		ctx = a.ctx
	}
	if ctx == nil {
		ctx = context.Background()
	}
	go func() {
		defer am.hydrating.Store(false)
		for attempt := 0; ; attempt++ {
			if delay := hydrateDelay(attempt); delay > 0 {
				timer := time.NewTimer(delay)
				select {
				case <-ctx.Done():
					timer.Stop()
					return
				case <-timer.C:
				case <-kick:
					timer.Stop()
				}
			}
			am.refresh.Lock()
			if am.tokens == nil || am.email != "" {
				// Signed out, or someone else (a sign-in) filled it in.
				am.refresh.Unlock()
				return
			}
			err := am.hydrateIdentityLocked(ctx)
			am.refresh.Unlock()
			if err == nil {
				a.emitAuthChanged()
				a.signalTrayRefresh()
				return
			}
			if errors.Is(err, ErrInvalidGrant) {
				// Revoked or expired grant: the tokens are cleared, so the
				// slot now honestly reads "not signed in".
				logInfo("accounts: identity fetch found the sign-in expired")
				if am == a.activeAuth() {
					a.SetTrayError("sign-in expired")
				}
				a.emitAuthChanged()
				a.signalTrayRefresh()
				return
			}
			logError("accounts: identity fetch attempt %d failed: %v", attempt+1, err)
		}
	}()
}

// SignInAccount runs the OAuth flow for a specific slot (Wails binding for
// "Add second account"). Signing in does NOT switch the active slot — the
// user adds the account, then chooses when to draft to it.
func (a *App) SignInAccount(slot int) error {
	am := a.account(slot)
	if am == nil {
		return fmt.Errorf("accounts: no slot %d", slot)
	}
	return a.signInManager(am, slot)
}

// signInManager is the one sign-in body, shared by SignIn (active manager)
// and SignInAccount (by slot).
func (a *App) signInManager(am *AuthManager, slot int) error {
	am.refresh.Lock()
	defer am.refresh.Unlock()
	if err := am.signInLocked(a.ctx); err != nil {
		logError("oauth sign-in (slot %d) failed: %v", slot, err)
		healDNSAfterFailure(err) // ARRICKS-31: token exchange hits oauth2.googleapis.com
		return err
	}
	if am == a.activeAuth() {
		a.SetTrayIdle("watching for emails")
	}
	a.emitAuthChanged()
	a.signalTrayRefresh()
	// ARRICKS-35: signInLocked's own userinfo call is single-shot; if it
	// failed, keep trying so the new account gets its name without a relaunch.
	a.hydrateAccount(am)
	return nil
}

// SignOutAccount signs one slot out (revoke + clear), leaving the other
// untouched. Mirrors SignOut's ordering; also drops that slot's signature
// cache (ARRICKS-24/29 state is per-account).
func (a *App) SignOutAccount(slot int) error {
	am := a.account(slot)
	if am == nil {
		return fmt.Errorf("accounts: no slot %d", slot)
	}
	return a.signOutManager(am, slot)
}

// signOutManager is the one sign-out body, shared by SignOut (active
// manager) and SignOutAccount (by slot). slot only selects which signature
// cache to reset.
func (a *App) signOutManager(am *AuthManager, slot int) error {
	am.refresh.Lock()
	// ARRICKS-40: sign-out forgets the tokens on THIS machine only. It must
	// not call Google's revoke endpoint: revoking any one refresh token
	// withdraws the whole grant for this account + OAuth client, so every
	// other PC (and the other account slot) signed in to the same mailbox
	// gets invalid_grant on its next refresh and reads "sign-in expired".
	// Location mailboxes are shared across PCs, and ARRICKS-29 tells users
	// to sign out and back in, so a local sign-out was silently signing out
	// the fleet. To cut off a lost machine, remove DraftHorse's access for
	// that user in the Workspace Admin console instead.
	am.tokens = nil
	am.email = ""
	am.name = ""
	a.resetSignatureCacheSlot(slot)
	_ = am.keyring.Delete(keyringService, am.keyringUserName())
	am.refresh.Unlock()

	if am == a.activeAuth() {
		a.SetTrayError("signed out")
	}
	a.emitAuthChanged()
	a.signalTrayRefresh()
	logInfo("oauth: sign-out complete (slot %d)", slot)
	return nil
}

// logSafeOAuthDescription bounds Google's error_description before it is
// logged: control characters dropped, capped at 120 bytes, "none" if empty.
func logSafeOAuthDescription(d string) string {
	d = strings.Map(func(r rune) rune {
		if r < 0x20 || r == 0x7f {
			return -1
		}
		return r
	}, d)
	if len(d) > 120 {
		d = d[:120]
	}
	if d == "" {
		return "none"
	}
	return d
}
