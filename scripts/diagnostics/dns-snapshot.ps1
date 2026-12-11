<#
.SYNOPSIS
  Capture DNS evidence for the DraftHorse "no such host" failure BEFORE anyone
  flushes the resolver cache.

.DESCRIPTION
  Run this on the affected PC while drafts are failing with
  "lookup oauth2.googleapis.com: no such host" — and before ipconfig /flushdns,
  which erases the evidence. Writes one text report to
  $OutputDir\DraftHorse-dns-<yyyyMMdd-HHmmss>.txt covering:

    1. Adapters that are up and EVERY DNS server they use (IPv4 and IPv6)
    2. What the Windows DNS Client cache holds for Google names, with TTL
    3. The system resolver's answer (the path DraftHorse uses)
    4. A direct query to each configured DNS server (bypasses the cache)
    5. Direct queries to 8.8.8.8 / 1.1.1.1 over UDP and TCP (interception check)
    6. Recent DNS Client Operational events naming those hosts
    7. Negative-cache settings and the DraftHorse app.log "dns:" lines

  Read-only: it never flushes or changes anything. Run as the logged-on user
  (an elevated prompt is fine too). Windows PowerShell 5.1 compatible.

  ARRICKS-42. The DNS Client Operational log is OFF by default; turn it on once,
  elevated, so section 6 has something to show next time:
    wevtutil sl Microsoft-Windows-DNS-Client/Operational /e:true /ms:52428800
#>
#Requires -Version 5.1

[CmdletBinding()]
param(
    [string]$OutputDir = "$env:USERPROFILE\Desktop",
    [string[]]$HostNames = @('oauth2.googleapis.com', 'www.googleapis.com', 'accounts.google.com')
)

$ErrorActionPreference = 'Continue'
$stamp = Get-Date -Format 'yyyyMMdd-HHmmss'
$report = Join-Path $OutputDir "DraftHorse-dns-$stamp.txt"
$lines = New-Object System.Collections.Generic.List[string]

function Add-Section([string]$title) {
    $lines.Add('')
    $lines.Add(('=' * 78))
    $lines.Add($title)
    $lines.Add(('=' * 78))
}
function Add-Out($obj) {
    if ($null -eq $obj) { $lines.Add('(nothing)'); return }
    $text = ($obj | Format-Table -AutoSize -Wrap | Out-String -Width 200).TrimEnd()
    if ($text) { $lines.Add($text) } else { $lines.Add('(nothing)') }
}
function Format-Answer($result) {
    $a = @($result | Where-Object { $_.Type -eq 'A' -or $_.Type -eq 'AAAA' } |
        ForEach-Object { $_.IPAddress })
    if ($a.Count -gt 0) { return 'OK  ' + ($a -join ', ') }
    $c = @($result | Where-Object { $_.Type -eq 'CNAME' } | ForEach-Object { $_.NameHost })
    if ($c.Count -gt 0) { return 'CNAME only -> ' + ($c -join ', ') }
    return 'no A/AAAA records'
}
function Test-Query([string]$name, [string]$server, [switch]$Tcp) {
    $q = @{ Name = $name; Type = 'A'; DnsOnly = $true; NoHostsFile = $true; QuickTimeout = $true; ErrorAction = 'Stop' }
    if ($server) { $q.Server = $server }
    if ($Tcp) { $q.TcpOnly = $true }
    try { return Format-Answer (Resolve-DnsName @q) }
    catch { return 'FAIL ' + $_.Exception.Message }
}

$lines.Add("DraftHorse DNS snapshot  $(Get-Date -Format o)")
$lines.Add("Computer: $env:COMPUTERNAME   User: $env:USERDOMAIN\$env:USERNAME")
$lines.Add("Hosts: $($HostNames -join ', ')")

# 1 -------------------------------------------------------------------------
Add-Section '1. Adapters that are up, and every DNS server they use'
$up = @(Get-NetAdapter -ErrorAction SilentlyContinue | Where-Object Status -eq 'Up')
Add-Out ($up | Select-Object Name, InterfaceDescription, ifIndex, MacAddress, LinkSpeed)
$dnsCfg = @(Get-DnsClientServerAddress -ErrorAction SilentlyContinue |
    Where-Object { $up.ifIndex -contains $_.InterfaceIndex -and $_.ServerAddresses })
Add-Out ($dnsCfg | Select-Object InterfaceAlias, InterfaceIndex,
    @{ n = 'Family'; e = { if ($_.AddressFamily -eq 2) { 'IPv4' } else { 'IPv6' } } },
    @{ n = 'Servers'; e = { $_.ServerAddresses -join ', ' } })
$lines.Add('Connection-specific suffixes / registration:')
Add-Out (Get-DnsClient -ErrorAction SilentlyContinue |
    Where-Object { $up.ifIndex -contains $_.InterfaceIndex } |
    Select-Object InterfaceAlias, ConnectionSpecificSuffix, RegisterThisConnectionsAddress)
$lines.Add('IPv4 routes to 0.0.0.0/0 (which adapter wins):')
Add-Out (Get-NetRoute -DestinationPrefix '0.0.0.0/0' -ErrorAction SilentlyContinue |
    Select-Object InterfaceAlias, NextHop, RouteMetric, InterfaceMetric)
$servers = @($dnsCfg | ForEach-Object { $_.ServerAddresses } | Select-Object -Unique)
$lines.Add('VPN / DNS-intercepting clients (GlobalProtect, etc.):')
Add-Out (Get-Service -Name PanGPS, 'ekrn', 'SentinelAgent' -ErrorAction SilentlyContinue |
    Select-Object Name, DisplayName, Status)

# 2 -------------------------------------------------------------------------
Add-Section '2. Windows DNS Client cache entries for Google names (TTL in seconds)'
$cache = @(Get-DnsClientCache -ErrorAction SilentlyContinue |
    Where-Object { $_.Entry -match 'google' -or $_.Name -match 'google' })
Add-Out ($cache | Select-Object Entry, Name, Type, Status, Section, TimeToLive, Data)
$lines.Add('Status other than Success (e.g. NotExist / NoRecords) on oauth2.googleapis.com is the')
$lines.Add('cached negative answer. Its TTL says how long it will stay without a flush.')

# 3 -------------------------------------------------------------------------
Add-Section '3. System resolver (cache + all adapters; the path DraftHorse uses)'
foreach ($h in $HostNames) {
    try { $r = Format-Answer (Resolve-DnsName -Name $h -ErrorAction Stop) }
    catch { $r = 'FAIL ' + $_.Exception.Message }
    try { $c = Format-Answer (Resolve-DnsName -Name $h -CacheOnly -ErrorAction Stop) }
    catch { $c = '(not in cache, or cached as not-found; see section 2)' }
    $lines.Add(("{0,-26} system: {1}" -f $h, $r))
    $lines.Add(("{0,-26} cache : {1}" -f '', $c))
}

# 4 -------------------------------------------------------------------------
Add-Section '4. Direct query to each configured DNS server (no cache, no hosts file)'
if ($servers.Count -eq 0) { $lines.Add('(no DNS servers on any connected adapter)') }
foreach ($s in $servers) {
    foreach ($h in $HostNames) {
        $lines.Add(("{0,-28} {1,-26} {2}" -f $s, $h, (Test-Query $h $s)))
    }
}
$lines.Add('nslookup, for comparison (also bypasses the cache):')
foreach ($s in $servers) {
    # cmd /c: nslookup writes "Non-authoritative answer" to stderr, which
    # Windows PowerShell 5.1 turns into a NativeCommandError record.
    $out = (cmd.exe /c "nslookup.exe $($HostNames[0]) $s 2>&1" | Out-String).Trim()
    $lines.Add("--- nslookup $($HostNames[0]) $s")
    $lines.Add($out)
}

# 5 -------------------------------------------------------------------------
Add-Section '5. Public resolvers over UDP and TCP (an NXDOMAIN here = DNS interception)'
foreach ($s in @('8.8.8.8', '1.1.1.1')) {
    $lines.Add(("{0,-10} UDP {1}" -f $s, (Test-Query $HostNames[0] $s)))
    $lines.Add(("{0,-10} TCP {1}" -f $s, (Test-Query $HostNames[0] $s -Tcp)))
}
$lines.Add('Google never answers NXDOMAIN for oauth2.googleapis.com. If 8.8.8.8 does here,')
$lines.Add('something on the path (firewall DNS filter / DNS proxy, or endpoint security) is')
$lines.Add('answering in its place. UDP-only failures point at a port-53 redirect.')

# 6 -------------------------------------------------------------------------
Add-Section '6. DNS Client Operational events naming these hosts (last 6 hours)'
$logName = 'Microsoft-Windows-DNS-Client/Operational'
$logInfo = Get-WinEvent -ListLog $logName -ErrorAction SilentlyContinue
if (-not $logInfo -or -not $logInfo.IsEnabled) {
    $lines.Add('Log is DISABLED. Enable it once (elevated) so the next failure is recorded:')
    $lines.Add("  wevtutil sl $logName /e:true /ms:52428800")
} else {
    $pattern = ($HostNames | ForEach-Object { [regex]::Escape($_) }) -join '|'
    $ev = @(Get-WinEvent -FilterHashtable @{ LogName = $logName; StartTime = (Get-Date).AddHours(-6) } -MaxEvents 20000 -ErrorAction SilentlyContinue |
        Where-Object { $_.Message -match $pattern -and ($_.Message -match '9003|9501|NXDOMAIN|does not exist|failed' -or $_.Id -in 3008, 3011, 3020) } |
        Select-Object -First 200)
    if ($ev.Count -eq 0) { $lines.Add('(no matching events)') }
    foreach ($e in $ev) {
        $lines.Add(("{0:yyyy-MM-dd HH:mm:ss} id={1}  {2}" -f $e.TimeCreated, $e.Id, (($e.Message -replace '\s+', ' ').Trim())))
    }
    $lines.Add('Look for a "response from server X ... status 9003" line: X is the server')
    $lines.Add('that said the name does not exist (9003 = DNS_ERROR_RCODE_NAME_ERROR).')
}

# 7 -------------------------------------------------------------------------
Add-Section '7. Negative-cache settings and DraftHorse app.log dns lines'
$p = 'HKLM:\SYSTEM\CurrentControlSet\Services\Dnscache\Parameters'
Add-Out (Get-ItemProperty -Path $p -ErrorAction SilentlyContinue |
    Select-Object MaxNegativeCacheTtl, MaxCacheTtl, NegativeCacheTime, NegativeSOACacheTime)
$lines.Add('(blank = Windows default: negative answers cached up to 900 s / 15 min)')
$pol = 'HKLM:\SOFTWARE\Policies\Microsoft\Windows NT\DNSClient'
Add-Out (Get-ItemProperty -Path $pol -ErrorAction SilentlyContinue |
    Select-Object DisableSmartNameResolution, DisableParallelAandAAAA, EnableMulticast)
$appLog = Join-Path $env:APPDATA 'DraftHorse\app.log'
if (Test-Path $appLog) {
    $dnsLines = @(Select-String -Path $appLog -Pattern 'dns:|no such host' -ErrorAction SilentlyContinue |
        Select-Object -Last 60 | ForEach-Object { $_.Line })
    if ($dnsLines.Count -eq 0) { $lines.Add('(no dns lines in app.log)') } else { $dnsLines | ForEach-Object { $lines.Add($_) } }
} else {
    $lines.Add("app.log not found at $appLog (run as the user who runs DraftHorse)")
}
$lines.Add('Security products registered with Windows Security Center:')
Add-Out (Get-CimInstance -Namespace root/SecurityCenter2 -ClassName AntiVirusProduct -ErrorAction SilentlyContinue |
    Select-Object displayName, productState)

$lines.Add('')
$lines.Add('End of report. Now it is safe to run ipconfig /flushdns.')
$lines | Set-Content -Path $report -Encoding UTF8
Write-Host "Report written to: $report"
