package main

import (
	_ "embed"
	"fmt"
	"runtime"
	"time"

	"fyne.io/systray"
	wruntime "github.com/wailsapp/wails/v2/pkg/runtime"
)

//go:embed assets/tray/tray-idle.ico
var trayIdleIcon []byte

//go:embed assets/tray/tray-error.ico
var trayErrorIcon []byte

//go:embed assets/tray/tray-has-queue.ico
var trayHasQueueIcon []byte

//go:embed assets/tray/tray-update.ico
var trayUpdateIcon []byte

// trayState captures every input that determines tray icon + tooltip. A pure
// helper (computeTrayVisual) maps this to visuals; callers ONLY mutate state
// and signal the tray goroutine — they never touch systray.* directly.
//
// Design: D-16 tray icon priority + D-17 tooltip format + T-9-10 Win32 HWND
// affinity (systray.* must run on the tray goroutine that called systray.Run).
//
// Phase 11: UpdateAvailable is an explicit tray visual signal — when true and
// no higher-priority state wins (error > has-queue > update > idle), the tray
// surfaces a distinct icon variant AND appends an "Update available" marker
// to the tooltip so the transition is concretely testable.
type trayState struct {
	Mode            string // "manual" | "auto-draft"
	Paused          bool
	SignedIn        bool
	ErrorMsg        string // non-empty → error state overrides everything (D-16)
	Count           int
	UpdateAvailable bool // Phase 11 — notify-only update signal (REL-04)
}

// computeTrayVisual is a pure function — testable without a live systray.
//
// Icon priority (highest first, D-16 + Phase 11):
//   error > has-queue > update-available > idle
//
// Tooltip (D-17 + Phase 11):
//   "DraftHorse — {segment} — N pending"
//   • error path overrides to "DraftHorse — <msg>"
//   • when UpdateAvailable (and no error), " • Update available" is appended
//     so the tray transition is observable even when the icon variant
//     cannot be visually distinguished from has-queue.
//
// Segment priority (highest first): error > paused > signed-out > mode.
func computeTrayVisual(s trayState) (icon []byte, tooltip string) {
	if s.ErrorMsg != "" {
		return trayErrorIcon, "DraftHorse — " + s.ErrorMsg
	}
	// D-17 segment selection: paused > signed-out > mode.
	segment := "Manual"
	switch {
	case s.Paused:
		segment = "Paused"
	case !s.SignedIn:
		segment = "Signed out"
	case s.Mode == "auto-draft":
		segment = "Auto-draft"
	}
	tooltip = fmt.Sprintf("DraftHorse — %s — %d pending", segment, s.Count)
	if s.UpdateAvailable {
		tooltip += " • Update available"
	}
	// D-16 icon selection: has-queue only when signed in AND count > 0.
	// Paused/signed-out states remain on idle icon (tooltip carries the state).
	if s.Count > 0 && s.SignedIn && !s.Paused {
		return trayHasQueueIcon, tooltip
	}
	// Phase 11 — update-available lives below has-queue but above plain idle:
	// a stable "something requires attention" signal without overriding the
	// queue count view when work is pending.
	if s.UpdateAvailable {
		return trayUpdateIcon, tooltip
	}
	return trayIdleIcon, tooltip
}

// startTray launches the system tray on a dedicated OS thread.
//
// CRITICAL (Plan 03 fix `e8b95da`): fyne.io/systray creates its hidden tray window on the
// goroutine that calls Register/Run. The Win32 message pump for that window MUST run on the
// same OS thread (Win32 dispatches WM_RBUTTONUP / WM_LBUTTONUP to the thread that owns the
// window's message queue). Using `RunWithExternalLoop` here was wrong: its `start()` spawns
// a fresh goroutine that pumps messages from a *different* OS thread, so right-click never
// reached `wt.wndProc`, and no menu appeared.
//
// Fix: spawn one dedicated goroutine, LockOSThread, and call `systray.Run` (which does
// Register + nativeLoop on the same locked thread). `Run` blocks until `systray.Quit()`,
// so it lives on its own goroutine for the lifetime of the app.
func (a *App) startTray() {
	a.trayEnd = func() { systray.Quit() }
	go func() {
		runtime.LockOSThread()
		// systray.Run blocks here, pumping messages on this locked thread.
		systray.Run(a.onTrayReady, a.onTrayExit)
	}()
}

// trayExitForceAfter bounds how long a tray-initiated quit may take before
// the process is terminated outright. runBoundedDrain already caps the
// watcher drain at 2s; this is the backstop for a Wails quit that never
// completes. Variable so tests can shrink it.
var trayExitForceAfter = 5 * time.Second

// onTrayExit runs (on the tray goroutine) whenever systray's hidden window is
// destroyed. Our own shutdown triggers it via trayEnd → systray.Quit, but so
// does any WM_CLOSE sent to that window from outside — notably the
// installer's graceful `taskkill /IM DraftHorse.exe` (EnsureAppNotRunning),
// which posts WM_CLOSE to every top-level window of the process.
//
// ARRICKS-36: before this, the empty onExit meant an external WM_CLOSE
// removed the tray icon while the Wails window — which received its own
// WM_CLOSE and hid itself as if the X button had been clicked — kept the
// process alive with no icon and no way to quit. The installer then timed
// out and aborted. A DraftHorse with no tray icon is unreachable, so an
// external tray close is treated as a real quit request.
func (a *App) onTrayExit() {
	if a.shuttingDown.Load() || a.intentionalQuit.Load() {
		// Our own quit path (tray Quit menu or Wails shutdown) — nothing to do.
		return
	}
	logInfo("tray window closed externally (installer or taskkill); quitting")
	// Off the tray goroutine: wruntime.Quit must not run inside systray's
	// window procedure, which is where this callback fires.
	go a.quitWithBackstop("external tray close")
}

// quitWithBackstop asks Wails to quit and, if the process is still alive
// after trayExitForceAfter, terminates it. Shared by the tray Quit menu and
// an external tray close (ARRICKS-39): a click on Quit is a promise to the
// person that DraftHorse goes away, so nothing in the shutdown path (a stuck
// drain, a WebView2 teardown that never returns) may keep it alive. The
// queue lives on disk, so a forced exit never loses a scan.
func (a *App) quitWithBackstop(reason string) {
	a.requestQuit()
	time.Sleep(trayExitForceAfter)
	logError("quit (%s) did not finish in %s; forcing exit", reason, trayExitForceAfter)
	exitProcess(0)
}

// latchClicks puts an always-ready receiver on a systray ClickedCh.
//
// ARRICKS-39: fyne.io/systray delivers a click with a NON-blocking send on an
// UNBUFFERED channel (systrayMenuItemSelected: select { case ch <- x: default: }).
// A click is silently dropped unless some goroutine is parked on that channel
// at that instant. The menu loop below is often busy elsewhere: its refresh
// branch calls AuthManager.Status(), which waits on am.refresh — held for
// the length of a token refresh, a userinfo fetch, or a whole browser sign-in.
// Every click during that window (Quit included) vanished, which is why the
// tray menu worked "sometimes". The forwarder goroutine here is always
// parked; it latches the click into a 1-slot buffer the loop drains when it
// gets back to its select. Repeated clicks while busy collapse to one.
func latchClicks(src <-chan struct{}) <-chan struct{} {
	out := make(chan struct{}, 1)
	go func() {
		for range src {
			select {
			case out <- struct{}{}:
			default:
			}
		}
	}()
	return out
}

func (a *App) onTrayReady() {
	// Initial visuals — start with signed-out idle state; refreshTrayVisual will
	// reconcile once startup settles (auth bootstrap, settings load, watcher start).
	icon, tip := computeTrayVisual(trayState{Mode: "manual", SignedIn: false, Count: 0})
	systray.SetIcon(icon)
	systray.SetTooltip(tip)

	// Left-click toggles window visibility (D-06).
	// fyne.io/systray v1.12.0 exposes SetOnTapped for left-click on Windows.
	systray.SetOnTapped(a.toggleWindow)

	mShow := systray.AddMenuItem("Show", "Open main window")
	// Pause watching (D-14): suppresses toasts + halts automode; watcher keeps running.
	// Session-only (D-15): label resets on restart. Placed between Show and Quit.
	mPause := systray.AddMenuItem("Pause watching", "Silences toasts and auto-draft; queue still collecting")
	// ARRICKS-08: open-draft-in-browser toggle. Writes through App settings
	// (single persistence path, same as the update toggle below).
	mOpenDraft := systray.AddMenuItemCheckbox(
		"Open drafts in Gmail",
		"After a draft is created, open your Gmail drafts in the browser",
		a.isOpenDraftInBrowserEnabled(),
	)

	// V4 two-account rows — radio-style: exactly one is checked (the ACTIVE
	// account every scan drafts to). Titles carry the account emails and are
	// refreshed from the refresh branch below, same as the update rows.
	// Rows for signed-out slots read "(not signed in)" and clicking one
	// still activates it — the window then shows the sign-in screen, which
	// is exactly the add-second-account flow.
	mAccount0 := systray.AddMenuItemCheckbox("Draft to: …", "Scans create drafts in this account", true)
	mAccount1 := systray.AddMenuItemCheckbox("Draft to: (not signed in)", "Scans create drafts in this account", false)

	// ARRICKS-29: the signature-scope warning row. Hidden unless a fetch has
	// actually returned 403, so a healthy install never sees it. Same
	// Show/Hide pattern as mDownload below — the row is created once and
	// toggled from the refresh branch, never rebuilt (systray cannot remove
	// items, and rebuilding the menu would drop every ClickedCh subscriber).
	mSignatureScope := systray.AddMenuItem(
		"Signature missing — sign out and back in",
		"This PC's sign-in predates the signature permission. Signing out and back in once restores signatures on new drafts.",
	)
	mSignatureScope.Hide()

	// Phase 11 — update status rows + actions (D-05, D-06, D-07).
	// Placement: between Pause and Quit, with a separator above and below to
	// visually group "update" as a distinct section.
	systray.AddSeparator()
	mVersion := systray.AddMenuItem(formatUpdateCurrentVersionLabel(a.GetUpdateState()), "")
	mVersion.Disable()
	mLastChecked := systray.AddMenuItem(
		formatUpdateLastCheckedLabel(a.GetUpdateState(), time.Now().UTC()),
		"",
	)
	mLastChecked.Disable()
	// D-05: toggle lives in the tray context menu, writes through App settings.
	// ARRICKS-31: labelled "Automatically…" — as plain "Check for updates" it
	// sat directly above "Check for updates now" and read as a duplicate
	// button rather than an on/off setting.
	mToggleUpdates := systray.AddMenuItemCheckbox(
		"Automatically check for updates",
		"Background check every 24 hours and on startup",
		a.isUpdateChecksEnabled(),
	)
	// D-06: manual action bypasses the 24h cadence.
	mCheckNow := systray.AddMenuItem("Check for updates now", "Check GitHub for a newer release")
	// The update row only lights up when an update is available (REL-04).
	// ARRICKS-33: when this build pins the signing certificate it reads
	// "Install update" and, on a click, downloads + verifies the signed
	// installer and launches it through the UAC prompt (update_install.go —
	// only ever on a click, never in the background). Without a pin it is
	// the original "Download update" row that opens the release page.
	updateTitle, updateTip := trayUpdateActionLabel()
	mDownload := systray.AddMenuItem(updateTitle, updateTip)
	if !a.snapshotUpdateAvailable() {
		mDownload.Hide()
	}

	systray.AddSeparator()
	mQuit := systray.AddMenuItem("Quit", "Exit DraftHorse")

	logInfo("tray ready: menu items registered (Show, Pause watching, open-drafts toggle, account rows, signature warning, update status + toggle + check-now, Quit)")

	// ARRICKS-39: Quit gets its own goroutine, parked on nothing but this
	// channel, so no amount of work in the menu loop can make a Quit click
	// miss its receiver (see latchClicks). Plan 03 Bug B still applies:
	// requestQuit sets intentionalQuit=true so beforeClose lets Wails
	// terminate instead of routing back through hide-to-tray.
	go func() {
		<-mQuit.ClickedCh
		logInfo("quit requested via tray menu")
		a.quitWithBackstop("tray menu")
	}()

	showCh := latchClicks(mShow.ClickedCh)
	pauseCh := latchClicks(mPause.ClickedCh)
	openDraftCh := latchClicks(mOpenDraft.ClickedCh)
	account0Ch := latchClicks(mAccount0.ClickedCh)
	account1Ch := latchClicks(mAccount1.ClickedCh)
	signatureScopeCh := latchClicks(mSignatureScope.ClickedCh)
	toggleUpdatesCh := latchClicks(mToggleUpdates.ClickedCh)
	checkNowCh := latchClicks(mCheckNow.ClickedCh)
	downloadCh := latchClicks(mDownload.ClickedCh)

	go func() {
		for {
			select {
			case <-showCh:
				a.showWindow()
			case <-pauseCh:
				// Toggle pause state. Both paths emit pause-changed → signalTrayRefresh
				// → refresh loop updates tooltip. Label flip here is view-only (T-7).
				if a.isPaused() {
					a.ResumeWatching()
					mPause.SetTitle("Pause watching")
				} else {
					a.PauseWatching()
					mPause.SetTitle("Resume watching")
				}
			case <-openDraftCh:
				// ARRICKS-08 toggle. Same shape as the update toggle below:
				// persist through App settings, Checked() flip stays on this
				// goroutine (Win32 HWND affinity).
				next := !mOpenDraft.Checked()
				if err := a.setOpenDraftInBrowser(next); err != nil {
					logError("tray: setOpenDraftInBrowser(%v): %v", next, err)
					break
				}
				if next {
					mOpenDraft.Check()
				} else {
					mOpenDraft.Uncheck()
				}
			case <-account0Ch:
				if err := a.SetActiveAccount(0); err != nil {
					logError("tray: SetActiveAccount(0): %v", err)
				}
			case <-account1Ch:
				if err := a.SetActiveAccount(1); err != nil {
					logError("tray: SetActiveAccount(1): %v", err)
				}
			case <-signatureScopeCh:
				// ARRICKS-29: open the main window, where sign-out lives.
				// Deliberately NOT a one-click sign-out: revoking the token
				// from a tray row would strand a user mid-drain with no
				// warning, and the fix is only worth doing when they can
				// immediately sign back in.
				a.showWindow()
			case <-toggleUpdatesCh:
				// Flip the opt-out flag. setUpdateChecksEnabled writes through the
				// App settings path (D-05 — no second persistence path) and signals
				// tray refresh. The Checked() visual flip is view-only and must stay
				// on this goroutine.
				next := !mToggleUpdates.Checked()
				if err := a.setUpdateChecksEnabled(next); err != nil {
					logError("tray: setUpdateChecksEnabled(%v): %v", next, err)
					break
				}
				if next {
					mToggleUpdates.Check()
				} else {
					mToggleUpdates.Uncheck()
				}
			case <-checkNowCh:
				// D-06 manual action. Runs on this tray goroutine but the fetch
				// work itself is dispatched to a fresh goroutine so we never block
				// the systray message pump on a network call.
				go a.runTrayManualUpdateCheck(a.shutdownCtx)
			case <-downloadCh:
				// ARRICKS-33: install (click-only, UAC-elevated, pinned
				// signature) when configured; else open the release page.
				a.handleTrayUpdateAction()
			case <-a.trayRefreshCh:
				// Signal from app goroutine — refresh icon + tooltip on this
				// LockOSThread-ed goroutine (T-9-10: Win32 HWND affinity).
				a.refreshTrayVisual()
				// Refresh the update status rows in place so the menu reflects
				// the latest snapshot without rebuilding items. D-07 surface.
				snap := a.GetUpdateState()
				mVersion.SetTitle(formatUpdateCurrentVersionLabel(snap))
				mLastChecked.SetTitle(formatUpdateLastCheckedLabel(snap, time.Now().UTC()))
				if snap.Enabled {
					mToggleUpdates.Check()
				} else {
					mToggleUpdates.Uncheck()
				}
				// ARRICKS-08: keep the open-drafts checkbox in sync when the
				// toggle is flipped from a non-tray surface (Wails binding).
				if a.isOpenDraftInBrowserEnabled() {
					mOpenDraft.Check()
				} else {
					mOpenDraft.Uncheck()
				}
				if snap.UpdateAvailable {
					mDownload.Show()
				} else {
					mDownload.Hide()
				}
				// V4: account row titles + radio state track the roster.
				accounts := a.GetAccounts()
				for i, m := range []*systray.MenuItem{mAccount0, mAccount1} {
					m.SetTitle(trayAccountLabel(i, accounts))
					if i < len(accounts) && accounts[i].Active {
						m.Check()
					} else {
						m.Uncheck()
					}
				}
				// ARRICKS-29: surface (or clear) the signature-scope warning.
				// Clears on its own after a sign-out/in because
				// resetSignatureCache drops the flag.
				if a.signatureScopeMissing() {
					mSignatureScope.Show()
				} else {
					mSignatureScope.Hide()
				}
			case <-a.shutdownCtx.Done():
				return
			}
		}
	}()
}

// refreshTrayVisual reads current app state and updates systray icon + tooltip.
//
// MUST run only on the tray goroutine (triggered by trayRefreshCh receive in the
// onTrayReady goroutine loop). Any other caller violates LockOSThread / Win32
// HWND affinity — see T-9-10 in the plan threat model.
func (a *App) refreshTrayVisual() {
	state := trayState{
		Mode:            a.getMode(),
		Paused:          a.isPaused(),
		SignedIn:        a.activeAuth() != nil && a.activeAuth().Status().Authenticated,
		ErrorMsg:        a.getLastError(),
		Count:           0,
		UpdateAvailable: a.snapshotUpdateAvailable(),
	}
	if a.watcher != nil {
		state.Count = len(a.watcher.Snapshot())
	}
	icon, tip := computeTrayVisual(state)
	systray.SetIcon(icon)
	systray.SetTooltip(tip)
}

// toggleWindow shows the window if hidden, hides it if visible.
//
// Bug A fix: previously used wruntime.WindowIsNormal which returns true for any
// non-min/non-max/non-fullscreen state — INCLUDING when the window is hidden. So
// after WindowHide, IsNormal stayed true and a second left-click hid again instead
// of showing. We now track visibility in App.visible and consult that.
func (a *App) toggleWindow() {
	if a.isVisible() {
		a.hideWindow()
		return
	}
	a.showWindow()
}

func (a *App) showWindow() {
	wruntime.WindowShow(a.ctx)
	wruntime.WindowUnminimise(a.ctx)
	a.setVisible(true)
	// ARRICKS-37: opening the window is when a missing account name
	// matters, so ask again now instead of waiting for the next retry.
	a.hydrateAllAccounts()
	// Note: no WindowSetAlwaysOnTop — removed per REVIEWS LOW to avoid visual jarring.
	// WindowShow + WindowUnminimise is sufficient for raise-to-front on Windows.
}

func (a *App) hideWindow() {
	wruntime.WindowHide(a.ctx)
	a.setVisible(false)
}

// SetTrayError signals a fatal error that overrides other tray state (D-16 priority 1).
// Thread-safe — fans out via trayRefreshCh; actual systray update runs on the tray
// goroutine via refreshTrayVisual (T-9-10 HWND affinity fix).
//
// Replaces the old direct systray.SetIcon/SetTooltip calls (which violated the
// LockOSThread invariant when called from app goroutines).
func (a *App) SetTrayError(msg string) {
	a.setLastError(msg)
}

// SetTrayIdle clears the error state. Icon + tooltip revert to computed values
// based on mode/paused/signed-in/count. The `msg` argument is kept in the
// signature to avoid breaking existing call sites; it is intentionally unused —
// the tooltip is now fully computed by refreshTrayVisual via computeTrayVisual.
func (a *App) SetTrayIdle(_ string) {
	a.setLastError("")
}

// trayAccountLabel is the tray row title for account slot i. A slot that is
// signed in but whose email has not arrived yet reads "Account N", the same
// fallback the window's switcher uses. It used to read "(not signed in)",
// so the tray and the window disagreed about the same account (ARRICKS-35).
func trayAccountLabel(i int, accounts []AccountInfo) string {
	if i >= len(accounts) || !accounts[i].Authenticated {
		return "Draft to: (not signed in)"
	}
	if accounts[i].Email != "" {
		return "Draft to: " + accounts[i].Email
	}
	if accounts[i].Name != "" {
		return "Draft to: " + accounts[i].Name
	}
	return fmt.Sprintf("Draft to: Account %d", i+1)
}
