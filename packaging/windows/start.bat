@echo off
rem Launches Tidecomb. Double-click this, not tidecomb.exe directly — tidecomb.exe
rem is a console app, so a bare double-click on it opens a window that
rem vanishes instantly on any startup error. This wrapper keeps the window
rem open (see `pause` below) and opens the dashboard in your browser for you.
cd /d "%~dp0"
rem Each bundled tool lives in its own bin\<tool>\ subfolder (not one shared
rem bin\) so their DLLs can't collide — e.g. kid3-cli's Qt DLLs and
rem czkawka_cli's MinGW runtime DLLs both include a libstdc++-6.dll, and a
rem shared folder would make installing one silently overwrite the other's.
rem tidecomb finds each tool by bare name (exec.LookPath), so every subfolder needs
rem to be on PATH; delayed expansion is required so each loop iteration sees
rem the PATH the previous iteration just set, not the value from before the
rem loop started.
setlocal enabledelayedexpansion
for /d %%D in ("%~dp0bin\*") do set "PATH=%%D;!PATH!"
start "" cmd /c "timeout /t 2 >nul && start http://127.0.0.1:8080"
echo Starting Tidecomb (Ctrl+C or close this window to stop)...
echo Dashboard: http://127.0.0.1:8080
tidecomb.exe serve
echo.
echo Tidecomb stopped. If that was unexpected, the error is above.
pause
