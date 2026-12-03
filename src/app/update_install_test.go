package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// ARRICKS-33 — decision logic of the one-click installer. The OS pieces
// (share-locked handle, WinVerifyTrust, UAC launch) are seams here; the
// tests pin the order of checks and that every failure refuses to launch.

const testPin = "AABBCCDDEEFF00112233445566778899AABBCCDD"

type memLocked struct{ *bytes.Reader }

func (memLocked) Close() error { return nil }

type fixture struct {
	exe       []byte
	sums      string
	signer    string
	sigErr    error
	launchErr error
	launched  []string
	srv       *httptest.Server
}

func newFixture(t *testing.T) *fixture {
	t.Helper()
	f := &fixture{exe: []byte("MZ fake signed installer"), signer: testPin}
	sum := sha256.Sum256(f.exe)
	f.sums = hex.EncodeToString(sum[:]) + "  DraftHorse-setup.exe\n" +
		strings.Repeat("0", 64) + "  DraftHorse.exe\n"
	f.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch filepath.Base(r.URL.Path) {
		case installerAssetName:
			w.Write(f.exe)
		case sumsAssetName:
			w.Write([]byte(f.sums))
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(f.srv.Close)
	return f
}

func (f *fixture) installer(t *testing.T) *updateInstaller {
	return &updateInstaller{
		client:     f.srv.Client(),
		stagingDir: filepath.Join(t.TempDir(), "updates"),
		pin:        testPin,
		urlFor: func(version, asset string) (string, error) {
			if _, err := releaseAssetURL(version, asset); err != nil {
				return "", err
			}
			return f.srv.URL + "/v" + version + "/" + asset, nil
		},
		openLocked: func(path string) (lockedFile, error) {
			b, err := os.ReadFile(path)
			if err != nil {
				return nil, err
			}
			return memLocked{bytes.NewReader(b)}, nil
		},
		verifySignature: func(string, lockedFile) (string, error) { return f.signer, f.sigErr },
		launch: func(path string) error {
			f.launched = append(f.launched, path)
			return f.launchErr
		},
	}
}

func TestInstall_HappyPathLaunchesVerifiedInstaller(t *testing.T) {
	f := newFixture(t)
	u := f.installer(t)
	if err := u.Install(context.Background(), "4.1.0"); err != nil {
		t.Fatalf("Install: %v", err)
	}
	if len(f.launched) != 1 || filepath.Base(f.launched[0]) != installerAssetName {
		t.Fatalf("launched = %v, want one DraftHorse-setup.exe", f.launched)
	}
}

func TestInstall_RefusesWithoutPin(t *testing.T) {
	f := newFixture(t)
	u := f.installer(t)
	u.pin = ""
	if err := u.Install(context.Background(), "4.1.0"); !errors.Is(err, errInstallNotConfigured) {
		t.Fatalf("err = %v, want errInstallNotConfigured", err)
	}
	if len(f.launched) != 0 {
		t.Fatal("launched without a pin")
	}
}

func TestInstall_RefusesOnFailures(t *testing.T) {
	cases := []struct {
		name  string
		setup func(f *fixture)
		want  string
	}{
		{"hash mismatch", func(f *fixture) { f.exe = []byte("tampered") }, "hash does not match"},
		{"no sums entry", func(f *fixture) { f.sums = strings.Repeat("a", 64) + "  other.exe\n" }, "no entry"},
		{"unsigned", func(f *fixture) { f.sigErr = errors.New("not signed") }, "signature rejected"},
		{"wrong signer", func(f *fixture) { f.signer = strings.Repeat("1", 40) }, "unexpected certificate"},
		{"uac cancelled", func(f *fixture) { f.launchErr = errUACCancelled }, "cancelled"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			f := newFixture(t)
			tc.setup(f)
			err := f.installer(t).Install(context.Background(), "4.1.0")
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("err = %v, want containing %q", err, tc.want)
			}
			if tc.name != "uac cancelled" && len(f.launched) != 0 {
				t.Fatalf("launched despite %s", tc.name)
			}
		})
	}
}

func TestInstall_RefusesHostileVersion(t *testing.T) {
	f := newFixture(t)
	for _, v := range []string{"", "../../evil", "4.1.0/../../x", "4.1.0?x=1", "latest", "4.1.0-a/b"} {
		if err := f.installer(t).Install(context.Background(), v); err == nil {
			t.Errorf("version %q accepted", v)
		}
	}
	if len(f.launched) != 0 {
		t.Fatal("launched for a hostile version")
	}
}

func TestInstall_RejectsOversizedDownload(t *testing.T) {
	f := newFixture(t)
	big := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Length", fmt.Sprint(maxSumsBytes+1))
		w.Write(make([]byte, maxSumsBytes+1))
	}))
	defer big.Close()
	u := f.installer(t)
	u.client = big.Client()
	u.urlFor = func(v, a string) (string, error) { return big.URL + "/" + a, nil }
	if err := u.Install(context.Background(), "4.1.0"); err == nil || !strings.Contains(err.Error(), "limit") {
		t.Fatalf("err = %v, want size-limit error", err)
	}
}

func TestReleaseAssetURL(t *testing.T) {
	got, err := releaseAssetURL("v4.1.0", installerAssetName)
	if err != nil {
		t.Fatal(err)
	}
	want := "https://github.com/" + gitHubOwner + "/" + gitHubRepo + "/releases/download/v4.1.0/DraftHorse-setup.exe"
	if got != want {
		t.Fatalf("got %s want %s", got, want)
	}
	if _, err := releaseAssetURL("4.0.0-arricks.7", sumsAssetName); err != nil {
		t.Fatalf("pre-release style version rejected: %v", err)
	}
}

func TestParseSHA256Sums(t *testing.T) {
	a := strings.Repeat("ab", 32)
	m := parseSHA256Sums(a + "  DraftHorse-setup.exe\r\n" + strings.ToUpper(a) + " *DraftHorse.exe\njunk line\n" + "xyz  bad.exe\n")
	if m["DraftHorse-setup.exe"] != a || m["DraftHorse.exe"] != a {
		t.Fatalf("parsed %v", m)
	}
	if _, ok := m["bad.exe"]; ok {
		t.Fatal("accepted a non-hex sum")
	}
}

func TestNormalizeThumbprint(t *testing.T) {
	if got := normalizeThumbprint("‎aa bb:cc dd"); got != "AABBCCDD" {
		t.Fatalf("got %q", got)
	}
}
