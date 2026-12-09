package main

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"time"
)

// ARRICKS-33 — one-click update ("Install update").
//
// What this is NOT: the upstream silent auto-updater removed by house rule 1.
// That updater ran unattended as SYSTEM from a Scheduled Task and trusted a
// SHA-256 manifest served from the same place as the binaries, so anyone who
// could tamper with a release could swap both. This path differs on every
// axis that mattered:
//
//   - Runs only when a person clicks "Install update" — never on a timer,
//     never at startup, never from the background update check.
//   - Runs as the logged-on user. Elevation comes from a normal Windows UAC
//     prompt the person approves (ShellExecute "runas"); nothing persistent
//     is registered — no Scheduled Task, no service.
//   - Trust comes from the Authenticode signature, PINNED to the Arrick's
//     Propane certificate thumbprint below. That key lives only on the admin
//     machine (scripts/signing/sign-release.ps1) and never enters GitHub, so
//     a compromised release, repo, or CI run cannot produce an installer this
//     code will run. SHA256SUMS.txt is still checked, but only as a
//     corruption check — it comes from the same origin and proves nothing on
//     its own.
//   - Fails closed: an unsigned release (CI's assets before sign-release.ps1
//     replaces them), a signature by any other certificate, a hash mismatch,
//     or an empty pin all refuse to launch anything.
//
// Channel: follows the same releases the banner does — full (non-pre-release)
// releases only (gitHubReleaseFetcher skips drafts and pre-releases). Mark a
// release as a full release when it is ready for the whole fleet.

// updateSignerThumbprint is the SHA-1 thumbprint (hex, as Windows shows it)
// of the Arrick's Propane code-signing certificate. EMPTY DISABLES the
// Install-update button entirely — the app falls back to the old "open the
// release page" behaviour. Filled 2026-12-09 from the cert Dave created with
// new-signing-cert.sh (CN=Arrick's Propane). Derived from the
// public DraftHorse-signing.cer
// — it is public information, not a secret:
//
//	Windows: (Get-PfxCertificate .\DraftHorse-signing.cer).Thumbprint
//	macOS:   openssl x509 -inform DER -in DraftHorse-signing.cer -noout -fingerprint -sha1
//	         (or the value scripts/signing/new-signing-cert.sh prints)
//
// Paste ONLY the hex digits (colons are fine). Do not paste openssl's
// "SHA1 Fingerprint=" prefix: its A, F and 1 are hex characters and would
// survive normalizeThumbprint, silently corrupting the pin. If the certificate is ever rotated, ship one
// release signed with the OLD key whose pin is the NEW thumbprint, or the
// fleet will refuse every later release (fail closed, by design).
const updateSignerThumbprint = "DE30C19262BDC5B3A192AC774507035A1434AB64"

const (
	// installerAssetName and sumsAssetName are the release asset names
	// produced by installer-release.yml and replaced by sign-release.ps1.
	installerAssetName = "DraftHorse-setup.exe"
	sumsAssetName      = "SHA256SUMS.txt"

	// Size caps so a hostile or broken response cannot fill the disk.
	// Today's installer is ~7 MB.
	maxInstallerBytes = 150 << 20
	maxSumsBytes      = 64 << 10

	installDownloadTimeout = 10 * time.Minute
)

// releaseTagPattern constrains the tag interpolated into the download URL.
// The version comes from GitHub release metadata, so it is validated before
// it touches a URL or a path: semver core with an optional pre-release
// suffix, nothing else (no slashes, no "..", no query characters).
var releaseTagPattern = regexp.MustCompile(`^\d{1,4}\.\d{1,4}\.\d{1,4}(-[0-9A-Za-z][0-9A-Za-z.]{0,40})?$`)

var (
	errInstallNotConfigured = errors.New("one-click install is not configured in this build (no signing certificate pinned)")
	errNoUpdateAvailable    = errors.New("no newer release is available")
	errInstallInProgress    = errors.New("an update is already being installed")
	errUACCancelled         = errors.New("the Windows administrator prompt was cancelled")
)

// updateInstallEnabled reports whether this build can run one-click
// installs at all.
func updateInstallEnabled() bool {
	return normalizeThumbprint(updateSignerThumbprint) != ""
}

// normalizeThumbprint uppercases and strips the spaces / colons / invisible
// characters that creep in when a thumbprint is copied from the Windows
// certificate dialog.
func normalizeThumbprint(s string) string {
	var b strings.Builder
	for _, r := range strings.ToUpper(s) {
		if (r >= '0' && r <= '9') || (r >= 'A' && r <= 'F') {
			b.WriteRune(r)
		}
	}
	return b.String()
}

// releaseAssetURL builds the download URL for one asset of a specific
// release. The owner/repo are the hardcoded constants (house rule 2);
// only the validated version is interpolated. Uses the tag, not
// /releases/latest/, so the file downloaded is the exact release the
// version compare approved.
func releaseAssetURL(version, asset string) (string, error) {
	v := trimVersion(version)
	if !releaseTagPattern.MatchString(v) {
		return "", fmt.Errorf("refusing unexpected release version %q", version)
	}
	return "https://github.com/" + gitHubOwner + "/" + gitHubRepo +
		"/releases/download/v" + v + "/" + asset, nil
}

// parseSHA256Sums reads a sha256sum-format manifest ("<64 hex>  <name>",
// optionally "*<name>" for binary mode) into name → lowercase hex.
func parseSHA256Sums(data string) map[string]string {
	out := map[string]string{}
	for _, line := range strings.Split(data, "\n") {
		fields := strings.Fields(strings.TrimSpace(line))
		if len(fields) != 2 {
			continue
		}
		sum := strings.ToLower(fields[0])
		if len(sum) != 64 {
			continue
		}
		if _, err := hex.DecodeString(sum); err != nil {
			continue
		}
		out[strings.TrimPrefix(fields[1], "*")] = sum
	}
	return out
}

// downloadToFile streams url into dst, refusing bodies larger than max.
func downloadToFile(ctx context.Context, client *http.Client, url, dst string, max int64) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return err
	}
	resp, err := client.Do(req)
	if err != nil {
		return fmt.Errorf("download %s: %w", filepath.Base(dst), err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("download %s: HTTP %d", filepath.Base(dst), resp.StatusCode)
	}
	if resp.ContentLength > max {
		return fmt.Errorf("download %s: %d bytes exceeds the %d-byte limit", filepath.Base(dst), resp.ContentLength, max)
	}
	f, err := os.OpenFile(dst, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
	if err != nil {
		return err
	}
	n, copyErr := io.Copy(f, io.LimitReader(resp.Body, max+1))
	closeErr := f.Close()
	if copyErr != nil {
		return fmt.Errorf("download %s: %w", filepath.Base(dst), copyErr)
	}
	if closeErr != nil {
		return closeErr
	}
	if n > max {
		return fmt.Errorf("download %s: body exceeds the %d-byte limit", filepath.Base(dst), max)
	}
	return nil
}

// lockedFile is a file opened so nothing else can modify or delete it
// while it is held (Windows: share mode FILE_SHARE_READ only). Holding it
// from before hashing until after the installer has started closes the
// window where another user-level process could swap the verified file
// for a different one just before the UAC prompt.
type lockedFile interface {
	io.Reader
	io.Seeker
	io.Closer
}

// updateInstaller performs download → verify → launch. Every OS-specific
// step is a seam so the decision logic is unit-testable off Windows.
type updateInstaller struct {
	client     *http.Client
	stagingDir string
	pin        string // normalized expected signer thumbprint
	urlFor     func(version, asset string) (string, error)

	openLocked func(path string) (lockedFile, error)
	// verifySignature checks the Authenticode signature of the locked file
	// at path chains to a trusted root and returns the signer certificate's
	// SHA-1 thumbprint (uppercase hex).
	verifySignature func(path string, f lockedFile) (string, error)
	// launch starts the installer elevated, silently. Returns
	// errUACCancelled when the person declines the prompt.
	launch func(path string) error
	log    updateLogger
}

// Install downloads the release's installer and SHA256SUMS.txt, verifies
// both the hash and the pinned signature, and launches the installer with
// /S. On success the installer closes this app (EnsureAppNotRunning),
// upgrades, and relaunches it (ARRICKS-19).
func (u *updateInstaller) Install(ctx context.Context, version string) error {
	if u.pin == "" {
		return errInstallNotConfigured
	}
	if u.log == nil {
		u.log = func(string, ...any) {}
	}
	urlFor := u.urlFor
	if urlFor == nil {
		urlFor = releaseAssetURL
	}
	exeURL, err := urlFor(version, installerAssetName)
	if err != nil {
		return err
	}
	sumsURL, err := urlFor(version, sumsAssetName)
	if err != nil {
		return err
	}

	// Fresh staging dir every time: no leftovers from an earlier attempt
	// can be mistaken for this download.
	if err := os.RemoveAll(u.stagingDir); err != nil {
		return fmt.Errorf("clear update folder: %w", err)
	}
	if err := os.MkdirAll(u.stagingDir, 0o700); err != nil {
		return fmt.Errorf("create update folder: %w", err)
	}
	exePath := filepath.Join(u.stagingDir, installerAssetName)
	sumsPath := filepath.Join(u.stagingDir, sumsAssetName)

	u.log("updates: install %s — downloading", trimVersion(version))
	if err := downloadToFile(ctx, u.client, sumsURL, sumsPath, maxSumsBytes); err != nil {
		return err
	}
	if err := downloadToFile(ctx, u.client, exeURL, exePath, maxInstallerBytes); err != nil {
		return err
	}
	sumsData, err := os.ReadFile(sumsPath)
	if err != nil {
		return err
	}
	want, ok := parseSHA256Sums(string(sumsData))[installerAssetName]
	if !ok {
		return fmt.Errorf("%s has no entry for %s", sumsAssetName, installerAssetName)
	}

	f, err := u.openLocked(exePath)
	if err != nil {
		return fmt.Errorf("lock downloaded installer: %w", err)
	}
	defer f.Close()

	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		return fmt.Errorf("hash installer: %w", err)
	}
	if got := hex.EncodeToString(h.Sum(nil)); got != want {
		return fmt.Errorf("installer hash does not match %s (got %s, expected %s)", sumsAssetName, got, want)
	}
	if _, err := f.Seek(0, io.SeekStart); err != nil {
		return err
	}

	thumb, err := u.verifySignature(exePath, f)
	if err != nil {
		return fmt.Errorf("installer signature rejected: %w", err)
	}
	if normalizeThumbprint(thumb) != u.pin {
		return fmt.Errorf("installer is signed by an unexpected certificate (thumbprint %s)", normalizeThumbprint(thumb))
	}

	u.log("updates: install %s — verified (hash + pinned signature), launching elevated installer", trimVersion(version))
	if err := u.launch(exePath); err != nil {
		return err
	}
	return nil
}

// userUpdateDir is the per-user staging folder for one-click installs:
// %LOCALAPPDATA%\DraftHorse\updates. Per-user because the app runs
// unelevated; the locked-file handle (see lockedFile) is what keeps the
// verified bytes from being swapped before launch.
func userUpdateDir() string {
	if dir := os.Getenv("GOMAPI_UPDATES_DIR"); dir != "" {
		return dir
	}
	if la := os.Getenv("LOCALAPPDATA"); la != "" {
		return filepath.Join(la, "DraftHorse", "updates")
	}
	return filepath.Join(os.TempDir(), "DraftHorse", "updates")
}
