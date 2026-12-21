# go-mapi hardening patches — egkrateia247/go-mapi

**Base:** upstream `marcfargas/go-mapi` @ `b90fcb0` (v3.0.0)
**Branch:** `arricks-hardening`
**Commits:** 6
**Net:** +658 / −1146 lines across 24 files

---

## Applying

```powershell
git clone https://github.com/egkrateia247/go-mapi.git
cd go-mapi
git remote add upstream https://github.com/marcfargas/go-mapi.git
git fetch upstream
git checkout -b arricks-hardening b90fcb0
git am ..\go-mapi-arricks-hardening.patch
```

`git am` preserves the six commits separately, so any one can be reverted or
reviewed on its own. If you would rather review a single diff first, use
`go-mapi-arricks-hardening.diff` with `git apply`.

Every commit message states the problem, the evidence, and the reasoning. They
are written to be read by whoever inherits this in two years.

---

## The commits

### 1. `d5fe484` — remove filesystem work from `DllMain` *(blocker B3)*

`DllMain` called `FsUtils::EnsureOutputDirectory()`, which reaches
`SHGetFolderPathW` and `SHCreateDirectoryExW`. Shell path resolution loads
further DLLs and reads the registry under the loader lock — explicitly
forbidden by Microsoft's DLL guidance — and the `std::wstring` it builds can
throw `bad_alloc` into the loader.

This DLL loads in-process into every application that calls Simple MAPI,
including `explorer.exe`. A deadlock here hangs the host at load time, before
any email is involved.

The call was also redundant: `JsonWriter::WriteMailToFile` and
`WriteMailToFileWithStem` both call `EnsureOutputDirectory()` where the
directory is actually needed. Replaced with `DisableThreadLibraryCalls`.

**Risk: very low.** Deletes a redundant call.

---

### 2. `2b31ad4` — sanitize attachment basenames *(the filename fix)*

Adds `message_converter::SanitizeFilename()` and routes the attachment basename
through it before the copy.

The likely-in-practice failure was mundane rather than exotic: any NTFS-illegal
character in `lpszFileName` made `CopyFileW` fail, which returned
`MAPI_E_FAILURE` and **discarded the entire email**. A scan named
`Scan 2026-08-14 09:12:33.pdf` triggers it, and the user sees only a generic
error from the host application. The security case — `..\..\evil.lnk` writing
outside the queue — is real but secondary.

This also fixes the related fallback bug: `message_converter` guards on the
`lpszFileName` *pointer* rather than on emptiness, so a non-NULL but empty
`lpszFileName` (common in older MFC wrappers) left `att.filename` empty and
`mapi_impl` fell back to the **full path**, producing
`...\queue\<stem>\C:\TEMP\scan.pdf`. `SanitizeFilename` reduces a path to its
leaf, so both cases collapse to the same safe answer.

Guarantees on the output: no path separators, no NTFS-illegal or control
characters, no trailing dot or space, not a reserved DOS device name, valid
UTF-8, ≤128 bytes, never empty.

`att.filename` is deliberately left untouched, so the draft's MIME filename
still shows the caller's original name. Only the on-disk copy is renamed.

Adds 11 test cases including UTF-8-safe truncation.

**Risk: low.** New pure function; the only behavioral change is that names
which previously failed the copy now succeed.

---

### 3. `8262550` — implement `MAPISendDocuments` *(blocker B1 — the scanner one)*

Was a stub returning `SUCCESS_SUCCESS` without doing anything. Callers were
told the mail had been handled, typically deleted their own temp file, and
nothing was ever queued.

Implemented properly rather than returning `MAPI_E_NOT_SUPPORTED`: split the
delimited path and display-name lists (defaulting to `;` when `lpszDelimChar`
is absent), build a recipient-less message, queue it like any other. Text is
converted to UTF-8 *before* splitting so a DBCS lead-byte pair cannot be cut in
half by an ASCII delimiter.

Also extracts `QueueMessage()` as the shared tail for all three send entry
points, and fixes a leak that refactor exposed: the attachment-copy failure
path had rollback but the JSON-write failure path had none, so a failed write
left attachment copies in `%LOCALAPPDATA%` permanently — there is no orphan
sweep anywhere in the Go app. Adds `FsUtils::RemoveAttachmentsDirForStem`.

**Risk: moderate — this is the one to test hardest.** It changes an entry point
that currently "succeeds" (by doing nothing) into one that does real work.
Section 9.2 of the runbook covers the tests.

---

### 4. `97ea45b` — repair the DLL test harness, cover `MAPISendDocuments`

The harness monitored `%TEMP%\go-mapi` while the DLL has written to
`%LOCALAPPDATA%\go-mapi\queue` since `quick/260423-msq`, so every test was
watching a directory the DLL never touches. It is not wired into CTest either,
so the breakage was invisible.

- points `GetGoMapiTempDir()` at the real queue directory
- `test_with_attachments` used a hardcoded `C:\test.txt` that exists on no
  clean machine; creates a real file now
- adds `test_send_documents`, which drives the real export with two files and a
  semicolon-delimited list and asserts a queue JSON was produced and both
  copies landed. The old stub also returned `SUCCESS_SUCCESS`, so the return
  code alone is not a useful assertion — the queue file is
- links `shell32` for `SHGetFolderPathW`

**Risk: none to production.** Test-only.

---

### 5. `8290bc4` — remove the silent auto-updater; repoint origin *(blocker B2)*

- `main.go`: silent dispatch removed. The `--update-check-silent` flag is
  **retained as an explicit no-op** so a Scheduled Task left behind by a
  previous upstream install cannot do anything if it fires against your binary.
- deletes `updates_silent.go`, `updates_silent_bindings.go`, and their test
  (445 + 11 + 442 lines) — the download-and-swap code is gone from the binary
- `updates.go`: `gitHubOwner` → `egkrateia247`, so no code path can resolve to
  upstream even if an update path is reintroduced later
- `settings.go`: update checks default **off** — you deploy through Intune, so
  the notify check has nothing useful to say and is one less outbound
  dependency on 12 machines
- `go-mapi.nsi`: removes the `/AUTOUPDATE=` parser, the opt-in page, and
  `RegisterScheduledTask`. **`un.RemoveScheduledTask` is deliberately kept** so
  uninstalling over a machine that previously had an upstream build still
  removes its task
- `installer.Tests.ps1`: test 22 inverted into a guard that the task is *never*
  created; adds 22b asserting the flag is inert

**Risk: low.** Removal only. The `/AUTOUPDATE=1` flag is now silently ignored
rather than honored, so a deployment script still carrying it cannot re-arm
anything.

---

### 6. `a4cfa9c` — drop the unused `gmail.send` scope

Requested but never used — the only Gmail endpoint this codebase calls is
`POST /gmail/v1/users/me/drafts`. The effect is on the consent screen, which
told every user the app could send mail as them when it structurally cannot.

**Risk: none.** Existing users will re-consent once on next sign-in because the
scope set changed.

---

## What I verified, and what I could not

Honesty matters more than a clean bill of health here, so:

### Verified

| Check | Result |
|---|---|
| Pure C++ logic (`SanitizeFilename`, `SplitDelimited`) compiled with `clang++ -std=c++17 -Wall -Wextra` | clean, no warnings |
| 30 behavioral assertions against that logic — illegal characters, traversal, ADS, control characters, reserved names, length cap, UTF-8-safe truncation, delimiter edge cases | **all pass** |
| `makensis` compile of the patched installer script | **succeeds** — 5 pages vs 6, 640 instructions vs 876, and the same single pre-existing warning as baseline |
| Go parse/format check (`gofmt -e`) on every changed file | clean; the two files gofmt flags were already flagged before these patches |
| No dangling references to deleted symbols (`runSilentUpdate`, `swapInPlace`, `checksumsURL`, …) | none |
| Pester test file brace balance vs baseline | balanced, +1 `It` block as expected |
| Every file:line claim in the review re-checked against the source | confirmed |

The verification harness is included as `sanitize-harness.cpp` if you want to
re-run it yourself: `clang++ -std=c++17 -Wall -Wextra -o harness sanitize-harness.cpp && ./harness`

### Not verified — needs a Windows box

I have no Windows machine and no access to the Go module proxy in this
environment, so the following are **reviewed but not compiled**:

1. **The C++ that touches Windows APIs** — `RemoveAttachmentsDirForStem`
   (`FindFirstFileW` enumeration), the `test_utils.cpp` change to
   `SHGetFolderPathW`, and `test_send_documents.cpp`. The logic is
   straightforward and the API usage is conventional, but treat the first
   successful build as the real check.
2. **The Go build.** `GOOS=windows go build` needs `proxy.golang.org`, which is
   blocked here. Changes are small and mechanical (deleting a dispatch block
   and two imports, changing two constants, editing a slice literal), and
   `gofmt -e` parses everything, but nothing has passed a compiler.
3. **The PowerShell test file.** No `pwsh` available; brace balance checked
   manually.

### First things to run on the build machine

```powershell
npm ci
npm run build:interceptor          # both x64 and x86 must succeed
npm run test                       # Go + Vitest
cd src\interceptor
.\build.ps1 -Arch x64 -Config Debug -Tests
cd ..\..
npm run test:interceptor           # the repaired harness, incl. MAPISendDocuments
```

Then the export-table check from section 8.1 of the runbook — the `__stdcall`
name-decoration footgun on the 32-bit DLL is the one that would silently break
your scanner software while everything else looks fine:

```powershell
llvm-nm --extern-only src\interceptor\build-x86\bin\go-mapi.dll | Select-String MAPI
```

---

## Deliberately not included

> **Update (ARRICKS-12, 2026-08-17):** the R-series below has been implemented
> as a second series — R3/R4/R9 in `internal/mapi` (queue-path containment,
> header-address CTL rejection, 18MB per-file + cumulative caps), R5 in the
> watcher (orphan-stem sweep with a 15-minute age floor), R7 in the
> interceptor (count caps + SEH guard where `__SEH__` is available), R10 in
> automode (permanent-failure retry cap; network-error classification fixed
> so refused/DNS failures count as transient), R11 as the
> `gomapi_debug_browser` build tag, and R12 by inverting credential
> precedence (ldflags win). The table is kept as the historical record of
> the original review.

These are in the review but out of scope for this pass. Each is small; say the
word and I will do them as a second series.

| ID | Item | Why it was left out |
|---|---|---|
| R3 | Constrain queue attachment paths to the queue dir (`gmail.go:144`) | ~5 lines, worth doing — needs a Go build to test |
| R4 | RFC-2047-encode the recipient address (`gmail.go:189`) | header-injection fix, same reason |
| R5 | Startup sweep for orphaned stem directories | the DLL-side leak is fixed; the Go-side sweep is not |
| R7 | Cap `nRecipCount`/`nFileCount`; `__try/__except` around conversion | touches the tested conversion path — deserves its own pass |
| R9 | Lower `MaxFileSize` to ~18MB, add a total-size check | trivial, but pairs naturally with R10 |
| R10 | Retry cap for permanent failures in Auto mode | needs care not to mask transient errors |
| R11 | Gate `GOMAPI_DEBUG_BROWSER_ARGS` behind a build tag | touches the vendored WebView2 fork |
| R12 | Make ldflags credentials win over env vars | trivial |

---

## ARRICKS-33 — one-click "Install update" (2026-12-03)

Dave asked whether the update button could fetch and install the latest
release. Chosen design (of three offered): **button + Windows admin prompt**.

- `update_install.go` (pure, unit-tested): builds the asset URL from the
  hardcoded owner/repo and a regex-validated version (exact tag, not
  `/latest/`), downloads `SHA256SUMS.txt` and `DraftHorse-setup.exe` into
  `%LOCALAPPDATA%\DraftHorse\updates` with size caps, checks the hash, then
  requires the Authenticode signer thumbprint to equal
  `updateSignerThumbprint`. Every failure refuses to launch.
- `update_install_windows.go`: the file is held open with `FILE_SHARE_READ`
  only from hashing until launch (no swap between verify and UAC);
  `WinVerifyTrust` must fully succeed (digest + trusted root — fleet PCs
  trust the cert via `trust-signing-cert.ps1`) and the leaf signer is read
  back via `WTHelper*`; launch is `ShellExecute "runas" /S`. The installer's
  existing EnsureAppNotRunning closes the app and ARRICKS-19 relaunches it.
- Tray row reads "Install update" and the panel gets an "Install update"
  button — only when the pin is set; otherwise both behave exactly as before.

Why this does not reintroduce house rule 1's problem: the removed updater
was unattended, ran as SYSTEM, and trusted a same-origin manifest. This is
click-only, unprivileged until a person approves UAC, persistent nowhere,
and trusts only a signature whose key never touches GitHub.

**Not done here / needs Dave:** the pin shipped empty (button disabled) until
the public cert's thumbprint was filled in — done 2026-12-09
(`DE30C192…AB64`, first cert from `new-signing-cert.sh`); it takes effect
only in builds that contain it, so the button first works on the release
AFTER the one carrying the pin. No published release so far is
signed, so `sign-release.ps1` must run on a release before it is installable;
releases must be marked full releases (not pre-release) to be offered.
Known residual risk: someone controlling the repo could re-upload an OLDER
signed installer under a newer tag (a downgrade) — acceptable for now; a
version-resource check would close it.

**Unverified:** written and cross-compiled (`GOOS=windows go vet`, 386 and
amd64) and the decision logic tested on Linux; the WinVerifyTrust/UAC path
has not run on Windows — CI's Go tests and a manual click on a test PC are
the real check.

## ARRICKS-35 — second account blank / "(not signed in)" until relaunch (2026-12-09)

Seen on a test PC on 4.0.0-arricks.8: with two accounts signed in, the
window listed the inactive one as "Account 2" (no address) and the tray
said "Draft to: (not signed in)". Quitting and relaunching fixed it.

- Root cause: at startup the inactive slot's tokens are loaded from the
  credential store WITHOUT a refresh, and nothing refreshes them while the
  slot stays inactive (the draft path and the signature prime only use the
  active manager). `hydrateAccount` then called userinfo with that stored
  access token. Any start more than an hour after the slot's token was last
  saved got a 401, and the identity stayed blank for the whole session.
  The same single-shot fetch also ran after sign-in and at bootstrap, so a
  network blip there had the same effect.
- Fix: `hydrateIdentityLocked` refreshes first (and forces one refresh on a
  401). `hydrateAccount` retries with backoff (now, 10s, 30s, 2m, 10m),
  one loop per manager, and also runs after a sign-in or bootstrap whose own
  fetch failed. A revoked grant found there clears the slot so it honestly
  reads signed out. Userinfo network failures now go through the ARRICKS-31
  DNS heal like the token endpoint.
- Tray: a signed-in slot with no address yet reads "Draft to: Account N",
  matching the window, instead of "(not signed in)" (`trayAccountLabel`).

**Unverified:** cross-compiled (`GOOS=windows go vet`); the Windows-only
tests in `accounts_test.go` run in CI, not here.

## ARRICKS-36 — installer "closes" DraftHorse but the process keeps running (2026-12-09)

Seen on a test PC installing 4.0.0-arricks.9 over a running copy: the
installer asked to close DraftHorse, the tray icon vanished, and
`DraftHorse.exe` stayed in Task Manager.

- Root cause: the installer's graceful close is `taskkill /IM DraftHorse.exe`
  (no `/F`), which posts WM_CLOSE to every top-level window of the process.
  Two of them matter. fyne.io/systray's hidden window handles WM_CLOSE by
  destroying itself and removing the icon, then calls our onExit, which was
  an empty func. The Wails window routes WM_CLOSE to `beforeClose`, where
  `intentionalQuit` is false, so it hides to tray exactly like the X button.
  Net result: no icon, process alive, nothing left to quit it with. The
  installer's 10s poll then timed out and it aborted (exit 2 when silent).
  The ARRICKS-33 "Install update" button launches that same installer, so
  it hit this too.
- Why CI never caught it: Pester test 14 runs the installer over a running
  copy, but the smoke build has no OAuth credentials and the app exits at
  startup, so the "running" decoy is already gone.
- App fix: `onTrayExit` (tray.go) is now systray's onExit. Unless our own
  shutdown (`shuttingDown`, set first thing in `shutdown()`) or the tray
  Quit menu (`intentionalQuit`) caused it, it calls `requestQuit`, with a
  5s `os.Exit` backstop in case Wails' quit stalls.
- Installer fix (both `EnsureAppNotRunning` copies): after the 10s graceful
  poll, `taskkill /F` and poll 5s more; abort only if even that fails. This
  is the part that matters for the rollout: every installed build through
  arricks.9 still has the app bug, so upgrading them always reaches the
  forced path (a ~10s wait, then the kill). The queue is on disk, so a
  forced kill loses no scans.

**Unverified:** cross-compiled (`GOOS=windows go vet`, `go test -c`); the
new tests in `tray_exit_test.go` run in CI, not here. `makensis` compiles
the installer with the same single warning as before.

## ARRICKS-37 — accounts still nameless until relaunch after ARRICKS-35 (2026-12-09)

Dave still had to quit and relaunch before the account names appeared, in
both the tray and the window. ARRICKS-35's hydrate loop gave up after about
13 minutes (0s, 10s, 30s, 2m, 10m). That is shorter than the Windows DNS
negative-cache TTL (15 minutes by default), and this is the PC with the
recurring "no such host" problem (ARRICKS-31). A logon that cached a failed
lookup could outlast every retry. Relaunching later worked because by then
the cache had expired or been flushed. Not yet confirmed from app.log; the
log has been requested.

- The hydrate loop never gives up while a slot is signed in without a name:
  after the first delays it retries every 5 minutes until it succeeds, the
  slot signs out, or the app quits.
- Showing the window calls `hydrateAllAccounts`, which starts a loop or
  wakes a sleeping one, so opening the app fixes a missing name right away.
- The window re-reads auth and the account roster on focus and visibility
  change. An `auth-changed` event sent while the webview was loading or
  hidden is no longer the only way it learns the names.

## ARRICKS-38 — new app icon: Dave's draft-horse silhouette (2026-12-09)

Dave supplied a new horse (a heavy draft horse, standing) to replace the
trotting horse from ARRICKS-16. The source is committed as
`assets/branding/DraftHorse-source.png` (256px, transparent background) and
`scripts/generate-icons.py` now builds everything from it:

- `DraftHorse-1024.png` is derived, no longer hand-supplied: background
  haze (alpha 1..15) dropped, edge fringe recolored to the brand green, 4x
  LANCZOS upscale with the alpha edge re-sharpened.
- Brand green is the source's median fill, `(14, 72, 41)`, within a step of
  the old `(16, 73, 42)`. Tray tint and badge colors are unchanged.
- Small frames (16 and 24px) get a 1.5x alpha gain so the legs and mane stay
  solid strokes on a dark taskbar instead of fading out.
- The script now also writes the sign-in logo
  (`frontend/.../drafthorse-logo.png`, ARRICKS-15), which was previously
  outside it.
- The installer and uninstaller now use the app icon (`MUI_ICON` /
  `MUI_UNICON`) instead of the stock NSIS icon.

Surfaces covered: exe resource (Explorer, Start menu, taskbar, window,
Add/Remove Programs, `DraftHorse.mailto` DefaultIcon), the four tray states,
toasts (`$INSTDIR\DraftHorse.ico` is the same file), installer, sign-in
screen. Upgraded machines see the new exe icon after the installer's
ARRICKS-17 icon-cache refresh.

**Unverified:** no `makensis` here; installer-smoke CI is the compile check
for the `MUI_ICON` lines. The tray SVGs in `assets/tray/sources/` are the
pre-ARRICKS-16 envelopes and are not the source of anything; the script is.

## ARRICKS-39 — sharp icon art and a PNG toast image (2026-12-10)

Dave reported the ARRICKS-38 icon looked fuzzy, worst of all in the draft
toasts, and supplied the original art at 1588px.

- `assets/branding/DraftHorse-source.png` is now the 1588px original.
  `build_canonical` downscales a source this big straight to 1024. The
  ARRICKS-38 upscale-and-sharpen path only runs for a source under 1024px.
  Every derived icon was regenerated.
- Toasts showed `DraftHorse.ico`. Toast images are documented as PNG, JPG
  or GIF, and Windows rendered the multi-res .ico soft. The generator now
  writes `src/app/build/windows/toast.png` (256px), the installer ships it
  as `$INSTDIR\DraftHorse.png` (deleted on reinstall and uninstall), and
  `toastIconPath` returns the PNG when it exists. Otherwise it falls back to
  the .ico, so a machine whose install predates the PNG still gets an image.
  The same path feeds the AUMID `IconUri` (toast header icon).
- Pester test 2 asserts the PNG is deposited. `toast_icon_windows_test.go`
  covers the PNG-first lookup and the fallback.

**Unverified:** whether the PNG actually looks crisp in a real toast. The
fix is the documented format at 2x+ the largest size a toast logo
displays, but only a deployed machine can confirm it.

## ARRICKS-40 — sign-out no longer revokes the Google grant (2026-12-10)

Dave reported sign-ins "expiring" on arricks.8 (unchanged through arricks.11:
the refresh path itself has not changed since 4.0). The refresh code keeps
tokens on every transient failure and only clears them when Google answers
`invalid_grant` — so the grant really was being withdrawn. The app was doing
it: sign-out POSTed the refresh token to `oauth2.googleapis.com/revoke`.
Google's revoke withdraws the whole grant for that account + OAuth client,
not one token, so signing a mailbox out on one PC (or out of the other
account slot) made every other PC signed in to the same mailbox fail its
next refresh and show "sign-in expired". Location mailboxes are shared
across PCs, and ARRICKS-29 tells users to sign out and back in, so this
fired in normal use.

- `signOutManager` now only forgets tokens locally (memory + Credential
  Manager). `revokeRefreshToken` stays for a possible explicit "revoke
  everywhere" action but nothing calls it. To cut off a lost PC, remove the
  app's access for that user in the Workspace Admin console.
- `invalid_grant` / `invalid_client` log lines now include Google's
  `error_description` (fixed phrases; control characters stripped, 120-byte
  cap), so a field log can tell a revoked grant from a client mismatch.

Not app-side, and worth ruling out when it still happens: an OAuth consent
screen of user type External left in Testing expires refresh tokens after 7
days (ours should be Internal, house rule 6); a password change revokes
tokens carrying Gmail scopes; Workspace session-control policies.
**Unverified:** cross-compiled and vetted for windows/amd64 here; the tests
run on Windows CI only.

## ARRICKS-41 — tray Quit only works "sometimes" (2026-12-10)

Dave: right-clicking the tray icon and choosing Quit still does not
consistently close the app.

Cause: fyne.io/systray delivers every menu click with a non-blocking send
on an unbuffered channel (`systrayMenuItemSelected`:
`select { case item.ClickedCh <- x: default: }`). A click is dropped
silently unless a goroutine is parked on that channel at that instant. All
of our menu items, Quit included, were served by one loop that also runs
the refresh branch, and that branch calls `AuthManager.Status()`, which
waits on `am.refresh`. That mutex is held for the length of a token
refresh, a userinfo fetch (with ARRICKS-35 retries), a draft's token check,
or a whole browser sign-in. A Quit click during any of those disappeared:
nothing logged, process still running. Any slow network (the "no such host"
machines) widened the window. The other menu items lost clicks the same way.

Fix (`src/app/tray.go`):

- Quit has its own goroutine parked on nothing but `mQuit.ClickedCh`, so it
  always has a receiver.
- Every other item goes through `latchClicks`, a forwarder that is always
  parked and latches the click into a 1-slot buffer the loop drains when it
  is free. A click during a busy stretch is delayed, never lost.
- Tray Quit now shares the ARRICKS-36 backstop (`quitWithBackstop`): if the
  Wails quit has not ended the process after 5s, `os.Exit(0)`. The queue is
  on disk, so a forced exit loses nothing.

**Installer wait (arricks.8 → .11 upgrade):** builds before ARRICKS-36
(through .9) never exit on the installer's graceful WM_CLOSE, so upgrading
from them always ends in the `taskkill /F` fallback. Dave clicked OK on the
"DraftHorse is currently running" box, saw nothing for a long while, and
ended the app in Task Manager himself. The poll was 20 rounds labelled
"10s", but each round also spawns `tasklist`, so the real wait was more
like 20-30s on a progress page that looked frozen. `EnsureAppNotRunning`
(both copies) now polls 12 rounds, which still covers a healthy build's
exit (2s drain + 5s backstop). The box and the status line say it can take
up to 15 seconds.

**Unverified:** Linux-only session. `GOOS=windows go vet` and
`go test -c` pass; the new tests ran only as a Linux extract
(`latchClicks` under `-race -count=200`). Windows CI is the real check.

## ARRICKS-42 — "no such host" keeps coming back; capture the evidence (2026-12-10)

Dave: the test PC still fails drafts with
`lookup oauth2.googleapis.com: no such host`; a manual `ipconfig /flushdns`
fixes it every time, and it keeps recurring with Wi-Fi off (so the
2026-12-09 Wi-Fi router finding no longer explains it).

What we knew: ARRICKS-31's auto-flush has shipped since arricks.8, and it
cannot fix a server that is still answering NXDOMAIN — the cache refills on
the next lookup. A single cached negative answer lives at most 15 minutes
(`MaxNegativeCacheTtl` default 900 s), so a failure that lasts longer means
something keeps answering NXDOMAIN. Nobody could say which server, because
the evidence is gone the moment someone flushes.

Fix (`src/app/dnsfallback*.go`, hooked into `http.DefaultTransport` in
`main.go`, so every Gmail/OAuth/userinfo call is covered):

- On a "no such host" dial failure for `accounts.google.com` or
  `*.googleapis.com` only, the app queries every DNS server of every
  adapter that is up (IPv6 included, from `GetAdaptersAddresses`) directly
  and in parallel, 2 s timeout, bypassing the Windows DNS Client cache.
- It logs one line per host per minute, e.g.
  `dns: no such host for oauth2.googleapis.com; direct answers: Ethernet 6 172.17.19.10 ok (4 addr), Ethernet 6 172.17.19.11 NXDOMAIN`.
  That line is the root-cause evidence, captured at the moment of failure.
- It flushes (ARRICKS-31), then connects to an address from the first
  server that answered, IPv4 first. TLS still verifies the hostname, so a
  wrong answer fails the handshake rather than leaking a token.
- Only the PC's own configured servers are asked: no public resolvers, no
  DNS-over-HTTPS, which would route around company DNS policy.

`scripts/diagnostics/dns-snapshot.ps1` captures the same evidence plus the
DNS Client cache (with TTL), public-resolver UDP/TCP interception checks,
DNS Client Operational events and the app.log dns lines, for running by hand
BEFORE flushing.

**Unverified:** Linux-only session. `GOOS=windows go vet` and
`go test -c` pass; the new tests ran as a Linux extract with `-race`, and
`probeDNSServer` was exercised against a live resolver from Linux. The
`GetAdaptersAddresses` walk and the PowerShell script have not run on
Windows; Windows CI and the test PC are the real check.

## ARRICKS-43 — script both mail defaults for ScreenConnect (2026-12-21)

Dave wanted DraftHorse made the default Simple MAPI client and mailto:
handler silently, as part of a ScreenConnect backstage install.
`scripts/set-default-mail.ps1` (elevated / SYSTEM):

- **MAPI**: re-asserts `HKLM\SOFTWARE\Clients\Mail (Default) = DraftHorse`
  (the installer sets it; Outlook can take it back) and removes per-user
  `HKCU\Software\Clients\Mail (Default)` overrides naming another client in
  loaded hives, since the stub reads HKCU first.
- **mailto**: UserChoice stays untouched (hash + UCPD). Instead the script
  writes the associations XML to `%ProgramData%\DraftHorse` and sets the
  local policy value `HKLM\SOFTWARE\Policies\Microsoft\Windows\System\
  DefaultAssociationsConfiguration` to it, the registry form of the
  "Set a default associations configuration file" GPO. Applied at every
  sign-in, so it also outlasts Outlook's logon re-assertion.
- Refuses to overwrite a policy value that points at someone else's XML
  (a domain GPO's file may carry other associations) unless `-Force`.
  `-ReportOnly`, `-Remove`.
- **Relaunch** (Dave, same day): a SYSTEM-context `/S` install doesn't
  restart the tray app, so scans would sit in the queue until next logon.
  For each user with an Explorer session and no DraftHorse running, the
  script registers a one-shot Interactive-principal task running
  `explorer.exe "<exe from HKLM Run>"` (the installer's own relaunch
  trick), starts it, and deletes it. No trigger, gone in seconds: not the
  house-rule-1 updater task. `-NoLaunch` skips it.
- First field test (a domain PC whose GPO already sets the policy to a DC
  share XML) hit the STOP as designed, but the STOP exited before the
  relaunch and the report. Now a conflict skips only the mailto step, the
  rest runs, exit stays 3. The script names the setting GPO via RSoP
  (`RSOP_RegistryPolicySetting`) and says `-Force` would be reverted at the
  next Group Policy refresh when it's a domain GPO.
- 32-bit PowerShell (ScreenConnect can use it) re-executes itself in native
  PowerShell first, so registry and Program Files paths aren't WOW64-redirected.

Unverified on Windows at the time of writing (parsed clean under pwsh 7.4).
Pro/Enterprise only; Home may ignore the policy.
