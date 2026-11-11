@echo off
setlocal
echo This will remove Tidecomb from this computer.
echo.
set /p DELDATA="Also delete your library index and thumbnail cache? [y/N] "
if /i "%DELDATA%"=="y" (
    rmdir /s /q "%AppData%\tidecomb" 2>nul
    rmdir /s /q "%LocalAppData%\tidecomb" 2>nul
    echo Data removed.
) else (
    echo Keeping %AppData%\tidecomb and %LocalAppData%\tidecomb.
    echo Delete those two folders by hand later if you change your mind.
)
echo.
echo Removing the Tidecomb program folder...
set "SELF=%~dp0"
rem Self-delete: this script's own folder is locked while it runs, so spawn
rem a detached process that waits a couple seconds for this one to exit and
rem release the lock, then removes the whole folder (including this script).
start "" /min cmd /c "timeout /t 2 >nul & rmdir /s /q "%SELF:~0,-1%""
echo Done - this window and folder will disappear in a couple seconds.
timeout /t 3 >nul
exit
