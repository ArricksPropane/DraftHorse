package main

import (
	"context"
	"sync/atomic"
	"testing"
	"time"
)

// ARRICKS-36: an external WM_CLOSE to the tray window (the installer's
// graceful taskkill) must turn into a real quit, with a forced exit as the
// backstop; our own shutdown must not re-enter the quit path.

func stubQuitSeams(t *testing.T) (quits, exits *atomic.Int32) {
	t.Helper()
	quits, exits = new(atomic.Int32), new(atomic.Int32)
	oldQuit, oldExit, oldAfter := wailsQuit, exitProcess, trayExitForceAfter
	wailsQuit = func(context.Context) { quits.Add(1) }
	exitProcess = func(int) { exits.Add(1) }
	trayExitForceAfter = 20 * time.Millisecond
	t.Cleanup(func() { wailsQuit, exitProcess, trayExitForceAfter = oldQuit, oldExit, oldAfter })
	return quits, exits
}

func waitFor(t *testing.T, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(2 * time.Second)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatal("condition not met within 2s")
		}
		time.Sleep(5 * time.Millisecond)
	}
}

func TestOnTrayExitExternalCloseQuits(t *testing.T) {
	quits, exits := stubQuitSeams(t)
	a := &App{}
	a.onTrayExit()
	waitFor(t, func() bool { return quits.Load() == 1 && exits.Load() == 1 })
	if !a.intentionalQuit.Load() {
		t.Error("intentionalQuit not set; beforeClose would hide the window instead of quitting")
	}
}

func TestOnTrayExitDuringOwnShutdownIsNoop(t *testing.T) {
	quits, exits := stubQuitSeams(t)
	for name, a := range map[string]*App{
		"shutdown":  func() *App { a := &App{}; a.shuttingDown.Store(true); return a }(),
		"tray quit": func() *App { a := &App{}; a.intentionalQuit.Store(true); return a }(),
	} {
		a.onTrayExit()
		time.Sleep(60 * time.Millisecond)
		if quits.Load() != 0 || exits.Load() != 0 {
			t.Fatalf("%s: onTrayExit re-entered quit (quits=%d exits=%d)", name, quits.Load(), exits.Load())
		}
	}
}

func TestShutdownMarksShuttingDown(t *testing.T) {
	a := &App{}
	a.shutdown(context.Background())
	if !a.shuttingDown.Load() {
		t.Error("shutdown() must set shuttingDown before trayEnd fires onTrayExit")
	}
}

// ARRICKS-39: the tray Quit menu shares the external-close backstop — a
// quit that Wails never finishes still ends the process.
func TestQuitWithBackstopForcesExit(t *testing.T) {
	quits, exits := stubQuitSeams(t)
	a := &App{}
	go a.quitWithBackstop("tray menu")
	waitFor(t, func() bool { return quits.Load() == 1 && exits.Load() == 1 })
	if !a.intentionalQuit.Load() {
		t.Error("intentionalQuit not set; beforeClose would hide the window instead of quitting")
	}
}

// systraySend mirrors fyne.io/systray's systrayMenuItemSelected: a
// non-blocking send that drops the click if nobody is receiving.
func systraySend(ch chan struct{}) bool {
	select {
	case ch <- struct{}{}:
		return true
	default:
		return false
	}
}

// ARRICKS-39: a click that arrives while the menu loop is busy must not be
// dropped. Without latchClicks, systraySend on the bare unbuffered channel
// fails whenever the loop is not parked on it.
func TestLatchClicksKeepsClickWhileConsumerBusy(t *testing.T) {
	src := make(chan struct{}) // unbuffered, exactly like MenuItem.ClickedCh
	out := latchClicks(src)

	// The consumer (menu loop) is "busy": nobody reads out yet.
	delivered := false
	deadline := time.Now().Add(2 * time.Second)
	for !delivered && time.Now().Before(deadline) {
		// The forwarder may need a moment to park on src after start.
		delivered = systraySend(src)
		if !delivered {
			time.Sleep(time.Millisecond)
		}
	}
	if !delivered {
		t.Fatal("forwarder never parked on the click channel")
	}

	// The forwarder parks again at once, so a second click during the same
	// busy stretch is accepted too rather than dropped.
	waitFor(t, func() bool { return systraySend(src) })

	select {
	case <-out:
	case <-time.After(2 * time.Second):
		t.Fatal("click accepted from systray was not delivered to the menu loop")
	}
}
