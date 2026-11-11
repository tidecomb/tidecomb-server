# Installs the toolchain the Windows build needs via winget, then prints the
# manual-download steps for the tools winget doesn't package.
#
# Idempotent: each package is skipped up front if its command is already on
# PATH. As a second line of defense, if winget is asked to install something
# already present anyway, it doesn't reinstall - it tries to upgrade, and
# "no newer version available" is a real, common, NON-error exit code
# (0x8A15002B) for that case. Earlier versions of this script only checked
# `winget list` first, which doesn't reliably agree with what `winget
# install` itself considers installed - that mismatch is what broke a rerun
# with a bare, unexplained exit status.
#
# Usage: powershell -File packaging\windows\deps.ps1

$ErrorActionPreference = "Continue"

$packages = @(
    @{ id = "GoLang.Go";         cmd = "go" }       # build:go
    @{ id = "Task.Task";         cmd = "task" }      # this Taskfile
    @{ id = "Git.Git";           cmd = "git" }       # git bash + git itself
    @{ id = "OpenJS.NodeJS.LTS"; cmd = "npm" }       # build:web
    @{ id = "Gyan.FFmpeg";       cmd = "ffmpeg" }    # runtime dep, not a build tool
)

# winget install's exit code when the package is already installed and no
# newer version exists ("No newer package versions are available from the
# configured sources") - expected on every rerun, not a failure.
$NO_NEWER_VERSION = -1978335189  # 0x8A15002B

$failed = @()

foreach ($pkg in $packages) {
    if (Get-Command $pkg.cmd -ErrorAction SilentlyContinue) {
        Write-Host "OK   $($pkg.cmd) already on PATH - skipping $($pkg.id)"
        continue
    }
    Write-Host "...  winget install $($pkg.id)"
    winget install -e --id $pkg.id --accept-package-agreements --accept-source-agreements
    if ($LASTEXITCODE -eq 0 -or $LASTEXITCODE -eq $NO_NEWER_VERSION) {
        Write-Host "OK   $($pkg.id)"
    } else {
        Write-Warning "$($pkg.id) install failed (winget exit $LASTEXITCODE)"
        $failed += $pkg.id
    }
}

# ffmpeg is the one bundled tool winget actually packages - but winget only
# puts it on the local machine's PATH, it doesn't stage it into the zip.
# Copy it from wherever it resolves into tools\ffmpeg\ ourselves, rather than
# making the tester also hand-download the gyan.dev build.
$ffmpegDir = Join-Path $PSScriptRoot "tools\ffmpeg"
$ffmpegCmd = Get-Command ffmpeg -ErrorAction SilentlyContinue
if ($ffmpegCmd) {
    $srcDir = Split-Path $ffmpegCmd.Source
    New-Item -ItemType Directory -Force -Path $ffmpegDir | Out-Null
    Copy-Item (Join-Path $srcDir "ffmpeg.exe") $ffmpegDir -Force
    $ffprobeSrc = Join-Path $srcDir "ffprobe.exe"
    if (Test-Path $ffprobeSrc) {
        Copy-Item $ffprobeSrc $ffmpegDir -Force
        Write-Host "OK   staged ffmpeg + ffprobe into $ffmpegDir"
    } else {
        Write-Warning "ffprobe.exe not found next to ffmpeg.exe at $srcDir - tidecomb needs it too; check the winget package layout"
    }
} else {
    Write-Warning "ffmpeg not resolving on PATH yet - if it was just installed above, open a new shell and re-run 'task windows:deps' to stage it into tools\ffmpeg\"
}

Write-Host ""
Write-Host "PATH changes from a fresh install need a new shell (or 'refreshenv' if you have" -ForegroundColor Yellow
Write-Host "Chocolatey) before 'go', 'task', 'git', or 'npm' resolve in this one." -ForegroundColor Yellow
Write-Host ""
Write-Host "Manually download and stage each into its OWN subfolder of packaging\windows\tools\"
Write-Host "(not flattened together) - several of these ship their own copy of common"
Write-Host "runtime DLLs (e.g. kid3-cli and czkawka_cli both carry a libstdc++-6.dll from"
Write-Host "different MinGW builds), and a shared folder lets installing one silently"
Write-Host "overwrite the other's with an incompatible version:"
Write-Host "  tools\exiftool\  - exiftool.org standalone Windows exe"
Write-Host "  tools\kid3-cli\  - unzip the whole portable 64-bit zip, kid3.kde.org"
Write-Host "  tools\czkawka\   - heif_raw_avif build, github.com/qarmin/czkawka/releases"
Write-Host "  tools\vips\      - the inner bin\ folder from vips-dev-w64-all-x.y.z.zip,"
Write-Host "                     github.com/libvips/build-win64-mxe/releases"
Write-Host "  tools\dcraw_emu\ - LibRaw releases"
Write-Host "See packaging\windows\README.md for exact sources and what to verify about each."

if ($failed.Count -gt 0) {
    Write-Host ""
    Write-Warning "Failed to install: $($failed -join ', ') - see winget's output above, or install manually"
    exit 1
}
exit 0
