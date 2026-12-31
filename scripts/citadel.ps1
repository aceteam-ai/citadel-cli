# Citadel CLI Installer for Windows
#
# Usage: irm https://get.aceteam.ai/citadel.ps1 | iex
#
# Or download and run:
#   Invoke-WebRequest -Uri https://get.aceteam.ai/citadel.ps1 -OutFile citadel.ps1
#   .\citadel.ps1

# -MachineWide installs to %ProgramFiles%\Citadel with an admin-only ACL
# instead of the default %LOCALAPPDATA%\Citadel, and is what 'citadel up'
# (machine-wide TUN mode, citadel #709) requires: its embedded wintun.dll can
# only be loaded from the directory the running exe lives in, so that
# directory must not be writable by a non-administrator, or a local user
# could plant a DLL that loads into citadel's elevated process. 'citadel
# login' works from EITHER install location -- it needs no driver.
param(
    [string]$Version = "latest",
    [string]$InstallDir = "$env:LOCALAPPDATA\Citadel",
    [switch]$AddToPath = $true,
    [switch]$Force = $false,
    [switch]$MachineWide = $false
)

$ErrorActionPreference = "Stop"

# Only move the default install location for -MachineWide when the caller
# didn't already pass an explicit -InstallDir.
if ($MachineWide -and -not $PSBoundParameters.ContainsKey('InstallDir')) {
    $InstallDir = "$env:ProgramFiles\Citadel"
}

if ($MachineWide) {
    $currentPrincipal = New-Object Security.Principal.WindowsPrincipal([Security.Principal.WindowsIdentity]::GetCurrent())
    if (-not $currentPrincipal.IsInRole([Security.Principal.WindowsBuiltInRole]::Administrator)) {
        Write-Host ""
        Write-Host "-MachineWide needs an elevated (Administrator) PowerShell session:" -ForegroundColor Red
        Write-Host "  it writes to $InstallDir and locks its ACL down to admins only," -ForegroundColor Red
        Write-Host "  which a non-admin session cannot do." -ForegroundColor Red
        Write-Host ""
        Write-Host "Re-run from 'Run as Administrator', or drop -MachineWide to install" -ForegroundColor Yellow
        Write-Host "unprivileged to $env:LOCALAPPDATA\Citadel (citadel login only)." -ForegroundColor Yellow
        exit 1
    }
}


# Ed25519 verification for Windows PowerShell 5.1. Only the compiled release
# public key is accepted; all arithmetic is over the RFC 8032 Edwards curve.
Add-Type -AssemblyName System.Numerics
$script:EdPrime = [System.Numerics.BigInteger]::Pow([System.Numerics.BigInteger]2, 255) - 19
$script:EdOrder = [System.Numerics.BigInteger]::Pow([System.Numerics.BigInteger]2, 252) + [System.Numerics.BigInteger]::Parse('27742317777372353535851937790883648493')
$script:EdD = $null
$script:EdRootMinusOne = $null

function Ed-Mod([System.Numerics.BigInteger]$Value) {
    $result = $Value % $script:EdPrime
    if ($result.Sign -lt 0) { $result += $script:EdPrime }
    return $result
}

function Ed-Int([byte[]]$Bytes) {
    # BigInteger's byte-array constructor is signed little endian.
    $unsigned = New-Object byte[] ($Bytes.Length + 1)
    [Array]::Copy($Bytes, $unsigned, $Bytes.Length)
    return [System.Numerics.BigInteger]::new($unsigned)
}

function Ed-Point([byte[]]$Encoded) {
    if ($Encoded.Length -ne 32) { return $null }
    $raw = [byte[]]$Encoded.Clone()
    $sign = $raw[31] -shr 7
    $raw[31] = $raw[31] -band 127
    $y = Ed-Int $raw
    if ($y -ge $script:EdPrime) { return $null }
    $y2 = Ed-Mod ($y * $y)
    $u = Ed-Mod ($y2 - 1)
    $v = Ed-Mod ($script:EdD * $y2 + 1)
    if ($v.IsZero) { return $null }
    $x2 = Ed-Mod ($u * [System.Numerics.BigInteger]::ModPow($v, $script:EdPrime - 2, $script:EdPrime))
    $x = [System.Numerics.BigInteger]::ModPow($x2, [System.Numerics.BigInteger]::Divide($script:EdPrime + 3, 8), $script:EdPrime)
    if ((Ed-Mod ($x * $x - $x2)) -ne 0) {
        $x = Ed-Mod ($x * $script:EdRootMinusOne)
    }
    if ((Ed-Mod ($x * $x - $x2)) -ne 0 -or ($x.IsZero -and $sign -ne 0)) { return $null }
    if (($x % 2) -ne $sign) { $x = $script:EdPrime - $x }
    return ,@($x, $y, [System.Numerics.BigInteger]1, (Ed-Mod ($x * $y)))
}

function Ed-Add([object[]]$First, [object[]]$Second) {
    $a = Ed-Mod (($First[1] - $First[0]) * ($Second[1] - $Second[0]))
    $b = Ed-Mod (($First[1] + $First[0]) * ($Second[1] + $Second[0]))
    $c = Ed-Mod (2 * $script:EdD * $First[3] * $Second[3])
    $d = Ed-Mod (2 * $First[2] * $Second[2])
    $e = Ed-Mod ($b - $a)
    $f = Ed-Mod ($d - $c)
    $g = Ed-Mod ($d + $c)
    $h = Ed-Mod ($b + $a)
    return ,@((Ed-Mod ($e * $f)), (Ed-Mod ($g * $h)), (Ed-Mod ($f * $g)), (Ed-Mod ($e * $h)))
}

function Ed-Double([object[]]$Point) {
    $a = Ed-Mod ($Point[0] * $Point[0])
    $b = Ed-Mod ($Point[1] * $Point[1])
    $c = Ed-Mod (2 * $Point[2] * $Point[2])
    $d = Ed-Mod (-$a)
    $e = Ed-Mod (($Point[0] + $Point[1]) * ($Point[0] + $Point[1]) - $a - $b)
    $g = Ed-Mod ($d + $b)
    $f = Ed-Mod ($g - $c)
    $h = Ed-Mod ($d - $b)
    return ,@((Ed-Mod ($e * $f)), (Ed-Mod ($g * $h)), (Ed-Mod ($f * $g)), (Ed-Mod ($e * $h)))
}

function Ed-Mul([object[]]$Point, [System.Numerics.BigInteger]$Scalar) {
    $result = @([System.Numerics.BigInteger]0, [System.Numerics.BigInteger]1, [System.Numerics.BigInteger]1, [System.Numerics.BigInteger]0)
    $addend = $Point
    while ($Scalar -gt 0) {
        if (($Scalar % 2) -ne 0) { $result = Ed-Add $result $addend }
        $addend = Ed-Double $addend
        $Scalar = [System.Numerics.BigInteger]::Divide($Scalar, 2)
    }
    return ,$result
}

function Test-Ed25519Signature([byte[]]$Message, [byte[]]$Signature, [byte[]]$PublicKey) {
    if ($Signature.Length -ne 64 -or $PublicKey.Length -ne 32) { return $false }
    $script:EdD = Ed-Mod (-121665 * [System.Numerics.BigInteger]::ModPow([System.Numerics.BigInteger]121666, $script:EdPrime - 2, $script:EdPrime))
    $script:EdRootMinusOne = [System.Numerics.BigInteger]::ModPow([System.Numerics.BigInteger]2, [System.Numerics.BigInteger]::Divide($script:EdPrime - 1, 4), $script:EdPrime)
    $rBytes = [byte[]]$Signature[0..31]
    $sBytes = [byte[]]$Signature[32..63]
    $s = Ed-Int $sBytes
    if ($s -ge $script:EdOrder) { return $false }
    $r = Ed-Point $rBytes
    $a = Ed-Point $PublicKey
    if ($null -eq $r -or $null -eq $a) { return $false }
    $inputBytes = New-Object byte[] (64 + $Message.Length)
    [Array]::Copy($rBytes, 0, $inputBytes, 0, 32)
    [Array]::Copy($PublicKey, 0, $inputBytes, 32, 32)
    [Array]::Copy($Message, 0, $inputBytes, 64, $Message.Length)
    $sha = [Security.Cryptography.SHA512]::Create()
    try { $h = (Ed-Int ($sha.ComputeHash($inputBytes))) % $script:EdOrder }
    finally { $sha.Dispose() }
    $baseX = [System.Numerics.BigInteger]::Parse('15112221349535400772501151409588531511454012693041857206046113283949847762202')
    $baseY = [System.Numerics.BigInteger]::Parse('46316835694926478169428394003475163141307993866256225615783033603165251855960')
    $base = @($baseX, $baseY, [System.Numerics.BigInteger]1, (Ed-Mod ($baseX * $baseY)))
    $left = Ed-Mul $base $s
    $right = Ed-Add $r (Ed-Mul $a $h)
    return ((Ed-Mod ($left[0] * $right[2] - $right[0] * $left[2])) -eq 0 -and
            (Ed-Mod ($left[1] * $right[2] - $right[1] * $left[2])) -eq 0)
}

# BEGIN RELEASE KEYS: key id to raw Ed25519 public key. This set must equal
# trustedKeys in internal/releasesig. A rotation lists both keys until the old
# one retires.
function Get-ReleasePublicKey([string]$KeyId) {
    switch -CaseSensitive ($KeyId) {
        'acc280898c1b8791' { return 'rTLR1+BJtYKtxOJJan2OUod9xZNl9F3nbPyAf0np0n8=' }
    }
    return $null
}
# END RELEASE KEYS

function Get-SignedArchiveHash([string]$ReleaseBase, [string]$ReleaseTag, [string]$ArchiveName, [string]$WorkDir) {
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
    $envelope = [Text.Encoding]::UTF8.GetString($envelopeBytes)
    if (-not ($envelope -cmatch '^\{"v":1,"key_id":"([0-9a-f]{16})","sig":"([A-Za-z0-9+/=]+)"\}\r?\n?$')) {
        throw "Release signature has an invalid format."
    }
    $keyId = $Matches[1]
    $sigText = $Matches[2]
    $publicKeyText = Get-ReleasePublicKey $keyId
    if (-not $publicKeyText) { throw "Release signature key is not trusted." }
    try { $sig = [Convert]::FromBase64String($sigText) }
    catch { throw "Release signature is not valid base64." }
    if ($sig.Length -ne 64) { throw "Release signature has an invalid length." }
    $publicKey = [Convert]::FromBase64String($publicKeyText)
    if (-not (Test-Ed25519Signature $checksums $sig $publicKey)) {
        throw "Release signature verification failed."
    }

    $text = [Text.Encoding]::UTF8.GetString($checksums)
    if (-not $text.EndsWith("`n")) { throw "Signed checksum manifest is malformed." }
    $seen = @{}
    $expected = $null
    foreach ($line in $text.Substring(0, $text.Length - 1).Split("`n")) {
        if (-not ($line -cmatch '^([0-9a-f]{64}) [ *]([A-Za-z0-9._-]+)$')) {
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
Write-ColorOutput Cyan "|   Citadel CLI Installer for Windows   |"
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
    Write-Host "  irm https://get.aceteam.ai/citadel.ps1 | iex -Force"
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
    $actualHash = (Get-FileHash -Path $zipPath -Algorithm SHA256).Hash.ToLowerInvariant()
    if ($actualHash -cne $expectedHash) { throw "Archive checksum mismatch." }
    Write-Success "Downloaded and verified"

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
    # so hand a per-user install to the invoking user (same SID elevated or
    # not). Never for -MachineWide: that directory deliberately stays
    # Administrators-owned (see below).
    if (-not $MachineWide) {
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
    }

    # Lock the install directory down to admins-only. This is what makes
    # machine-wide mode's embedded-driver loading safe (citadel #709): the
    # wintun.dll citadel extracts at 'citadel up' time can only be loaded
    # from this same directory, and 'citadel up' refuses to load anything
    # from a directory a non-administrator could write to (see
    # docs/machine-wide-tun.md). icacls SIDs are used instead of names so
    # this works on non-English Windows too.
    if ($MachineWide) {
        Write-Info "Restricting $InstallDir to administrators..."
        # Passed as a plain array element (not manually quoted): PowerShell's
        # native-command argument marshaling already quotes an element
        # containing spaces, and doing it ourselves as well would hand icacls
        # a path with literal quote characters baked in.
        $icaclsArgs = @(
            $InstallDir, "/inheritance:r",
            "/grant:r", "*S-1-5-18:(OI)(CI)F",     # NT AUTHORITY\SYSTEM: Full Control
            "/grant:r", "*S-1-5-32-544:(OI)(CI)F", # BUILTIN\Administrators: Full Control
            "/grant:r", "*S-1-5-32-545:(OI)(CI)RX" # BUILTIN\Users: Read & Execute (citadel login/status stay runnable unprivileged)
        )
        $icaclsResult = & icacls @icaclsArgs 2>&1
        if ($LASTEXITCODE -ne 0) {
            Write-Error "Failed to lock down $InstallDir -- machine-wide mode ('citadel up') would refuse to load its driver from here."
            Write-Error "$icaclsResult"
            exit 1
        }

        # /grant above sets the DACL but never reassigns ownership -- an
        # object's owner keeps implicit WRITE_DAC/READ_CONTROL over its own
        # permissions regardless of what the DACL says, so a non-admin owner
        # could still re-DACL this directory later even with the grants
        # above in place. citadel's ACL check now asserts the owner itself
        # is admin-like, independent of the DACL (issue #789,
        # ownerNotAdminLike in internal/network/acl.go) -- set it explicitly
        # so that check passes durably rather than by accident of whichever
        # SID an elevated mkdir happened to assign.
        $ownerResult = & icacls $InstallDir /setowner "*S-1-5-32-544" 2>&1
        if ($LASTEXITCODE -ne 0) {
            Write-Error "Failed to set owner of $InstallDir to Administrators -- machine-wide mode ('citadel up') would refuse to load its driver from here."
            Write-Error "$ownerResult"
            exit 1
        }

        Write-Success "Locked $InstallDir to SYSTEM + Administrators (Users: read & execute only)"
    }

    # Verify installation
    $installedVersion = & $targetPath version 2>&1
    if ($LASTEXITCODE -eq 0) {
        Write-Success "Verified installation: $installedVersion"
    } else {
        Write-Warning "Installation completed but version check failed"
    }

    # Add to PATH if requested. A machine-wide install goes on the Machine
    # PATH (visible to every user and to services); the default unprivileged
    # install stays on the User PATH, as before.
    if ($AddToPath) {
        $pathScope = if ($MachineWide) { "Machine" } else { "User" }
        $existingPath = [Environment]::GetEnvironmentVariable("Path", $pathScope)

        if ($existingPath -notlike "*$InstallDir*") {
            Write-Info "Adding to $pathScope PATH..."

            $newPath = if ($existingPath) {
                "$existingPath;$InstallDir"
            } else {
                $InstallDir
            }

            [Environment]::SetEnvironmentVariable("Path", $newPath, $pathScope)

            # Update current session
            $env:Path = "$env:Path;$InstallDir"

            Write-Success "Added to $pathScope PATH (restart shell to apply)"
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
if ($MachineWide) {
    Write-Host "This is a machine-wide install: 'citadel up' (puts the whole machine on"
    Write-Host "the network, not just citadel itself) can run from here. From an elevated"
    Write-Host "(Administrator) PowerShell, run: citadel up"
} else {
    Write-Host "To use local mode or connect this PC (no admin needed):"
    Write-Host "  - Double-click citadel.exe in $InstallDir, or run: citadel local setup"
    Write-Host "  - To connect it, click Connect under Connect this PC to AceTeam."
    Write-Host "  - Approve the code, then choose Keep this PC available to AceTeam."
}
Write-Host ""
Write-Host "Documentation: https://github.com/aceteam-ai/citadel-cli"
Write-Host ""
