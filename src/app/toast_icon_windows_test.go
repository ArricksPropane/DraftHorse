//go:build windows

package main

import (
	"os"
	"path/filepath"
	"testing"
)

// ARRICKS-39: toasts use the PNG when it is installed, the .ico otherwise.
func TestToastIconPathPrefersPNG(t *testing.T) {
	dir := t.TempDir()
	exe := filepath.Join(dir, "DraftHorse.exe")

	if got, want := toastIconPath(exe), filepath.Join(dir, "DraftHorse.ico"); got != want {
		t.Fatalf("without PNG: got %q, want %q", got, want)
	}

	png := filepath.Join(dir, "DraftHorse.png")
	if err := os.WriteFile(png, []byte("png"), 0o644); err != nil {
		t.Fatal(err)
	}
	if got := toastIconPath(exe); got != png {
		t.Fatalf("with PNG: got %q, want %q", got, png)
	}
}
