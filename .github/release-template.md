## DraftHorse

A hardened fork of go-mapi: routes Windows "Send to → Mail recipient" and
scanner Scan-to-Email (Simple MAPI) calls to Gmail as **drafts**. Nothing is
ever sent automatically. Wails v2 + Svelte 5 + WebView2 + C++17 MAPI DLL,
both bitnesses.

### Install

1. Download `DraftHorse-setup.exe` from the assets below, or use the stable URL:
   `https://github.com/ArricksPropane/DraftHorse/releases/latest/download/DraftHorse-setup.exe`
2. Run the installer as administrator. Elevation is required because it
   registers the machine-wide MAPI handler under `HKLM\SOFTWARE\Clients\Mail`.
3. First launch: sign in with your Google account — the app opens your
   default browser for OAuth consent (scopes: create drafts and read your Gmail signature; it cannot send or read mail).

Upgrading from any go-mapi or DraftHorse 3.x install: just run the new
installer — it upgrades in place.

### Updating

DraftHorse shows an in-app banner when a newer full (non-pre-release)
release is published. **Install update** (tray menu or the update panel)
downloads the installer, refuses it unless it is signed with the Arrick's
Propane certificate, and starts it through the normal Windows administrator
prompt. It only ever runs when someone clicks it — nothing installs in the
background. You can also download the installer and run it yourself, or push
`DraftHorse-setup.exe /S` via ScreenConnect. The upstream silent
auto-updater (unattended, SYSTEM, same-origin checksum only) stays removed.

### System requirements

- Windows 10 (22H2) or Windows 11
- Microsoft Edge WebView2 Evergreen Runtime — auto-bootstrapped by the installer if missing
- Gmail or Google Workspace account

### Release artifacts

- `DraftHorse-setup.exe` — single-file installer (bundles WebView2 bootstrapper, both MAPI DLLs, and the app)
- `DraftHorse.exe`, `DraftHorse-x64.dll`, `DraftHorse-x86.dll` — individual binaries (for verification; the installer is the supported install path)
- `SHA256SUMS.txt` — checksum manifest for everything above

### License

LGPL-3.0 — see [LICENSE](https://github.com/ArricksPropane/DraftHorse/blob/main/LICENSE).
Fork of [marcfargas/go-mapi](https://github.com/marcfargas/go-mapi).

---

Full docs: [README](https://github.com/ArricksPropane/DraftHorse#readme) ·
[IT/Enterprise deployment](https://github.com/ArricksPropane/DraftHorse/blob/main/ENTERPRISE.md) ·
[fork rationale](https://github.com/ArricksPropane/DraftHorse/blob/main/PATCHES.md)
