$ErrorActionPreference = "Stop"

$Repo = if ($env:AERO_HARMONY_REPO) { $env:AERO_HARMONY_REPO } else { "yingshuaichen/aero-harmony" }
$InstallDir = if ($env:AERO_HARMONY_INSTALL_DIR) { $env:AERO_HARMONY_INSTALL_DIR } else { Join-Path $HOME ".local\bin" }
$Arch = if ([System.Runtime.InteropServices.RuntimeInformation]::OSArchitecture -eq "Arm64") { "arm64" } else { "amd64" }

if ($env:AERO_HARMONY_VERSION) {
  $Tag = $env:AERO_HARMONY_VERSION
} else {
  try {
    $Resp = Invoke-WebRequest -Uri "https://github.com/$Repo/releases/latest" -MaximumRedirection 0 -ErrorAction SilentlyContinue
    $Loc = $Resp.Headers["Location"]
    if ($Loc -and $Loc -match "/releases/tag/([^/?#]+)") {
      $Tag = $Matches[1]
    }
  } catch {
    if ($_.Exception.Response -and $_.Exception.Response.Headers.Location) {
      $Loc = $_.Exception.Response.Headers.Location.ToString()
      if ($Loc -match "/releases/tag/([^/?#]+)") { $Tag = $Matches[1] }
    }
  }
  if (-not $Tag) {
    $Rel = Invoke-RestMethod -Uri "https://api.github.com/repos/$Repo/releases/latest"
    $Tag = $Rel.tag_name
  }
}

if (-not $Tag) { throw "Failed to resolve latest release tag from $Repo" }

$Archive = "aero-harmony-$Tag-windows-$Arch.zip"
$BaseUrl = "https://github.com/$Repo/releases/download/$Tag"
$TmpDir = Join-Path ([System.IO.Path]::GetTempPath()) ("aero-harmony-" + [System.Guid]::NewGuid().ToString("N"))
New-Item -ItemType Directory -Path $TmpDir -Force | Out-Null

try {
  $ZipPath = Join-Path $TmpDir $Archive
  Write-Host "[aero-harmony] downloading $Archive..."
  Invoke-WebRequest -Uri "$BaseUrl/$Archive" -OutFile $ZipPath
  Expand-Archive -Path $ZipPath -DestinationPath $TmpDir -Force
  New-Item -ItemType Directory -Path $InstallDir -Force | Out-Null
  Copy-Item (Join-Path $TmpDir "aero-harmony.exe") (Join-Path $InstallDir "aero-harmony.exe") -Force
  Write-Host "[aero-harmony] installed $Tag -> $(Join-Path $InstallDir 'aero-harmony.exe')"
} finally {
  Remove-Item -Path $TmpDir -Recurse -Force -ErrorAction SilentlyContinue
}
