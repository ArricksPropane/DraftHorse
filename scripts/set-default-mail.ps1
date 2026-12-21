#Requires -RunAsAdministrator
#Requires -Version 5.1
<#
.SYNOPSIS
  Make DraftHorse the default Simple MAPI client AND the default mailto:
  handler for every user on this PC, silently. Built for a ScreenConnect
  Backstage / Command run as SYSTEM, right after DraftHorse-setup.exe /S.

.DESCRIPTION
  Two different defaults, two different mechanisms:

  1. Simple MAPI ("Scan to Email", Send to > Mail recipient) is plain
     registry. The installer already sets HKLM\SOFTWARE\Clients\Mail
     (Default) = DraftHorse; this script re-asserts it in case another
     installer (usually Outlook) took it back, and removes per-user
     HKCU\Software\Clients\Mail (Default) values that point at another
     client for every user hive that is currently loaded (the MAPI stub
     reads HKCU before HKLM). The running app's default-mail guard
     (ARRICKS-13) covers the rest within the hour.

  2. mailto: cannot be set by writing UserChoice (hash-protected, UCPD
     driver; see CLAUDE.md). The supported route is the "Set a default
     associations configuration file" policy. Without a domain GPO, the
     policy is just a registry value:

       HKLM\SOFTWARE\Policies\Microsoft\Windows\System
         DefaultAssociationsConfiguration = <path to XML>

     The script writes the XML to %ProgramData%\DraftHorse (no spaces in
     the path, readable by every user) and points the policy at it.
     Windows applies it to every user at their NEXT SIGN-IN, and
     re-applies it at each sign-in after that, so Outlook or a user
     switching mailto away is undone at the next logon. Pro/Enterprise
     editions; Home does not reliably honor the policy.

  The XML body below must stay identical in meaning to
  docs/mailto-default-associations.xml.

  If the policy value already points at a DIFFERENT file (a domain GPO or
  another product), the script skips the mailto step rather than replace
  it — that file may carry other associations — finishes everything else,
  and exits 3. It names the GPO that sets the value when it can (RSoP),
  because -Force against a domain GPO only lasts until the next Group
  Policy refresh; for a GPO, add the DraftHorse line to its XML instead.

  3. Starts DraftHorse for every signed-in user. A SYSTEM-context silent
     install does not relaunch the tray app (it relies on the next logon),
     so scans would queue unprocessed until then. SYSTEM cannot just start
     the exe (it would run invisibly in session 0 as SYSTEM), so for each
     user who has an Explorer session and no DraftHorse running, the script
     registers a ONE-SHOT scheduled task with an Interactive principal for
     that user that runs explorer.exe "<DraftHorse.exe>" (as the installer's
     own relaunch does), starts it, and deletes it seconds later. The task has no
     trigger and does not outlive the script: this is a launcher, not
     house rule 1's updater task. The exe comes from the installer's HKLM
     Run value, the same command Windows uses at logon. -NoLaunch skips it.

  Safe to run twice. Logs nothing about mail content.

.PARAMETER ReportOnly
  Show the current state and what would change, without changing anything.

.PARAMETER Remove
  Undo the mailto policy (only if it points at this script's file) and
  delete the XML. Leaves the MAPI default alone; uninstalling DraftHorse
  restores the previous MAPI client.

.PARAMETER Force
  Replace a DefaultAssociationsConfiguration value that points elsewhere.

.PARAMETER NoLaunch
  Do not start DraftHorse for signed-in users.

.EXAMPLE
  # ScreenConnect Backstage, after the silent install:
  powershell -NoProfile -ExecutionPolicy Bypass -File .\set-default-mail.ps1

.EXAMPLE
  powershell -NoProfile -ExecutionPolicy Bypass -File .\set-default-mail.ps1 -ReportOnly
#>
[CmdletBinding()]
param(
    [switch]$ReportOnly,
    [switch]$Remove,
    [switch]$Force,
    [switch]$NoLaunch
)

# ScreenConnect can run 32-bit PowerShell. A 32-bit process sees the WOW64
# registry view and Program Files (x86), so relaunch in native PowerShell.
if ([Environment]::Is64BitOperatingSystem -and -not [Environment]::Is64BitProcess) {
    $native = Join-Path $env:windir 'sysnative\WindowsPowerShell\v1.0\powershell.exe'
    $fwd = @('-NoProfile', '-ExecutionPolicy', 'Bypass', '-File', $PSCommandPath)
    foreach ($k in $PSBoundParameters.Keys) { $fwd += "-$k" }
    & $native @fwd
    exit $LASTEXITCODE
}

Set-StrictMode -Version Latest
$ErrorActionPreference = 'Stop'

$ClientName  = 'DraftHorse'
$ProgId      = 'DraftHorse.mailto'
$XmlDir      = Join-Path $env:ProgramData 'DraftHorse'
$XmlPath     = Join-Path $XmlDir 'default-associations.xml'
$PolicyKey   = 'HKLM:\SOFTWARE\Policies\Microsoft\Windows\System'
$PolicyValue = 'DefaultAssociationsConfiguration'
$MailKey     = 'HKLM:\SOFTWARE\Clients\Mail'

$XmlBody = @"
<?xml version="1.0" encoding="UTF-8"?>
<!-- Written by DraftHorse scripts\set-default-mail.ps1 (ARRICKS-43). Source: docs\mailto-default-associations.xml -->
<DefaultAssociations>
  <Association Identifier="mailto" ProgId="$ProgId" ApplicationName="$ClientName" />
</DefaultAssociations>
"@

$script:failed = 0
function Say([string]$Msg, [string]$Color = 'Gray') { Write-Host $Msg -ForegroundColor $Color }
function Act([string]$What, [scriptblock]$Do) {
    if ($ReportOnly) { Say "WOULD: $What" Yellow; return }
    try { & $Do; Say "done:  $What" Green }
    catch { Say "FAILED: $What - $($_.Exception.Message)" Red; $script:failed++ }
}
function Get-Value([string]$Path, [string]$Name) {
    # Get-Item + GetValue handles the unnamed (Default) value when $Name is ''.
    $k = Get-Item -LiteralPath $Path -ErrorAction SilentlyContinue
    if ($null -eq $k) { return $null }
    return $k.GetValue($Name, $null)
}

Say "== DraftHorse default mail setup ==" Cyan
if ($ReportOnly) { Say "(report only - nothing will change)" Yellow }

# --- Preconditions: the installer's registrations must exist, or Windows ignores the mapping.
$installed = (Test-Path -LiteralPath "$MailKey\$ClientName") -and
             (Test-Path -LiteralPath "Registry::HKEY_LOCAL_MACHINE\SOFTWARE\Classes\$ProgId\shell\open\command") -and
             ($null -ne (Get-Value 'HKLM:\SOFTWARE\RegisteredApplications' $ClientName))
if (-not $installed -and -not $Remove) {
    Say "DraftHorse is not installed (missing Clients\Mail\DraftHorse, the $ProgId ProgID, or the RegisteredApplications entry)." Red
    Say "Run DraftHorse-setup.exe /S first, then this script." Red
    exit 2
}

if ($Remove) {
    $current = Get-Value $PolicyKey $PolicyValue
    if ($current -and ($current -ieq $XmlPath)) {
        Act "remove $PolicyValue policy" { Remove-ItemProperty -LiteralPath $PolicyKey -Name $PolicyValue -Force }
    } elseif ($current) {
        Say "policy points at '$current', not ours - left alone" Yellow
    } else {
        Say "absent: $PolicyValue policy"
    }
    if (Test-Path -LiteralPath $XmlPath) { Act "delete $XmlPath" { Remove-Item -LiteralPath $XmlPath -Force } }
    Say "mailto stays as each user last had it until they change it in Settings > Default apps." Gray
    exit ([int]($script:failed -gt 0))
}

# --- 1. Simple MAPI default (machine-wide)
$mapi = Get-Value $MailKey ''
if ($mapi -eq $ClientName) {
    Say "ok:    HKLM Clients\Mail default is $ClientName"
} else {
    Act "set HKLM Clients\Mail default to $ClientName (was '$mapi')" {
        Set-ItemProperty -LiteralPath $MailKey -Name '(default)' -Value $ClientName
    }
}

# --- 1b. Per-user overrides in loaded hives (HKCU wins over HKLM for the MAPI stub)
Get-ChildItem -LiteralPath 'Registry::HKEY_USERS' -ErrorAction SilentlyContinue |
    Where-Object { $_.PSChildName -match '^S-1-5-21-[\d-]+$' } |
    ForEach-Object {
        $userMail = "Registry::HKEY_USERS\$($_.PSChildName)\Software\Clients\Mail"
        $v = Get-Value $userMail ''
        if ($v -and $v -ne $ClientName) {
            Act "remove per-user MAPI override '$v' for $($_.PSChildName)" {
                Remove-ItemProperty -LiteralPath $userMail -Name '(default)' -Force
            }
        }
    }

# --- 2. mailto default via the default-associations policy

# Which Group Policy Object (if any) sets the policy value. RSoP logging is on
# by default; the local-policy Registry.pol scan covers machines without it.
function Get-PolicySource {
    try {
        $hit = Get-CimInstance -Namespace 'root\rsop\computer' -ClassName RSOP_RegistryPolicySetting -ErrorAction Stop |
            Where-Object { $_.valueName -eq $PolicyValue -and $_.precedence -eq 1 } | Select-Object -First 1
        if ($hit) {
            $gpo = Get-CimInstance -Namespace 'root\rsop\computer' -ClassName RSOP_GPO -ErrorAction SilentlyContinue |
                Where-Object { $_.id -eq $hit.GPOID } | Select-Object -First 1
            $name = if ($gpo) { $gpo.name } else { $hit.GPOID }
            if ($name -match 'Local Group Policy') { return "local Group Policy" }
            return "domain GPO '$name'"
        }
    } catch { }
    $pol = Join-Path $env:windir 'System32\GroupPolicy\Machine\Registry.pol'
    if ((Test-Path -LiteralPath $pol) -and
        ([Text.Encoding]::Unicode.GetString([IO.File]::ReadAllBytes($pol)) -match $PolicyValue)) {
        return "local Group Policy"
    }
    return $null
}

$current = Get-Value $PolicyKey $PolicyValue
$conflict = $current -and ($current -ine $XmlPath)
$source = if ($conflict) { Get-PolicySource } else { $null }
$gpoManaged = $source -match '^domain GPO'
if ($source) { Say "note:  $PolicyValue is set by $source ('$current')" Yellow }

$skipMailto = $false
if ($conflict -and -not $Force) {
    Say "STOP (mailto): $PolicyValue already points at '$current'." Red
    Say "That file may hold other associations. Add this line to it instead:" Red
    Say "  <Association Identifier=""mailto"" ProgId=""$ProgId"" ApplicationName=""$ClientName"" />" Red
    if ($gpoManaged) {
        Say "It comes from $source, so -Force would be reverted at the next Group Policy refresh (about 90 minutes). Edit the GPO's XML instead." Red
    } else {
        Say "or rerun with -Force to point the policy at $XmlPath." Red
    }
    Say "Skipping the mailto step; the rest still runs. Exit code will be 3." Red
    $skipMailto = $true
} elseif ($conflict -and $gpoManaged) {
    Say "WARNING: -Force overrides $source; Group Policy will put '$current' back at its next refresh." Yellow
}

if (-not $skipMailto) {
    $existingXml = if (Test-Path -LiteralPath $XmlPath) { Get-Content -LiteralPath $XmlPath -Raw } else { $null }
    if ($existingXml -and ($existingXml.Trim() -eq $XmlBody.Trim())) {
        Say "ok:    $XmlPath is current"
    } else {
        Act "write $XmlPath" {
            New-Item -ItemType Directory -Path $XmlDir -Force | Out-Null
            [IO.File]::WriteAllText($XmlPath, $XmlBody, (New-Object Text.UTF8Encoding($false)))
        }
    }

    if ($current -ieq $XmlPath) {
        Say "ok:    $PolicyValue points at $XmlPath"
    } else {
        Act "set $PolicyValue = $XmlPath (was '$current')" {
            if (-not (Test-Path -LiteralPath $PolicyKey)) { New-Item -Path $PolicyKey -Force | Out-Null }
            Set-ItemProperty -LiteralPath $PolicyKey -Name $PolicyValue -Value $XmlPath -Type String
        }
    }
}

# --- 3. Start DraftHorse for each signed-in user who isn't running it
function Start-DraftHorseForUsers {
    $runCmd = Get-Value 'HKLM:\SOFTWARE\Microsoft\Windows\CurrentVersion\Run' $ClientName
    if (-not $runCmd) { Say "skip:  no HKLM Run entry for $ClientName; it will start at next logon only" Yellow; return }
    $exe = $runCmd.Trim().Trim('"')
    if (-not (Test-Path -LiteralPath $exe)) { Say "skip:  $exe not found" Yellow; return }

    $procs = @(Get-CimInstance Win32_Process -Filter "Name='explorer.exe' OR Name='DraftHorse.exe'")
    $running = @{}
    foreach ($p in $procs | Where-Object Name -eq 'DraftHorse.exe') { $running[[int]$p.SessionId] = $true }
    $seen = @{}
    foreach ($p in $procs | Where-Object Name -eq 'explorer.exe') {
        $sid = [int]$p.SessionId
        if ($sid -eq 0 -or $seen.ContainsKey($sid)) { continue }
        $seen[$sid] = $true
        $o = Invoke-CimMethod -InputObject $p -MethodName GetOwner
        if ($o.ReturnValue -ne 0 -or -not $o.User) { continue }
        $user = if ($o.Domain) { "$($o.Domain)\$($o.User)" } else { $o.User }
        if ($running.ContainsKey($sid)) { Say "ok:    DraftHorse already running for $user"; continue }
        Act "start DraftHorse for $user (session $sid)" {
            $task = "DraftHorse one-shot launch $sid"
            # Launch through explorer.exe, as the installer does: the user's shell
            # becomes DraftHorse's parent and the task's own process exits at
            # once, so deleting the task (and its run limits and below-normal
            # priority) never touches the tray app.
            $action    = New-ScheduledTaskAction -Execute 'explorer.exe' -Argument "`"$exe`""
            $principal = New-ScheduledTaskPrincipal -UserId $user -LogonType Interactive -RunLevel Limited
            $settings  = New-ScheduledTaskSettingsSet -AllowStartIfOnBatteries -DontStopIfGoingOnBatteries
            Register-ScheduledTask -TaskName $task -Action $action -Principal $principal -Settings $settings -Force | Out-Null
            try {
                Start-ScheduledTask -TaskName $task
                for ($i = 0; $i -lt 20; $i++) {
                    Start-Sleep -Milliseconds 500
                    if ((Get-ScheduledTask -TaskName $task).State -ne 'Running') { break }
                }
            } finally {
                Unregister-ScheduledTask -TaskName $task -Confirm:$false
            }
        }
    }
    if ($seen.Count -eq 0) { Say "no one is signed in; DraftHorse starts at next logon" }
}
if (-not $NoLaunch) { Start-DraftHorseForUsers }

# --- Report
$edition = (Get-ItemProperty 'HKLM:\SOFTWARE\Microsoft\Windows NT\CurrentVersion' -ErrorAction SilentlyContinue).EditionID
if ($edition -match 'Core') {
    Say "WARNING: Windows edition '$edition' (Home). The mailto policy may be ignored; set mailto by hand in Settings > Default apps." Yellow
}
Say ""
if ($skipMailto) {
    Say "MAPI default takes effect now. mailto was NOT changed (see STOP above)." Cyan
    exit 3
}
Say "MAPI default takes effect now. mailto takes effect at each user's next sign-in." Cyan
exit ([int]($script:failed -gt 0))
