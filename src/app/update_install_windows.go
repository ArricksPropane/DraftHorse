//go:build windows

package main

import (
	"context"
	"crypto/sha1"
	"encoding/hex"
	"errors"
	"fmt"
	"net/http"
	"os"
	"strings"
	"sync/atomic"
	"unsafe"

	"git.sr.ht/~jackmordaunt/go-toast/v2"
	"golang.org/x/sys/windows"
)

// update_install_windows.go — the Windows pieces of ARRICKS-33 (see
// update_install.go for the design and why this is not the removed
// silent updater): a share-locked file handle, Authenticode verification
// with signer extraction, the elevated launch, and the App wiring for the
// tray row and the window's update panel.

// winLockedFile wraps an *os.File opened with FILE_SHARE_READ only.
type winLockedFile struct{ *os.File }

func openLockedWindows(path string) (lockedFile, error) {
	p, err := windows.UTF16PtrFromString(path)
	if err != nil {
		return nil, err
	}
	h, err := windows.CreateFile(p,
		windows.GENERIC_READ,
		windows.FILE_SHARE_READ, // no WRITE, no DELETE: nobody can swap it while held
		nil,
		windows.OPEN_EXISTING,
		windows.FILE_ATTRIBUTE_NORMAL,
		0)
	if err != nil {
		return nil, err
	}
	return winLockedFile{os.NewFile(uintptr(h), path)}, nil
}

var (
	modWintrust                        = windows.NewLazySystemDLL("wintrust.dll")
	procWTHelperProvDataFromStateData  = modWintrust.NewProc("WTHelperProvDataFromStateData")
	procWTHelperGetProvSignerFromChain = modWintrust.NewProc("WTHelperGetProvSignerFromChain")
	procWTHelperGetProvCertFromChain   = modWintrust.NewProc("WTHelperGetProvCertFromChain")
)

// cryptProviderCert mirrors the head of CRYPT_PROVIDER_CERT; only pCert is
// read. Go's field alignment matches the C layout on both 386 and amd64.
type cryptProviderCert struct {
	cbStruct uint32
	pCert    *windows.CertContext
}

// verifyAuthenticodeWindows runs WinVerifyTrust (WINTRUST_ACTION_GENERIC_
// VERIFY_V2) against the held handle and returns the leaf signer's SHA-1
// thumbprint. Full success is required: the file's digest must match its
// signature AND the chain must end in a trusted root. For the self-signed
// Arrick's Propane cert that means trust-signing-cert.ps1 has run on this
// PC — which the fleet runbook already requires. Revocation is not checked
// (a self-signed cert has no CRL); the thumbprint pin is the real control.
func verifyAuthenticodeWindows(path string, f lockedFile) (string, error) {
	wf, ok := f.(winLockedFile)
	if !ok {
		return "", errors.New("internal: unexpected file type")
	}
	p, err := windows.UTF16PtrFromString(path)
	if err != nil {
		return "", err
	}
	fileInfo := &windows.WinTrustFileInfo{
		Size:     uint32(unsafe.Sizeof(windows.WinTrustFileInfo{})),
		FilePath: p,
		File:     windows.Handle(wf.Fd()),
	}
	data := &windows.WinTrustData{
		Size:                            uint32(unsafe.Sizeof(windows.WinTrustData{})),
		UIChoice:                        windows.WTD_UI_NONE,
		RevocationChecks:                windows.WTD_REVOKE_NONE,
		UnionChoice:                     windows.WTD_CHOICE_FILE,
		StateAction:                     windows.WTD_STATEACTION_VERIFY,
		FileOrCatalogOrBlobOrSgnrOrCert: unsafe.Pointer(fileInfo),
	}
	verifyErr := windows.WinVerifyTrustEx(windows.InvalidHWND, &windows.WINTRUST_ACTION_GENERIC_VERIFY_V2, data)
	defer func() {
		data.StateAction = windows.WTD_STATEACTION_CLOSE
		_ = windows.WinVerifyTrustEx(windows.InvalidHWND, &windows.WINTRUST_ACTION_GENERIC_VERIFY_V2, data)
	}()
	if verifyErr != nil {
		return "", describeTrustError(verifyErr)
	}

	provData, _, _ := procWTHelperProvDataFromStateData.Call(uintptr(data.StateData))
	if provData == 0 {
		return "", errors.New("no provider data after verification")
	}
	signer, _, _ := procWTHelperGetProvSignerFromChain.Call(provData, 0, 0, 0)
	if signer == 0 {
		return "", errors.New("no signer in verified signature")
	}
	certPtr, _, _ := procWTHelperGetProvCertFromChain.Call(signer, 0) // index 0 = leaf
	if certPtr == 0 {
		return "", errors.New("no signer certificate in verified signature")
	}
	// certPtr is C-owned memory valid until WTD_STATEACTION_CLOSE (deferred
	// above); reinterpreting the uintptr's bits avoids go vet's
	// uintptr→unsafe.Pointer check, which targets Go-heap pointers.
	pc := *(**cryptProviderCert)(unsafe.Pointer(&certPtr))
	if pc.pCert == nil || pc.pCert.EncodedCert == nil || pc.pCert.Length == 0 {
		return "", errors.New("empty signer certificate")
	}
	der := unsafe.Slice(pc.pCert.EncodedCert, pc.pCert.Length)
	sum := sha1.Sum(der)
	return strings.ToUpper(hex.EncodeToString(sum[:])), nil
}

// describeTrustError turns the common WinVerifyTrust failures into text an
// office user (or Dave reading app.log) can act on.
func describeTrustError(err error) error {
	var errno windows.Errno
	if errors.As(err, &errno) {
		switch uint32(errno) {
		case uint32(windows.TRUST_E_NOSIGNATURE):
			return errors.New("the installer is not signed yet (the release may still be waiting for sign-release.ps1)")
		case uint32(windows.TRUST_E_BAD_DIGEST):
			return errors.New("the installer was modified after it was signed")
		case 0x800B0109: // CERT_E_UNTRUSTEDROOT
			return errors.New("this PC does not trust the Arrick's Propane signing certificate (run trust-signing-cert.ps1)")
		}
	}
	return err
}

// launchElevatedInstaller starts the installer through the normal UAC
// prompt with /S. Nothing is registered to run later; if the person
// declines the prompt, nothing happens.
func launchElevatedInstaller(path string) error {
	verb, _ := windows.UTF16PtrFromString("runas")
	file, err := windows.UTF16PtrFromString(path)
	if err != nil {
		return err
	}
	args, _ := windows.UTF16PtrFromString("/S")
	err = windows.ShellExecute(0, verb, file, args, nil, windows.SW_SHOWNORMAL)
	if errors.Is(err, windows.ERROR_CANCELLED) {
		return errUACCancelled
	}
	if err != nil {
		return fmt.Errorf("start installer: %w", err)
	}
	return nil
}

func newWindowsUpdateInstaller() *updateInstaller {
	return &updateInstaller{
		client:          &http.Client{Timeout: installDownloadTimeout},
		stagingDir:      userUpdateDir(),
		pin:             normalizeThumbprint(updateSignerThumbprint),
		openLocked:      openLockedWindows,
		verifySignature: verifyAuthenticodeWindows,
		launch:          launchElevatedInstaller,
		log:             logInfo,
	}
}

// installInFlight serialises clicks: a second click while a download or
// UAC prompt is pending is refused rather than starting a second install.
var installInFlight atomic.Bool

// CanInstallUpdate is the Wails binding the update panel uses to decide
// between "Install update" and the old download link.
func (a *App) CanInstallUpdate() bool {
	return updateInstallEnabled()
}

// InstallUpdate is the Wails binding behind the panel's "Install update"
// button. Returns "" on success (the installer is starting and will close
// this app) or a human-readable reason. Only ever runs on a click.
func (a *App) InstallUpdate() string {
	if err := a.installUpdate(); err != nil {
		return err.Error()
	}
	return ""
}

func (a *App) installUpdate() error {
	if !updateInstallEnabled() {
		return errInstallNotConfigured
	}
	state := a.GetUpdateState()
	if !state.UpdateAvailable || state.LatestVersion == "" {
		return errNoUpdateAvailable
	}
	if !installInFlight.CompareAndSwap(false, true) {
		return errInstallInProgress
	}
	defer installInFlight.Store(false)

	parent := a.shutdownCtx
	if parent == nil {
		parent = context.Background()
	}
	ctx, cancel := context.WithTimeout(parent, installDownloadTimeout)
	defer cancel()

	err := newWindowsUpdateInstaller().Install(ctx, state.LatestVersion)
	if err != nil {
		logError("updates: install %s failed: %v", state.LatestVersion, err)
		return err
	}
	logInfo("updates: installer for %s started; it will close and relaunch DraftHorse", state.LatestVersion)
	return nil
}

// trayUpdateActionLabel is the tray row's text: "Install update" when this
// build can install, else the original "Download update".
func trayUpdateActionLabel() (title, tooltip string) {
	if updateInstallEnabled() {
		return "Install update", "Download, verify and install the latest release (asks for administrator approval)"
	}
	return "Download update", "Open the latest release page on GitHub"
}

// handleTrayUpdateAction runs on a click of the tray update row. With
// one-click install configured it installs (off the tray goroutine) and
// reports a failure as a toast; otherwise it opens the release page as
// before.
func (a *App) handleTrayUpdateAction() {
	if !updateInstallEnabled() {
		a.handleUpdateDownloadAction()
		return
	}
	go func() {
		err := a.installUpdate()
		if err == nil || errors.Is(err, errUACCancelled) || errors.Is(err, errInstallInProgress) {
			return
		}
		pushUpdateInstallFailedToast(err)
	}()
}

func pushUpdateInstallFailedToast(err error) {
	n := toast.Notification{
		AppID:               activeAUMID(),
		Title:               "Update not installed",
		Body:                err.Error() + ". You can download it from the release page instead.",
		Icon:                toastIconPath(mustExePath()),
		ActivationType:      toast.Foreground,
		ActivationArguments: "action=open-update",
	}
	if pushErr := shimPushWithTagGroup(activeAUMID(), n, "update-install", toastGroup); pushErr != nil {
		logInfo("updates: install-failure toast push failed: %v", pushErr)
	}
}
