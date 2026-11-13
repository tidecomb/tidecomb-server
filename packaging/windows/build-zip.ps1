# Build a portable tidecomb.exe + bundled-tools zip for Windows.
#
# Usage (from the repo root, on the Windows laptop):
#   task windows:zip                      # ad-hoc (local) build
#   VERSION=0.1.0 task windows:zip
# or directly:
#   powershell -File packaging\windows\build-zip.ps1 -Version 0.1.0
#
# Assumes `task windows:deps` has already staged the bundled tool binaries
# into packaging\windows\tools\ (see that task's output for what to fetch
# and from where — packaging/windows/README.md has the full table).
#
# Mirrors packaging/macos/build-dmg.sh's shape, without the rpath/dylib
# relocation work that script needs: Windows resolves DLLs from the exe's
# own directory by default, so bundling here is just "stage the files."

param(
    [string]$Version,
    [string]$Arch = "amd64"
)

$ErrorActionPreference = "Stop"
$Here = $PSScriptRoot
$Root = (Resolve-Path "$Here\..\..").Path
Set-Location $Root

if (-not $Version) {
    try {
        $Version = (git describe --tags --always --dirty 2>$null)
    } catch { }
    if (-not $Version) { $Version = "0.0.0-dev" }
}

$Out = Join-Path $Root "dist\windows"
$Name = "tidecomb-$Version-windows-$Arch"
$Stage = Join-Path $Out $Name

function Log($msg) { Write-Host "==> $msg" -ForegroundColor Cyan }
function Warn($msg) { Write-Warning $msg }

$WebDist = Join-Path $Root "web\dist"
if (-not (Test-Path $WebDist) -or -not (Get-ChildItem $WebDist -ErrorAction SilentlyContinue)) {
    Warn "web\dist is empty - run 'task build:web' first so the dashboard is embedded."
}

Log "Building tidecomb for windows/$Arch (version $Version)"
if (Test-Path $Stage) { Remove-Item -Recurse -Force $Stage }
New-Item -ItemType Directory -Force -Path "$Stage\bin" | Out-Null

$env:CGO_ENABLED = "0"
$env:GOOS = "windows"
$env:GOARCH = $Arch
go build -trimpath -o "$Stage\tidecomb.exe" ./cmd/tidecomb
if ($LASTEXITCODE -ne 0) { throw "go build failed" }

$ToolsDir = Join-Path $Here "tools"
if (Test-Path $ToolsDir) {
    # Each tool keeps its own bin\<tool>\ subfolder rather than being
    # flattened into one shared bin\ — several of these ship their own
    # copies of common runtime DLLs (e.g. kid3-cli and czkawka_cli both
    # carry a libstdc++-6.dll, from different MinGW builds), and Windows
    # resolves DLLs from the launched exe's own directory first, so keeping
    # each tool's exe with only its own DLLs avoids one tool's install
    # silently overwriting another's with an incompatible version.
    # start.bat adds every bin\<tool>\ subfolder to PATH so tidecomb still finds
    # each tool by bare name.
    $toolDirs = Get-ChildItem $ToolsDir -Directory -ErrorAction SilentlyContinue
    if ($toolDirs) {
        Log "Staging bundled tools into bin\<tool>\"
        foreach ($dir in $toolDirs) {
            Copy-Item $dir.FullName (Join-Path "$Stage\bin" $dir.Name) -Recurse -Force
        }
    } else {
        Warn "packaging\windows\tools\ has no per-tool subfolders (e.g. tools\ffmpeg\, tools\kid3-cli\) - shipping tidecomb.exe with no bundled media tools. See packaging\windows\README.md for how to stage each one."
    }
} else {
    Warn "packaging\windows\tools\ not found - shipping tidecomb.exe with no bundled media tools. Run 'task windows:deps' first for a full build."
}

Copy-Item (Join-Path $Here "start.bat") $Stage
Copy-Item (Join-Path $Here "cleanup.bat") $Stage
Copy-Item (Join-Path $Here "README-windows.txt") $Stage
Copy-Item (Join-Path $Here "NOTICE.txt") $Stage

Log "Zipping"
$Zip = Join-Path $Out "$Name.zip"
# Drop older zips for this arch (dist/ is gitignored reproducible output,
# same reasoning as build-dmg.sh's DMG cleanup) rather than accumulating one
# per build.
Get-ChildItem $Out -Filter "tidecomb-*-windows-$Arch.zip" -ErrorAction SilentlyContinue |
    Where-Object { $_.FullName -ne $Zip } | Remove-Item -Force
if (Test-Path $Zip) { Remove-Item -Force $Zip }
Compress-Archive -Path $Stage -DestinationPath $Zip -Force
Remove-Item -Recurse -Force $Stage

Log "Done: $Zip"
Write-Host "This is a build that has never run on another machine - walk the verification checklist in packaging\windows\README.md before sending it to anyone." -ForegroundColor Yellow
