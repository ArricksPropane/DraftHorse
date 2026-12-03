//go:build windows

package main

// ARRICKS-31 — scrub the retired ARRICKS-21 browser profiles.
//
// Through 4.0.0-arricks.6, drafts could open in a dedicated Edge/Chrome
// profile under %LOCALAPPDATA%\DraftHorse (browser-profile for account 1,
// browser-profile-2 for account 2). The feature is gone, but those
// directories still hold a signed-in Google session for the location
// mailbox — session cookies nothing launches any more. Leaving them is
// pure exposure, so every startup removes them.
//
// Not gated by the V4 migration marker: that marker is already written on
// every deployed machine. A missing directory is one Stat; a removal that
// fails (Edge still has the profile open) is logged and retried on the next
// launch. Never fatal — cleanup must not stop the app from starting.
//
// The uninstaller removes the same two paths (go-mapi.nsi, step 7b), so a
// machine uninstalled before ever running this build is covered too.

import (
	"os"
	"path/filepath"
)

// legacyBrowserProfileNames are the ARRICKS-21 profile directory names, by
// slot. Literal on purpose: they must match what older builds created, not
// whatever a current naming helper would produce.
var legacyBrowserProfileNames = []string{"browser-profile", "browser-profile-2"}

// removeLegacyBrowserProfiles deletes the retired profiles under
// localAppData\DraftHorse and returns id-free log notes.
func removeLegacyBrowserProfiles(localAppData string) []string {
	if localAppData == "" {
		return nil
	}
	var notes []string
	for _, name := range legacyBrowserProfileNames {
		dir := filepath.Join(localAppData, "DraftHorse", name)
		if _, err := os.Lstat(dir); err != nil {
			continue // absent: the common case once this has run once
		}
		if err := os.RemoveAll(dir); err != nil {
			notes = append(notes, "retired browser profile "+name+" not fully removed (will retry next launch): "+err.Error())
			continue
		}
		notes = append(notes, "removed retired browser profile "+name)
	}
	return notes
}
