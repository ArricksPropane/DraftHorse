//go:build windows

package main

import (
	"os"
	"path/filepath"
	"testing"
)

func TestRemoveLegacyBrowserProfiles(t *testing.T) {
	root := t.TempDir()
	base := filepath.Join(root, "DraftHorse")
	for _, name := range []string{"browser-profile", "browser-profile-2"} {
		if err := os.MkdirAll(filepath.Join(base, name, "Default"), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(base, name, "Default", "Cookies"), []byte("x"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	// The queue lives beside the profiles and must never be touched.
	if err := os.MkdirAll(filepath.Join(base, "queue"), 0o700); err != nil {
		t.Fatal(err)
	}

	notes := removeLegacyBrowserProfiles(root)
	if len(notes) != 2 {
		t.Errorf("notes = %v, want one per removed profile", notes)
	}
	for _, name := range []string{"browser-profile", "browser-profile-2"} {
		if _, err := os.Stat(filepath.Join(base, name)); !os.IsNotExist(err) {
			t.Errorf("%s should be gone, stat err = %v", name, err)
		}
	}
	if _, err := os.Stat(filepath.Join(base, "queue")); err != nil {
		t.Errorf("queue dir must survive: %v", err)
	}

	// Second run is a silent no-op.
	if notes := removeLegacyBrowserProfiles(root); notes != nil {
		t.Errorf("second run should be silent, got %v", notes)
	}
	if notes := removeLegacyBrowserProfiles(""); notes != nil {
		t.Errorf("empty LOCALAPPDATA should be a no-op, got %v", notes)
	}
}
