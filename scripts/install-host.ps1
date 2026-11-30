<#
.SYNOPSIS
  Install, update or remove the AgentNexus host daemon (nexusd) and terminal
  client (nexus) on Windows without a Go toolchain.

.DESCRIPTION
  Official GitHub releases are the default source. The script downloads the
  release archive, verifies its SHA-256, optionally verifies the cosign bundle
  and installs both binaries into the per-user directory. Existing host
  identity, config and native agent stores are never touched.

  Development workflow artifacts remain available with -Development; they
  require an authenticated GitHub CLI because they are not releases.

.PARAMETER Hub
  Public hub URL, for example https://nexus.example.com. Required with -Code.

.PARAMETER Code
  One-time pairing code from Hosts -> Pair a host. An existing pairing is kept
  and no new code is needed for an upgrade.

.PARAMETER Name
  Host name shown in the hub. Defaults to the computer name.

.PARAMETER Channel
  stable (default), prerelease or development.

.PARAMETER Version
  Install a specific release tag, for example v0.1.4.

.PARAMETER Development
  Use the newest successful GitHub Actions development build instead of a
  release. Requires gh auth login.

.PARAMETER NoService
  Only install the binaries; do not install the per-user scheduled task.

.PARAMETER RequireSignature
  Refuse to install unless a cosign bundle verifies successfully.

.PARAMETER AllowChecksumOnly
  Configure host auto-updates to accept checksum-only verification. This is an
  explicit weaker trust mode.

.PARAMETER Force
  Allow replacing the daemon while coding-agent runs are active. The script
  still asks for an explicit FORCE confirmation.

.PARAMETER Uninstall
  Stop the service and remove nexusd and nexus.

.PARAMETER PurgeConfig
  With -Uninstall, also remove the AgentNexus host config and pairing.
#>
[CmdletBinding()]
param(
  [string]$Hub = "",
  [string]$Code = "",
  [string]$Name = $env:COMPUTERNAME,
  [string]$Repo = "AlexanderWagnerDev/agent-nexus",
  [ValidateSet("stable", "prerelease", "development")]
  [string]$Channel = "stable",
  [string]$Version = "",
  [switch]$Development,
  [switch]$NoService,
  [switch]$RequireSignature,
  [switch]$AllowChecksumOnly,
  [switch]$Force,
  [switch]$Uninstall,
  [switch]$PurgeConfig
)

$ErrorActionPreference = "Stop"
if ($Channel -eq "development") { $Development = $true }
$Api = if ($env:NEXUS_UPDATE_API) { $env:NEXUS_UPDATE_API.TrimEnd("/") } else { "https://api.github.com" }

function Fail([string]$Message) {
  Write-Error $Message
  exit 1
}

# Windows PowerShell 5.1 turns a native command's stderr into a terminating
# error under ErrorActionPreference=Stop, even when stderr is redirected. The
# cleanup commands below fail normally on a fresh host (no task, no process);
# their stderr must not abort the installer.
function Invoke-Ignored([scriptblock]$Action) {
  $previous = $ErrorActionPreference
  $ErrorActionPreference = "Continue"
  try { & $Action 2>$null | Out-Null } catch { } finally { $ErrorActionPreference = $previous }
}

# Add the install directory to the current user's PATH exactly once. The
# registry value is written back with its original kind so existing
# REG_EXPAND_SZ entries such as %USERPROFILE% keep working.
function Add-UserPath([string]$Directory) {
  $key = [Microsoft.Win32.Registry]::CurrentUser.CreateSubKey('Environment')
  try {
    $current = [string]$key.GetValue('Path', '', [Microsoft.Win32.RegistryValueOptions]::DoNotExpandEnvironmentNames)
    $entries = @($current -split ';' | Where-Object { $_ -ne '' })
    $present = $false
    foreach ($entry in $entries) {
      if ([string]::Equals($entry.TrimEnd('\'), $Directory.TrimEnd('\'), [StringComparison]::OrdinalIgnoreCase)) {
        $present = $true
        break
      }
    }
    if ($present) {
      Write-Host "$Directory is already on the user PATH."
    } else {
      $updated = (@($entries) + $Directory) -join ';'
      $kind = [Microsoft.Win32.RegistryValueKind]::ExpandString
      try { $kind = $key.GetValueKind('Path') } catch { }
      $key.SetValue('Path', $updated, $kind)
      Write-Host "Added $Directory to the user PATH; open a new terminal to use 'nexusd' and 'nexus'."
      # Ask Explorer to refresh its environment block so terminals opened from
      # the Start menu see the new PATH without a sign-out.
      try {
        Add-Type -Namespace AgentNexus -Name Native -MemberDefinition @'
[DllImport("user32.dll", SetLastError = true, CharSet = CharSet.Unicode)]
public static extern IntPtr SendMessageTimeout(IntPtr hWnd, uint Msg, UIntPtr wParam, string lParam, uint fuFlags, uint uTimeout, out UIntPtr lpdwResult);
'@ -ErrorAction SilentlyContinue
        $result = [UIntPtr]::Zero
        [AgentNexus.Native]::SendMessageTimeout([IntPtr]0xffff, 0x1A, [UIntPtr]::Zero, "Environment", 2, 5000, [ref]$result) | Out-Null
      } catch { }
    }
  } finally {
    $key.Close()
  }
  # Make the rest of this installer session use the updated PATH too.
  $machine = [Environment]::GetEnvironmentVariable('Path', 'Machine')
  $user = [Environment]::GetEnvironmentVariable('Path', 'User')
  $env:Path = (@($machine, $user) | Where-Object { $_ }) -join ';'
}

if ($Development -and $Version) {
  Fail "-Version cannot be combined with -Development or -Channel development."
}
if ($RequireSignature -and $AllowChecksumOnly) {
  Fail "-RequireSignature and -AllowChecksumOnly contradict each other."
}
if ($Development -and $RequireSignature) {
  Fail "-RequireSignature cannot be combined with -Development or -Channel development: development artifacts are not signed."
}

function Get-Headers {
  $headers = @{ "Accept" = "application/vnd.github+json"; "User-Agent" = "AgentNexus-Installer" }
  if ($env:NEXUS_GITHUB_TOKEN) { $headers["Authorization"] = "Bearer $env:NEXUS_GITHUB_TOKEN" }
  return $headers
}

function Download-File([string]$Uri, [string]$Path) {
  $headers = @{}
  if ($env:NEXUS_GITHUB_TOKEN -and ($Uri -match '^https://api\.github\.com/' -or $Uri -match '^https://github\.com/')) {
    $headers["Authorization"] = "Bearer $env:NEXUS_GITHUB_TOKEN"
  }
  Invoke-WebRequest -Uri $Uri -OutFile $Path -Headers $headers -UseBasicParsing -TimeoutSec 300
}

# Returns $true when the asset exists, $false only for a definitive HTTP 404,
# and aborts on any other failure. A transport error must never silently fall
# back to checksum-only verification.
function Download-FileIfPresent([string]$Uri, [string]$Path) {
  try {
    Download-File $Uri $Path
    return $true
  } catch {
    $status = -1
    try {
      if ($_.Exception.Response -and $_.Exception.Response.StatusCode) {
        $status = [int]$_.Exception.Response.StatusCode
      }
    } catch { }
    if ($status -eq 404) { return $false }
    Fail "Cannot download $Uri (HTTP $status): $($_.Exception.Message)"
  }
}

# Resolves one development binary and verifies it against its adjacent
# <file>.sha256. The dev artifact ships both nexusd and nexus, so a
# "first checksum file in the tree" lookup would validate the wrong pair.
function Get-VerifiedDevBinary([string]$BaseName) {
  $file = Get-ChildItem -Path $temp -Recurse -File -Filter "$BaseName-windows-$arch.exe" | Select-Object -First 1
  if (-not $file) { Fail "The development artifact did not contain $BaseName-windows-$arch.exe." }
  $checksumPath = "$($file.FullName).sha256"
  if (-not (Test-Path $checksumPath)) { Fail "The development artifact has no SHA-256 checksum for $($file.Name)." }
  $expected = ((Get-Content $checksumPath -Raw).Trim() -split '\s+')[0].ToLowerInvariant()
  $actual = (Get-FileHash -Algorithm SHA256 -Path $file.FullName).Hash.ToLowerInvariant()
  if ($expected -ne $actual) { Fail "SHA-256 mismatch for $($file.Name)." }
  return $file
}

function Get-ReleaseTag {
  if ($Version) {
    if ($Version -notmatch '^v') { return "v$Version" }
    return $Version
  }
  $uri = if ($Channel -eq "stable") {
    "$Api/repos/$Repo/releases/latest"
  } else {
    "$Api/repos/$Repo/releases?per_page=30"
  }
  try {
    $result = Invoke-RestMethod -Uri $uri -Headers (Get-Headers) -TimeoutSec 30
  } catch {
    Fail "No published release found for the $Channel channel. Use -Development for a workflow build, or wait for the first official release."
  }
  if ($Channel -eq "stable") { return $result.tag_name }
  $release = @($result) | Where-Object { -not $_.draft -and $_.tag_name } | Select-Object -First 1
  if (-not $release) { Fail "No published release found for the $Channel channel." }
  return $release.tag_name
}

# PROCESSOR_ARCHITECTURE is always set by Windows. RuntimeInformation is only
# present with .NET Framework 4.7.1+ and returned null on some hosts, which sent
# a normal x64 machine into the default branch.
$osArch = if ($env:PROCESSOR_ARCHITEW6432) { $env:PROCESSOR_ARCHITEW6432 } else { $env:PROCESSOR_ARCHITECTURE }
$arch = switch ($osArch) {
  "AMD64" { "amd64" }
  "ARM64" { "arm64" }
  default { Fail "Unsupported Windows architecture: '$osArch' (64-bit x64 or arm64 required)" }
}

$dir = Join-Path $env:LOCALAPPDATA "AgentNexus"
$dest = Join-Path $dir "nexusd.exe"
$cli = Join-Path $dir "nexus.exe"
$taskName = "AgentNexus Host"

if ($Uninstall) {
  Invoke-Ignored { schtasks.exe /End /TN "AgentNexus Host" }
  Invoke-Ignored { taskkill.exe /F /IM nexusd.exe }
  if (Test-Path $dest) { Invoke-Ignored { & $dest service uninstall } }
  Invoke-Ignored { schtasks.exe /Delete /TN "AgentNexus Host Update" /F }
  Remove-Item -Force -ErrorAction SilentlyContinue $dest, $cli, "$dest.previous", "$cli.previous"
  Write-Host "Removed $dest and $cli"
  if ($PurgeConfig) {
    $configDir = Join-Path $env:APPDATA "AgentNexus"
    if (Test-Path $configDir) { Remove-Item -Recurse -Force $configDir }
    Write-Host "Removed AgentNexus host config at $configDir"
  } else {
    Write-Host "The AgentNexus host config and pairing were kept. Native agent data was not touched."
  }
  exit 0
}

$temp = Join-Path ([System.IO.Path]::GetTempPath()) ("agentnexus-" + [guid]::NewGuid().ToString("N"))
New-Item -ItemType Directory -Force -Path $temp | Out-Null

try {
  $version = ""
  if ($Development -or $Channel -eq "development") {
    if (-not (Get-Command gh -ErrorAction SilentlyContinue)) {
      Fail "GitHub CLI (gh) is required for -Development. Install it from https://cli.github.com and run: gh auth login"
    }
    Write-Host "Looking up the newest successful development build on $Repo..."
    $runJson = gh run list --repo $Repo --workflow dev-build.yml --branch main --status success --limit 1 --json databaseId,headSha
    if (-not $runJson -or $runJson.Trim() -eq "[]") { Fail "No successful dev-build run found." }
    $run = ($runJson | ConvertFrom-Json)[0]
    $artifact = "nexusd-windows-$arch"
    gh run download $run.databaseId --repo $Repo --name $artifact --dir $temp
    $daemon = Get-VerifiedDevBinary "nexusd"
    $client = Get-VerifiedDevBinary "nexus"
    Copy-Item $daemon.FullName (Join-Path $temp "nexusd.exe") -Force
    Copy-Item $client.FullName (Join-Path $temp "nexus.exe") -Force
    $version = "development"
  } else {
    $tag = Get-ReleaseTag
    if (-not $tag) { Fail "Could not determine a release tag." }
    $version = $tag -replace '^v', ''
    $archiveName = "agent-nexus_${version}_windows_${arch}.zip"
    $base = "https://github.com/$Repo/releases/download/$tag"
    Write-Host "Downloading $archiveName ($Channel)..."
    Download-File "$base/$archiveName" (Join-Path $temp $archiveName)
    Download-File "$base/checksums.txt" (Join-Path $temp "checksums.txt")

    $expected = $null
    foreach ($line in Get-Content (Join-Path $temp "checksums.txt")) {
      $fields = $line -split '\s+'
      if ($fields.Count -ge 2 -and $fields[1] -eq $archiveName) { $expected = $fields[0].ToLowerInvariant(); break }
    }
    if (-not $expected) { Fail "checksums.txt does not list $archiveName" }
    $actual = (Get-FileHash -Algorithm SHA256 -Path (Join-Path $temp $archiveName)).Hash.ToLowerInvariant()
    if ($expected -ne $actual) { Fail "SHA-256 mismatch for $archiveName" }

    if (Get-Command cosign -ErrorAction SilentlyContinue) {
      $bundle = Join-Path $temp "checksums.txt.sigstore.json"
      $hasBundle = Download-FileIfPresent "$base/checksums.txt.sigstore.json" $bundle
      if (-not $hasBundle) {
        if ($RequireSignature) { Fail "The release has no cosign bundle and -RequireSignature was set." }
        Write-Warning "The release has no cosign bundle; SHA-256 only."
      } else {
        & cosign verify-blob --bundle $bundle `
          --certificate-identity-regexp "^https://github.com/$Repo/.github/workflows/release.yml@refs/tags/" `
          --certificate-oidc-issuer "https://token.actions.githubusercontent.com" `
          (Join-Path $temp "checksums.txt") | Out-Null
        if ($LASTEXITCODE -ne 0) { Fail "cosign verification failed." }
        Write-Host "Checksum and cosign signature verified."
      }
    } elseif ($RequireSignature) {
      Fail "cosign is required by -RequireSignature but was not found."
    } else {
      Write-Warning "cosign is not installed; the archive was verified by SHA-256 only."
    }

    Add-Type -AssemblyName System.IO.Compression.FileSystem
    $zip = [System.IO.Compression.ZipFile]::OpenRead((Join-Path $temp $archiveName))
    try {
      foreach ($entry in $zip.Entries) {
        # Not $name: PowerShell variables are case-insensitive and overwriting
        # the -Name parameter paired the first host as "nexus.exe".
        $entryName = [System.IO.Path]::GetFileName($entry.FullName)
        if ($entry.FullName.EndsWith("/") -or ($entryName -ne "nexusd.exe" -and $entryName -ne "nexus.exe")) { continue }
        if ($entry.Length -gt 128MB) { Fail "archive entry exceeds the extraction limit" }
        [System.IO.Compression.ZipFileExtensions]::ExtractToFile($entry, (Join-Path $temp $entryName), $true)
      }
    } finally {
      $zip.Dispose()
    }
  }

  $newExe = Join-Path $temp "nexusd.exe"
  $newCli = Join-Path $temp "nexus.exe"
  if (-not (Test-Path $newExe)) { Fail "The archive did not contain nexusd.exe." }
  if (-not (Test-Path $newCli)) { Fail "The archive did not contain nexus.exe; refusing a partial installation." }
  $versionOutput = & $newExe version 2>&1
  if ($LASTEXITCODE -ne 0 -or "$versionOutput" -notmatch "^nexusd ") {
    Fail "The downloaded daemon did not pass its version check."
  }
  $cliVersionOutput = & $newCli version 2>&1
  if ($LASTEXITCODE -ne 0 -or "$cliVersionOutput" -notmatch "^nexus ") {
    Fail "The downloaded desktop client did not pass its version check."
  }
  if ($version -and $version -ne "development") {
    $reported = ("$versionOutput" -split '\s+')[1] -replace '^v', ''
    if ($reported -ne $version) { Fail "Downloaded daemon reports $reported, expected $version." }
  }
  Write-Host "Checksum and executable verified."

  $gateOwned = $false
  $previousErrorAction = $ErrorActionPreference
  $ErrorActionPreference = "Continue"
  try {
    $gateOutput = & $newExe maintenance on --pid $PID 2>&1
    $gateExit = $LASTEXITCODE
  } finally {
    $ErrorActionPreference = $previousErrorAction
  }
  if ($gateExit -eq 0) {
    $gateOwned = $true
  } elseif (($gateOutput | Out-String) -match 'unknown command') {
    Write-Warning "The selected release predates the install gate; active-run protection is limited."
  } else {
    Fail "cannot create the install gate: $gateOutput"
  }
  $activeRuns = 0
  # Windows PowerShell 5.1 turns the daemon's "not paired yet" stderr into a
  # terminating error under ErrorActionPreference=Stop. A fresh install has no
  # status to read, and a paired host's stderr must not abort the update.
  $existingConfig = Join-Path $env:APPDATA "AgentNexus\nexusd.json"
  if (Test-Path $existingConfig) {
    $previousErrorAction = $ErrorActionPreference
    $ErrorActionPreference = "Continue"
    try {
      $statusJson = & $newExe status --json 2>$null
      $statusExit = $LASTEXITCODE
    } finally {
      $ErrorActionPreference = $previousErrorAction
    }
    if ($statusExit -eq 0 -and $statusJson) {
      try { $activeRuns = [int](($statusJson | ConvertFrom-Json).active_runs) } catch { $activeRuns = 0 }
    }
  }
  if ($activeRuns -gt 0 -and -not $Force) {
    Fail "Refusing to replace the daemon: $activeRuns active agent run(s). Wait until idle, or pass -Force after checking the runs."
  }
  if ($activeRuns -gt 0) {
    $answer = Read-Host "Type FORCE to interrupt $activeRuns active agent run(s)"
    if ($answer -cne "FORCE") { Fail "Update cancelled; no active run was interrupted." }
  }

  New-Item -ItemType Directory -Force -Path $dir | Out-Null
  Invoke-Ignored { schtasks.exe /End /TN "AgentNexus Host" }
  Invoke-Ignored { taskkill.exe /F /IM nexusd.exe }
  if (Test-Path $dest) { Invoke-Ignored { & $dest service uninstall } }
  Start-Sleep -Milliseconds 800
  if (Test-Path $dest) { Copy-Item $dest "$dest.previous" -Force }
  if (Test-Path $cli) { Copy-Item $cli "$cli.previous" -Force }

  try {
    Copy-Item $newExe $dest -Force
    Copy-Item $newCli $cli -Force
    if ($gateOwned) { & $dest maintenance off --pid $PID | Out-Null; $gateOwned = $false }
    Write-Host "Installed $dest and $cli"
    try { Add-UserPath $dir } catch { Write-Warning "Could not update the user PATH: $($_.Exception.Message)" }
  } catch {
    if (Test-Path "$dest.previous") { Copy-Item "$dest.previous" $dest -Force }
    if (Test-Path "$cli.previous") { Copy-Item "$cli.previous" $cli -Force }
    if (-not $NoService -and (Test-Path $dest)) {
      try { & $dest service install | Out-Null } catch { }
    }
    Fail "Binary replacement failed; the previous installation was restored and its service reinstalled."
  }

  $configFile = Join-Path $env:APPDATA "AgentNexus\nexusd.json"
  if ($Code) {
    if (Test-Path $configFile) {
      Write-Host "Existing host pairing kept; the supplied -Code was ignored."
    } else {
      & $dest pair --hub $Hub --code $Code --name $Name
      if ($LASTEXITCODE -ne 0) {
        if (Test-Path "$dest.previous") {
          Copy-Item "$dest.previous" $dest -Force
          if (Test-Path "$cli.previous") { Copy-Item "$cli.previous" $cli -Force }
          & $dest service install | Out-Null
        }
        Fail "Pairing failed; the previous installation was restored."
      }
      Write-Host "Compare the printed Pairing SAS with the Hosts page and confirm it there."
    }
  }

  if ($version -and $version -ne "development") {
    & $dest update --configure --channel $Channel --auto on --install-when-idle on | Out-Null
    if ($AllowChecksumOnly) { & $dest update --configure --checksum-only | Out-Null }
    elseif ($RequireSignature) { & $dest update --configure --require-signature | Out-Null }
  }

  if (-not $NoService) {
    & $dest service install
    if ($LASTEXITCODE -ne 0) {
      if (Test-Path "$dest.previous") {
        Copy-Item "$dest.previous" $dest -Force
        if (Test-Path "$cli.previous") { Copy-Item "$cli.previous" $cli -Force }
        & $dest service install | Out-Null
        Fail "Service installation failed; the previous daemon was restored."
      }
      Fail "Service installation failed and no rollback binary was available."
    }
    & $dest service status
    & $dest doctor
  }

  if (-not $RequireSignature -and -not (Get-Command cosign -ErrorAction SilentlyContinue)) {
    Write-Host "Note: automatic updates verify SHA-256. Install cosign to verify the signed bundle too,"
    Write-Host "      or require signatures with: nexusd update --configure --require-signature"
  }
} finally {
  if ($gateOwned -and $newExe -and (Test-Path $newExe)) {
    & $newExe maintenance off --pid $PID | Out-Null
  }
  Remove-Item -Recurse -Force $temp -ErrorAction SilentlyContinue
}
