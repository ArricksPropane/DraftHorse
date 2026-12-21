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
  another product), the script stops rather than replace it — that file
  may carry other associations. Add the DraftHorse line to that file
  instead, or rerun with -Force to take the policy over.

  Safe to run twice. Logs nothing about mail content.

.PARAMETER ReportOnly
  Show the current state and what would change, without changing anything.

.PARAMETER Remove
  Undo the mailto policy (only if it points at this script's file) and
  delete the XML. Leaves the MAPI default alone; uninstalling DraftHorse
  restores the previous MAPI client.

.PARAMETER Force
  Replace a DefaultAssociationsConfiguration value that points elsewhere.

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
    [switch]$Force
)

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
$current = Get-Value $PolicyKey $PolicyValue
if ($current -and ($current -ine $XmlPath) -and -not $Force) {
    Say "STOP: $PolicyValue already points at '$current'." Red
    Say "That file may hold other associations. Add this line to it instead:" Red
    Say "  <Association Identifier=""mailto"" ProgId=""$ProgId"" ApplicationName=""$ClientName"" />" Red
    Say "or rerun with -Force to point the policy at $XmlPath." Red
    exit 3
}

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

# --- Report
$edition = (Get-ItemProperty 'HKLM:\SOFTWARE\Microsoft\Windows NT\CurrentVersion' -ErrorAction SilentlyContinue).EditionID
if ($edition -match 'Core') {
    Say "WARNING: Windows edition '$edition' (Home). The mailto policy may be ignored; set mailto by hand in Settings > Default apps." Yellow
}
Say ""
Say "MAPI default takes effect now. mailto takes effect at each user's next sign-in." Cyan
exit ([int]($script:failed -gt 0))
