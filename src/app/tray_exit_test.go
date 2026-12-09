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
