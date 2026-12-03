package main

import (
	"context"
	"fmt"
	"net/url"
	"time"

	"github.com/pkg/browser"
)

// ARRICKS-08 (reworked by ARRICKS-27): surface a just-created draft in the
// browser.
//
// The scan-to-email flow ends with the user finishing the draft in Gmail —
// adding the recipient, checking the scan, pressing Send. Without this, the
// draft lands silently in mail.google.com's Drafts folder and the user has
// to go find it. With it, Gmail's Drafts list is on screen moments after
// the draft exists, new draft on top (see draftsListURL for why the list
// view rather than the ?compose= overlay).
//
// D-04 invariant (same as the update-download path): a failed browser open
// is logged and swallowed — the draft already exists, so failing to surface
// it must never fail the queue flow.

// openDraftURL is the browser-launch seam; tests swap it to capture the URL
// instead of opening a real browser. Production points at browser.OpenURL,
// which resolves the OS default browser.
var openDraftURL = browser.OpenURL

// draftsListURL builds the link opened after a draft is created: Gmail's
// DRAFTS LIST view, not the compose overlay.
//
// ARRICKS-27: the ?compose=<id> overlay hydrates API-created drafts
// without their attachment chip until manually reopened, and neither an
// 8s pre-open delay (ARRICKS-23), a post-create full read (ARRICKS-25),
// nor media-upload creation (ARRICKS-26) made the overlay render it —
// it is pure web-client behavior we cannot reach. The Drafts list is a
// fresh server fetch and always accurate: the new draft sits at the top,
// one click opens it complete (chip, signature, everything). One extra
// click beats a draft that looks broken.
//
// ARRICKS-18: when the account email is known, the link is wrapped in
// accounts.google.com/AccountChooser — an existing session passes straight
// through; a missing one gets Google's sign-in prefilled with the right
// address, and `continue` then lands on the Drafts list.
//
// ARRICKS-22: the continue target NEVER uses Gmail's /mail/u/<email>/
// email-in-path form — validation proved it serves the dead "Temporary
// Error (404) / 6446" page on this tenant even WITH a live session for that
// exact account. It uses ?authuser=<email> instead: Google's
// account-selection hint, which on a mismatch falls back to the default
// session instead of hard-404ing (the AccountChooser hop upstream has
// already steered the right account where possible). With no known email
// the link is a plain /mail/u/0/.
//
// ARRICKS-31 removed the ARRICKS-21 dedicated browser profile, and with it
// the /u/0-inside-AccountChooser variant that relied on a profile holding
// exactly one Google session. Drafts always open in the default browser.
func draftsListURL(accountEmail string) string {
	if accountEmail == "" {
		return "https://mail.google.com/mail/u/0/#drafts"
	}
	target := "https://mail.google.com/mail/?authuser=" + url.QueryEscape(accountEmail) + "#drafts"
	v := url.Values{
		"Email":    {accountEmail},
		"continue": {target},
	}
	return "https://accounts.google.com/AccountChooser?" + v.Encode()
}

// isOpenDraftInBrowserEnabled reads the ARRICKS-08 toggle under the
// settings RLock (mirrors isUpdateChecksEnabled).
func (a *App) isOpenDraftInBrowserEnabled() bool {
	a.settingsMu.RLock()
	defer a.settingsMu.RUnlock()
	return a.settings.OpenDraftInBrowser
}

// openDraftInBrowser opens Gmail's Drafts list after a draft is created
// (ARRICKS-27 — see draftsListURL for why the list, not the compose
// overlay), if the toggle is on. Safe from any goroutine: settings are
// read under RLock, AuthManager.Status locks internally, and the browser
// launch is a fire-and-forget exec. Called from automode.draftOne and
// CreateDraftForID after MarkProcessed succeeds. messageID gates the open
// (no confirmed draft, no browser) but no longer appears in the URL.
func (a *App) openDraftInBrowser(messageID string) {
	if !a.isOpenDraftInBrowserEnabled() {
		return
	}
	if messageID == "" {
		// Draft was created but the response carried no message id —
		// creation is unconfirmed; don't open. Log id-free per the
		// privacy contract.
		logError("draftlink: draft response missing message id; skipping browser open")
		return
	}
	email := ""
	if am := a.activeAuth(); am != nil {
		email = am.Status().Email
	}
	// Everything the launch needs is captured HERE, before the goroutine —
	// the async hop must not read App state later (races with settings
	// writes and shutdown).
	link := draftsListURL(email)
	delay := a.draftOpenDelay()
	ctx := a.shutdownCtx
	if ctx == nil {
		ctx = context.Background()
	}

	// ARRICKS-23: wait before opening so the Drafts list is guaranteed to
	// include the new draft when the page loads. The delay runs async so a
	// backlog drain is never slowed by it.
	go func() {
		if delay > 0 {
			select {
			case <-time.After(delay):
			case <-ctx.Done():
				return
			}
		}
		if err := openDraftURL(link); err != nil {
			// D-04: log + swallow. The draft exists; the user can still
			// reach it via mail.google.com.
			logError("draftlink: browser open failed: %v", err)
		}
	}()
}

// draftOpenDelay reads the ARRICKS-23 delay under the settings RLock.
func (a *App) draftOpenDelay() time.Duration {
	a.settingsMu.RLock()
	defer a.settingsMu.RUnlock()
	return time.Duration(a.settings.DraftOpenDelayMs) * time.Millisecond
}

// setOpenDraftInBrowser flips the toggle and persists through the
// single-writer settings path (mirrors setUpdateChecksEnabled, minus the
// update-state sync it doesn't need). Signals tray refresh so the checkbox
// re-renders.
func (a *App) setOpenDraftInBrowser(enabled bool) error {
	a.settingsMu.Lock()
	a.settings.OpenDraftInBrowser = enabled
	s := a.settings
	a.settingsMu.Unlock()
	if err := saveSettings(s); err != nil {
		return fmt.Errorf("settings: persist open-draft-in-browser: %w", err)
	}
	a.signalTrayRefresh()
	return nil
}

// SetOpenDraftInBrowser is the Wails binding form of setOpenDraftInBrowser.
// GetSettings already surfaces the field, so a future settings panel needs
// no extra read binding.
func (a *App) SetOpenDraftInBrowser(enabled bool) error {
	return a.setOpenDraftInBrowser(enabled)
}
