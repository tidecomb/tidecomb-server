TIDECOMB FOR WINDOWS
====================

This is a pre-release build. It is not signed or distributed through the
Microsoft Store, so Windows will warn you the first time you run it (see
"The SmartScreen warning" below).

Out of the box, only this computer can open Tidecomb. To use it from a phone,
tablet or another computer, follow "Using it from your phone" below. It takes
a few steps.


RUNNING IT
----------
1. Unzip this folder wherever you like. Keep it somewhere it can stay.
2. Double-click "start.bat" (not tidecomb.exe - start.bat keeps the window
   open if something goes wrong, and opens your browser for you).
3. Your browser should open the dashboard after a few seconds. If it doesn't,
   go to:
       http://127.0.0.1:8080
4. To stop it, close the black console window (or press Ctrl+C in it).


THE SMARTSCREEN WARNING
-----------------------
The first time, Windows will likely show a blue box:

    "Windows protected your PC"

This is expected for an unsigned program. Click "More info", then
"Run anyway".


USING IT FROM YOUR PHONE
------------------------
Until you do this, the phone app will not find the server, and typing its
address into a browser on the phone will not work either.

STEP 1 - Create an account
    With Tidecomb running, open the dashboard on this computer, go to
    Settings > Users and add a user (password of at least 8 characters).
    The first account is always an administrator. From then on the dashboard
    asks you to sign in.

    Do this first: Tidecomb refuses to open to your network without one.

STEP 2 - Stop Tidecomb
    Close the black console window.

STEP 3 - Edit start.bat
    Right-click start.bat and choose "Edit" (on Windows 11 it may be under
    "Show more options"). Find this line near the bottom:

        tidecomb.exe serve

    Change it to:

        tidecomb.exe serve --addr 0.0.0.0:8080

    Save the file. If you later unzip a newer version, make this change again.

STEP 4 - Start it again
    Double-click start.bat. If Windows Firewall asks about tidecomb.exe,
    tick "Private networks" and click "Allow access". Don't tick "Public
    networks".

STEP 5 - Connect the phone
    Put the phone on the same Wi-Fi as this computer (not a guest network).
    The app may find the server by itself. If it doesn't, type its address
    into the app's "Connect to your server" screen:

        192.168.1.10:8080

    Use this computer's own address, not that example. To find it, open
    Command Prompt, run "ipconfig" and look for "IPv4 Address".

The connection is not encrypted. Use this on your own network only, and don't
forward port 8080 on your router.


IF THE PHONE STILL CAN'T CONNECT
--------------------------------
Try http://<this computer's address>:8080 in the phone's browser, and work
down this list.

1. Is Tidecomb listening on your network? In Command Prompt:

       netstat -ano | findstr :8080

   You want a line with "0.0.0.0:8080" and "LISTENING". If it says
   "127.0.0.1:8080", the change to start.bat (step 3) didn't take.

2. Is your network marked Private? In PowerShell:

       Get-NetConnectionProfile

   If NetworkCategory says "Public", open Settings > Network & internet, open
   your connection's properties and choose "Private".

3. Is Windows Firewall blocking it? Open "Windows Defender Firewall with
   Advanced Security" > Inbound Rules. If there is a rule for tidecomb.exe
   that says "Block", delete it. Windows creates one if the question in step 4
   was cancelled, and it wins over any rule that allows.

   Then, if it still can't connect, add a rule. Open PowerShell as
   administrator and run these two lines, with your own folder in the first:

       cd "C:\path\to\the\tidecomb\folder"
       New-NetFirewallRule -DisplayName "Tidecomb" -Direction Inbound -Program "$PWD\tidecomb.exe" -Action Allow -Profile Private

   The rule is for that folder. If you move Tidecomb, add it again.

4. The browser connects, but the app doesn't find the server by itself?
   Type the address into the app, as in step 5. In the dashboard,
   Settings > Server shows whether the server is announcing itself, and any
   error. Automatic discovery is new on Windows and may not work on every
   computer.

Also check that a VPN isn't running on the phone or this computer.


SIGNING IN
----------
Before you create an account, the dashboard shows you as "anonymous" and lets
you do everything. That only works from this computer.

Forgot your password and have no other administrator? Undo the change to
start.bat, stop Tidecomb, open %AppData%\tidecomb\index.db with a tool such as
"DB Browser for SQLite", delete the rows in the "users" table and start
Tidecomb again. It goes back to anonymous access on this computer only.


WHERE YOUR DATA LIVES
---------------------
Your library index and thumbnail cache are not in this folder. They are in
your Windows user profile:

    Library index:     %AppData%\tidecomb\index.db
    Thumbnail cache:   %LocalAppData%\tidecomb\

So you can move or replace this folder without losing your data, and deleting
it does not remove everything.


REMOVING IT
-----------
Run "cleanup.bat" in this folder. It asks whether to delete your library index
and thumbnail cache too, then removes the program folder.

It does not remove firewall rules. If you added the one above, run this in
PowerShell as administrator:

    Remove-NetFirewallRule -DisplayName "Tidecomb"


KNOWN LIMITS
------------
- HEIC photos (the iPhone's format) are not expected to show thumbnails or
  convert in this build.
- Similarity search skips HEIC and CR2 photos.


SOMETHING BROKEN?
-----------------
Open an issue at https://github.com/tidecomb/tidecomb-server/issues and say
what you did and what you saw, including any text in the console window. Leave
out file names and folder paths you'd rather keep private.
