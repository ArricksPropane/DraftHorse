#Requires -Version 5.1
<#
.SYNOPSIS
  One-time: generate the Arrick's Propane self-signed code-signing certificate
  and export everything the pipeline and the fleet need.

.DESCRIPTION
  Run ONCE, on any Windows machine, as the person who will own the key.
  Produces these files in the current directory:

    DraftHorse-signing.pfx      private key, password-protected. ARCHIVE THIS
                                OFFLINE with the release archive; anyone with
                                it + the password can sign as Arrick's Propane
                                for every machine that trusts the cert.
    DraftHorse-signing.cer      PUBLIC certificate — safe to distribute; what
                                trust-signing-cert.ps1 installs on each fleet
                                machine via ScreenConnect.

  Do NOT put the PFX or its password in GitHub secrets. Signing happens only
  on the admin machine (sign-release.ps1); the CI self-sign path that used
  secrets was removed on 2026-08-28.

  The certificate is then REMOVED from this machine's store: after this script
  the private key exists only inside the PFX. Deliberate — no stray exportable
  key left on whichever PC happened to run this.

  Trust model: self-signed. Only machines where trust-signing-cert.ps1 has run
  trust it — that is the point (fleet-only blast radius, no CA, no renewals
  for 10 years). SmartScreen reputation is NOT provided by any self-signed
  cert; the once-per-machine "More info → Run anyway" on downloaded installers
  remains, which is acceptable for ScreenConnect-driven installs.
#>
[CmdletBinding()]
param(
    [string]$Subject = "CN=Arrick's Propane",
    [int]$ValidYears = 10
)
Set-StrictMode -Version Latest
$ErrorActionPreference = 'Stop'

$pwd1 = Read-Host -AsSecureString -Prompt 'Choose a PFX password (store it offline with the PFX)'
$pwd2 = Read-Host -AsSecureString -Prompt 'Confirm the password'
$p1 = [Runtime.InteropServices.Marshal]::PtrToStringAuto([Runtime.InteropServices.Marshal]::SecureStringToBSTR($pwd1))
$p2 = [Runtime.InteropServices.Marshal]::PtrToStringAuto([Runtime.InteropServices.Marshal]::SecureStringToBSTR($pwd2))
if ($p1 -ne $p2) { throw 'Passwords do not match.' }
if ($p1.Length -lt 12) { throw 'Use at least 12 characters — this password protects the signing key.' }

Write-Host "Generating $Subject (RSA 3072, SHA-256, $ValidYears years)..." -ForegroundColor Cyan
$cert = New-SelfSignedCertificate `
    -Type CodeSigningCert `
    -Subject $Subject `
    -FriendlyName 'DraftHorse code signing' `
    -CertStoreLocation 'Cert:\CurrentUser\My' `
    -KeyAlgorithm RSA -KeyLength 3072 -HashAlgorithm SHA256 `
    -KeyExportPolicy Exportable `
    -KeyUsage DigitalSignature `
    -NotAfter (Get-Date).AddYears($ValidYears)

$pfx = Join-Path (Get-Location) 'DraftHorse-signing.pfx'
$cer = Join-Path (Get-Location) 'DraftHorse-signing.cer'

Export-PfxCertificate -Cert $cert -FilePath $pfx -Password $pwd1 | Out-Null
Export-Certificate    -Cert $cert -FilePath $cer | Out-Null

# Private key now lives only in the PFX. -DeleteKey is what actually removes
# the CNG key container; without it only the certificate object goes and the
# exportable key stays recoverable under %APPDATA%\Microsoft\Crypto\Keys.
Remove-Item -LiteralPath "Cert:\CurrentUser\My\$($cert.Thumbprint)" -DeleteKey -Force

Write-Host ''
Write-Host "Thumbprint: $($cert.Thumbprint)" -ForegroundColor Green
Write-Host "Expires:    $($cert.NotAfter)"   -ForegroundColor Green
Write-Host ''
Write-Host 'Next steps:' -ForegroundColor Cyan
Write-Host '  1. On the admin machine, import the PFX non-exportable (see sign-release.ps1 header).'
Write-Host '  2. Archive DraftHorse-signing.pfx + password OFFLINE (with the release archive).'
Write-Host '  3. Distribute DraftHorse-signing.cer to fleet machines with trust-signing-cert.ps1.'
Write-Host '  4. Delete DraftHorse-signing.pfx from this machine once archived and imported.'
Write-Host '  Do NOT put the PFX or password in GitHub secrets.'
