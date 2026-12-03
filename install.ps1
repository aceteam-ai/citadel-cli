# Citadel CLI Installer for Windows
# Usage: irm https://get.aceteam.ai/citadel.ps1 | iex
#
# Or download and run:
#   Invoke-WebRequest -Uri https://get.aceteam.ai/citadel.ps1 -OutFile citadel.ps1
#   .\citadel.ps1
#
# Canonical source: scripts/citadel.ps1 (this root copy is kept for backwards compatibility)

param(
    [string]$Version = "latest",
    [string]$InstallDir = "$env:LOCALAPPDATA\Citadel",
    [switch]$AddToPath = $true,
    [switch]$Force = $false
)

$ErrorActionPreference = "Stop"


# This public key must stay in sync with internal/releasesig.
function Get-SignedArchiveHash([string]$ReleaseBase, [string]$ReleaseTag, [string]$ArchiveName, [string]$WorkDir) {
    $openssl = Get-Command openssl -ErrorAction SilentlyContinue
    if (-not $openssl) { throw "OpenSSL with Ed25519 support is required to verify releases." }
    $checksumsPath = Join-Path $WorkDir "checksums.txt"
    $signaturePath = Join-Path $WorkDir "checksums.txt.sig"
    Invoke-WebRequest -Uri "$ReleaseBase/checksums.txt" -OutFile $checksumsPath -UseBasicParsing
    Invoke-WebRequest -Uri "$ReleaseBase/checksums.txt.sig" -OutFile $signaturePath -UseBasicParsing
    $checksums = [IO.File]::ReadAllBytes($checksumsPath)
    $envelopeBytes = [IO.File]::ReadAllBytes($signaturePath)
    if ($checksums.Length -eq 0 -or $checksums.Length -gt 65536 -or
        $envelopeBytes.Length -eq 0 -or $envelopeBytes.Length -gt 4096) {
        throw "Release signature or checksum manifest has an invalid size."
    }
    $envelope = [Text.Encoding]::UTF8.GetString($envelopeBytes) | ConvertFrom-Json
    $fields = @($envelope.PSObject.Properties.Name | Sort-Object)
    if ($fields.Count -ne 3 -or ($fields -join ",") -cne "key_id,sig,v" -or
        $envelope.v -ne 1 -or $envelope.key_id -cne "acc280898c1b8791") {
        throw "Release signature has an invalid format or key."
    }
    try { $sig = [Convert]::FromBase64String($envelope.sig) }
    catch { throw "Release signature is not valid base64." }
    if ($sig.Length -ne 64) { throw "Release signature has an invalid length." }
    $rawSigPath = Join-Path $WorkDir "signature.raw"
    [IO.File]::WriteAllBytes($rawSigPath, $sig)
    $pubPath = Join-Path $WorkDir "release-public.pem"
    $pem = "-----BEGIN PUBLIC KEY-----" + [Environment]::NewLine +
        "MCowBQYDK2VwAyEArTLR1+BJtYKtxOJJan2OUod9xZNl9F3nbPyAf0np0n8=" + [Environment]::NewLine +
        "-----END PUBLIC KEY-----" + [Environment]::NewLine
    [IO.File]::WriteAllText($pubPath, $pem, [Text.Encoding]::ASCII)
    & $openssl.Source pkeyutl -verify -pubin -inkey $pubPath -rawin -in $checksumsPath -sigfile $rawSigPath | Out-Null
    if ($LASTEXITCODE -ne 0) { throw "Release signature verification failed." }

    $text = [Text.Encoding]::UTF8.GetString($checksums)
    if (-not $text.EndsWith("`n")) { throw "Signed checksum manifest is malformed." }
    $seen = @{}
    $expected = $null
    foreach ($line in $text.Substring(0, $text.Length - 1).Split("`n")) {
        if ($line -cnotmatch '^([0-9a-f]{64}) [ *]([A-Za-z0-9._-]+)$') {
            throw "Signed checksum manifest is malformed."
        }
        $digest = $Matches[1]
        $name = $Matches[2]
        if (-not $name.StartsWith("citadel_${ReleaseTag}_", [StringComparison]::Ordinal) -or $seen.ContainsKey($name)) {
            throw "Signed checksum manifest does not match this release."
        }
        $seen[$name] = $true
        if ($name -ceq $ArchiveName) { $expected = $digest }
    }
    if (-not $expected) { throw "Signed checksum manifest has no matching archive." }
    return $expected
}

# Colors for output
function Write-ColorOutput($ForegroundColor, $Message) {
    $fc = $host.UI.RawUI.ForegroundColor
    $host.UI.RawUI.ForegroundColor = $ForegroundColor
    Write-Output $Message
    $host.UI.RawUI.ForegroundColor = $fc
}

function Write-Info($Message) {
    Write-ColorOutput Cyan "==> $Message"
}

function Write-Success($Message) {
    Write-ColorOutput Green "[OK] $Message"
}

function Write-Error($Message) {
    Write-ColorOutput Red "[ERROR] $Message"
}

function Write-Warning($Message) {
    Write-ColorOutput Yellow "[WARN] $Message"
}

# Banner
Write-Host ""
Write-ColorOutput Cyan "+========================================+"
Write-ColorOutput Cyan "|   Citadel CLI Installer for Windows    |"
Write-ColorOutput Cyan "+========================================+"
Write-Host ""

# Detect architecture
$arch = if ($env:PROCESSOR_ARCHITECTURE -eq "ARM64") {
    "arm64"
} elseif ([Environment]::Is64BitOperatingSystem) {
    "amd64"
} else {
    Write-Error "32-bit Windows is not supported"
    exit 1
}

Write-Info "Detected architecture: windows_$arch"

# Check for existing installation
$existingCitadel = Get-Command citadel -ErrorAction SilentlyContinue
if ($existingCitadel -and -not $Force) {
    Write-Warning "Citadel is already installed at: $($existingCitadel.Source)"
    Write-Host ""
    Write-Host "To reinstall, run with -Force flag:"
    Write-Host "  iwr -useb <url> | iex -Force"
    Write-Host ""
    $continue = Read-Host "Continue anyway? (y/N)"
    if ($continue -ne 'y' -and $continue -ne 'Y') {
        Write-Info "Installation cancelled"
        exit 0
    }
}

# Determine version to install
if ($Version -eq "latest") {
    Write-Info "Fetching latest release version..."
    try {
        $latestRelease = Invoke-RestMethod -Uri "https://api.github.com/repos/aceteam-ai/citadel-cli/releases/latest"
        $Version = $latestRelease.tag_name
        Write-Success "Latest version: $Version"
    } catch {
        Write-Error "Failed to fetch latest release version"
        Write-Error $_.Exception.Message
        exit 1
    }
} else {
    Write-Info "Installing version: $Version"
}

# Construct download URL
if ($Version -cnotmatch '^v[0-9]+\.[0-9]+\.[0-9]+(-[0-9A-Za-z.-]+)?$') {
    throw "Invalid release version."
}
$releaseBase = "https://github.com/aceteam-ai/citadel-cli/releases/download/$Version"
$archiveName = "citadel_${Version}_windows_${arch}.zip"
$downloadUrl = "$releaseBase/$archiveName"
Write-Info "Download URL: $downloadUrl"

# Create temporary directory
$tempDir = Join-Path $env:TEMP "citadel-install-$(Get-Random)"
New-Item -ItemType Directory -Path $tempDir | Out-Null
Write-Info "Using temp directory: $tempDir"

try {
    # Authenticate the manifest before downloading or extracting the archive.
    $expectedHash = Get-SignedArchiveHash $releaseBase $Version $archiveName $tempDir

    # Download release
    $zipPath = Join-Path $tempDir "citadel.zip"
    Write-Info "Downloading Citadel CLI..."

    try {
        Invoke-WebRequest -Uri $downloadUrl -OutFile $zipPath -UseBasicParsing
        $actualHash = (Get-FileHash -Path $zipPath -Algorithm SHA256).Hash.ToLowerInvariant()
        if ($actualHash -cne $expectedHash) { throw "Archive checksum verification failed." }
        Write-Success "Downloaded and verified"
    } catch {
        Write-Error "Failed to download from $downloadUrl"
        Write-Error $_.Exception.Message
        Write-Host ""
        Write-Host "Possible issues:"
        Write-Host "  - Version $Version does not exist"
        Write-Host "  - Network connection problem"
        Write-Host "  - GitHub is unreachable"
        Write-Host ""
        Write-Host "Check available releases at:"
        Write-Host "  https://github.com/aceteam-ai/citadel-cli/releases"
        exit 1
    }

    # Extract archive
    Write-Info "Extracting archive..."
    $extractPath = Join-Path $tempDir "extracted"
    Expand-Archive -Path $zipPath -DestinationPath $extractPath -Force

    # Find the citadel.exe in extracted files
    $citadelExe = Get-ChildItem -Path $extractPath -Filter "citadel.exe" -Recurse | Select-Object -First 1

    if (-not $citadelExe) {
        Write-Error "citadel.exe not found in downloaded archive"
        exit 1
    }

    Write-Success "Extracted successfully"

    # Create install directory
    Write-Info "Installing to: $InstallDir"
    $createdInstallDir = $false
    if (-not (Test-Path $InstallDir)) {
        $createdInstallDir = $true
        New-Item -ItemType Directory -Path $InstallDir -Force | Out-Null
    }

    # Copy binary
    $targetPath = Join-Path $InstallDir "citadel.exe"
    Copy-Item -Path $citadelExe.FullName -Destination $targetPath -Force
    Write-Success "Installed citadel.exe"

    # From an elevated shell, new files are owned by BUILTIN\Administrators.
    # Self-update requires the binary owner to be the user running the worker,
    # so hand ownership to the invoking user (same SID elevated or not).
    # Only for a per-user install: handing a machine-wide location such as
    # Program Files to one account would let it rewrite a shared binary's ACL.
    $perUser = ([System.IO.Path]::GetFullPath($InstallDir)).TrimEnd('\').StartsWith(([System.IO.Path]::GetFullPath($env:LOCALAPPDATA)).TrimEnd('\') + '\', [System.StringComparison]::OrdinalIgnoreCase)
    if (-not $perUser) {
        Write-Warning "Install dir is outside your profile; leaving its owner unchanged. Self-update needs citadel.exe owned by the account that runs it."
    } else {
        try {
            $userSid = [System.Security.Principal.WindowsIdentity]::GetCurrent().User
            $toFix = @($targetPath)
            if ($createdInstallDir) { $toFix += $InstallDir }
            foreach ($p in $toFix) {
                $acl = Get-Acl -Path $p
                $owner = $acl.GetOwner([System.Security.Principal.SecurityIdentifier])
                if ($owner.Value -ne $userSid.Value) {
                    $acl.SetOwner($userSid)
                    Set-Acl -Path $p -AclObject $acl
                }
            }
        } catch {
            Write-Warning "Could not set the owner of the installed files to your account: $_"
            Write-Host "  Self-update will be refused until this is fixed. From an elevated PowerShell run:"
            Write-Host "    icacls `"$targetPath`" /setowner `"$env:USERDOMAIN\$env:USERNAME`""
        }
    }

    # Verify installation
    $installedVersion = & $targetPath version 2>&1
    if ($LASTEXITCODE -eq 0) {
        Write-Success "Verified installation: $installedVersion"
    } else {
        Write-Warning "Installation completed but version check failed"
    }

    # Add to PATH if requested
    if ($AddToPath) {
        $userPath = [Environment]::GetEnvironmentVariable("Path", "User")

        if ($userPath -notlike "*$InstallDir*") {
            Write-Info "Adding to user PATH..."

            $newPath = if ($userPath) {
                "$userPath;$InstallDir"
            } else {
                $InstallDir
            }

            [Environment]::SetEnvironmentVariable("Path", $newPath, "User")

            # Update current session
            $env:Path = "$env:Path;$InstallDir"

            Write-Success "Added to PATH (restart shell to apply)"
        } else {
            Write-Info "Already in PATH"
        }
    }

} finally {
    # Cleanup
    Write-Info "Cleaning up temporary files..."
    Remove-Item -Path $tempDir -Recurse -Force -ErrorAction SilentlyContinue
}

# Success message
Write-Host ""
Write-Success "Citadel CLI installation complete!"
Write-Host ""
Write-Host "Installation location: $InstallDir"
Write-Host ""
Write-Host "Next steps:"
Write-Host "  1. Restart your terminal (or run: refreshenv)"
Write-Host "  2. Verify installation: citadel version"
Write-Host "  3. Get help: citadel --help"
Write-Host ""
Write-Host "To use local mode (no admin needed):"
Write-Host "  - Double-click citadel.exe in $InstallDir, or run: citadel local setup"
Write-Host ""
Write-Host "To connect this PC to AceTeam (no admin needed):"
Write-Host "  - On the setup page, click Connect under Connect this PC to AceTeam."
Write-Host "  - Approve the code, then choose Keep this PC available to AceTeam."
Write-Host ""
Write-Host "Documentation: https://github.com/aceteam-ai/citadel-cli"
Write-Host ""
