# Sanity-checks a built Windows zip's bundled tools actually run (not just
# that the files are present). This is the automatable slice of the
# verification checklist in packaging/windows/README.md; the rest (a real
# tag write through the dashboard, a HEIC encode, a RAW conversion, a
# similarity scan over HEIC/CR2) needs real media and a running server, so
# it stays manual — see the "kid3-cli PlugIns" lesson in the design notes:
# a tool that loads and exits 0 can still silently do nothing.
#
# Runs on the Windows test machine against a zip built on Linux/macOS
# (`task windows:zip` there); copy the zip and this script over.
#
# Usage: powershell -ExecutionPolicy Bypass -File verify-bundle.ps1 -Zip <path>
# Without -Zip it uses the newest zip in dist\windows\ (a repo checkout).

param(
    [string]$Zip
)

$ErrorActionPreference = "Stop"
# PowerShell 7.3+ converts a native command's stderr output (or non-zero
# exit) into a terminating error under ErrorActionPreference "Stop", even
# when the command actually ran fine. ffmpeg/ffprobe always log their
# version/build banner to stderr by design, and several other CLIs here
# exit non-zero for --help/--version - none of that means the exe failed to
# load. Turn this off so Check() below decides pass/fail itself, from the
# exit code, rather than PowerShell deciding for it.
$PSNativeCommandUseErrorActionPreference = $false
$Root = (Resolve-Path "$PSScriptRoot\..\..").Path

if (-not $Zip) {
    $Zip = Get-ChildItem (Join-Path $Root "dist\windows") -Filter "*.zip" -ErrorAction SilentlyContinue |
        Sort-Object LastWriteTime -Descending | Select-Object -First 1 -ExpandProperty FullName
}
if (-not $Zip -or -not (Test-Path $Zip)) {
    throw "No zip found - pass -Zip <path> (build it with 'task windows:zip' on the Linux/macOS machine)."
}

$Temp = Join-Path ([System.IO.Path]::GetTempPath()) ("tc-verify-" + [guid]::NewGuid())
New-Item -ItemType Directory -Path $Temp | Out-Null
Expand-Archive -Path $Zip -DestinationPath $Temp
$Stage = Get-ChildItem $Temp -Directory | Select-Object -First 1 -ExpandProperty FullName

$fail = @()

# NTSTATUS codes a process exits with when *Windows' own loader* fails to
# start it - a missing or wrong-architecture DLL sitting next to the exe.
# That's the one failure mode this script actually exists to catch; each
# tool's own --help/--version exit-code convention (0 vs non-zero) varies
# and isn't worth chasing given this is explicitly not a correctness check.
# These are signed Int32 (how .NET/PowerShell report an exit code), not the
# raw unsigned hex value - e.g. 0xC0000135 is -1073741515, not 3221225781.
$LoaderFailureCodes = @(
    -1073741515,  # 0xC0000135 STATUS_DLL_NOT_FOUND
    -1073741511,  # 0xC0000139 STATUS_ENTRYPOINT_NOT_FOUND
    -1073741701   # 0xC000007B STATUS_INVALID_IMAGE_FORMAT (e.g. arch mismatch)
)

function Check($label, $exe, $exeArgs) {
    $path = Join-Path $Stage $exe
    if (-not (Test-Path $path)) {
        Write-Warning "$label MISSING at $exe"
        $script:fail += $label
        return
    }

    # Invoked directly via .NET Process rather than `& $path @args`: kid3-cli
    # doesn't recognize -h/--help at all, and with no -c command or files it
    # silently falls into its own interactive prompt reading stdin instead of
    # erroring - which previously hung this whole script waiting for a human
    # at the console to press Enter. Redirecting + immediately closing stdin
    # hands any such REPL an EOF right away, which every well-behaved one
    # treats as "done"; the WaitForExit timeout below is a safety net in case
    # some other tool doesn't.
    $psi = New-Object System.Diagnostics.ProcessStartInfo
    $psi.FileName = $path
    $psi.Arguments = ($exeArgs -join ' ')
    $psi.RedirectStandardInput = $true
    $psi.RedirectStandardOutput = $true
    $psi.RedirectStandardError = $true
    $psi.UseShellExecute = $false
    $psi.CreateNoWindow = $true

    try {
        $proc = [System.Diagnostics.Process]::Start($psi)
    } catch {
        Write-Warning "$label failed to start: $_"
        $script:fail += $label
        return
    }

    $proc.StandardInput.Close()
    $output = $proc.StandardOutput.ReadToEnd() + $proc.StandardError.ReadToEnd()

    if (-not $proc.WaitForExit(15000)) {
        $proc.Kill()
        Write-Warning "$label did not exit within 15s (killed) - it may be waiting on input the way kid3-cli used to"
        $script:fail += $label
        return
    }

    if ($proc.ExitCode -in $LoaderFailureCodes) {
        Write-Warning "$label failed to load (exit $($proc.ExitCode) - a DLL is likely missing or the wrong architecture): $output"
        $script:fail += $label
        return
    }

    Write-Host "OK   $label" -ForegroundColor Green
}

Check "tidecomb.exe"       "tidecomb.exe"                          @("--version")
Check "ffmpeg"       "bin\ffmpeg\ffmpeg.exe"           @("-version")
Check "ffprobe"      "bin\ffmpeg\ffprobe.exe"          @("-version")
Check "exiftool"     "bin\exiftool\exiftool.exe"       @("-ver")
Check "kid3-cli"     "bin\kid3-cli\kid3-cli.exe"       @("-h")
Check "czkawka_cli"  "bin\czkawka\czkawka_cli.exe"     @("--version")
Check "vips"         "bin\vips\vips.exe"               @("--version")
Check "dcraw_emu"    "bin\dcraw_emu\dcraw_emu.exe"     @()

Remove-Item -Recurse -Force $Temp

if ($fail.Count -gt 0) {
    Write-Host ""
    Write-Warning "Missing or non-functional: $($fail -join ', ')"
    Write-Host "This build is incomplete for testers - see packaging\windows\README.md for where each tool comes from." -ForegroundColor Yellow
    exit 1
}

Write-Host ""
Write-Host "All bundled tools present and runnable. This does NOT confirm they work correctly" -ForegroundColor Yellow
Write-Host "(load-only checks miss things, e.g. kid3-cli can run with no tag-write plugin loaded" -ForegroundColor Yellow
Write-Host "and silently do nothing). Walk the manual round-trip checklist in README.md before" -ForegroundColor Yellow
Write-Host "sending this to a tester." -ForegroundColor Yellow
