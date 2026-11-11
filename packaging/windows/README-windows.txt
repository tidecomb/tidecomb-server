MEDIA MANAGER FOR WINDOWS
==========================

This is a test build for people the maintainer knows personally. It has not
been through the Microsoft Store or any app-signing service, so Windows will
warn you about it the first time you run it - see "First launch" below for
exactly what that looks like and why it's expected.


RUNNING IT
----------
1. Unzip this folder wherever you like (Downloads, Desktop, anywhere).
2. Double-click "start.bat" (not tidecomb.exe - start.bat is the one that keeps
   the window open if something goes wrong, and opens your browser for you).
3. Your browser should open automatically to the dashboard after a couple
   seconds. If it doesn't, open a browser yourself and go to:
       http://127.0.0.1:8080
4. To stop it, close the black console window (or press Ctrl+C in it).
5. To run it again later, just double-click start.bat again.


FIRST LAUNCH: THE SMARTSCREEN WARNING
--------------------------------------
The first time tidecomb.exe runs, Windows will likely show a blue box:

    "Windows protected your PC"
    Microsoft Defender SmartScreen prevented an unrecognized app from
    starting. Running this app might put your PC at risk.

This is expected - this build isn't digitally signed (that costs money and
isn't worth it yet for a handful of testers), so Windows doesn't recognize
it. To run it anyway:

    Click "More info", then click "Run anyway".

You should only need to do this once. If the wording you see is different
from what's quoted above, tell the maintainer - the instructions may be
out of date for your version of Windows.


WHERE YOUR DATA LIVES
----------------------
Your library index (the database) and thumbnail cache do NOT live inside
this folder - they live in your Windows user profile, the same as any
normal installed app:

    Library index:     %AppData%\tidecomb\index.db
    Thumbnail cache:    %LocalAppData%\tidecomb\

This means you can move or rename this folder without losing your data, but
it also means deleting this folder alone does NOT remove everything - see
"Removing it" below.


SIGNING IN: WHY YOU'RE "ANONYMOUS", AND A ONE-WAY DOOR TO KNOW ABOUT
----------------------------------------------------------------------
The dashboard shows you as "anonymous" the first time you open it. That is
NOT a restricted guest view - since this server only listens on
127.0.0.1 (your own machine) and no login has been set up yet, it skips
login entirely and treats every request as a full admin. "Anonymous" just
means "nobody has signed in," not "limited access."

If you go to Settings > Users and create a user account, be aware:

  - The instant your first account is created, this server permanently
    stops allowing anonymous access - for everyone, including you. Every
    future page load will show a login screen instead of walking straight
    in.
  - The "New user" form's "Administrator" checkbox is UNCHECKED by
    default. If you create your own account without checking it (and
    without giving it any library access), you'll be logged out of
    anonymous admin access and have no way back into Settings > Users
    through the browser.

So: if you create an account for yourself, check "Administrator" on it.

Locked yourself out anyway? Your data (see below) includes
%AppData%\tidecomb\index.db, a SQLite file. Open it with a tool like
"DB Browser for SQLite," delete the row(s) in the "users" table, and
restart Tidecomb - with no user accounts left, it goes back to
anonymous admin access automatically.


REMOVING IT
------------
Run "cleanup.bat" in this folder, don't just delete the folder by hand.
It will:
  - ask whether you also want to delete your library index and thumbnail
    cache (say yes if you're done testing for good; say no if you might
    reinstall a newer version later and want to keep your library)
  - then remove this program folder itself


WHAT'S NOT INCLUDED IN THIS BUILD
-----------------------------------
This build bundles ffmpeg, exiftool, kid3-cli, vips, and czkawka - the same
tools the Mac and Docker versions use for video/photo metadata, tagging, and
similarity search. If a feature seems to silently not work (a rating you set
doesn't stick, a photo conversion fails, similarity search misses an obvious
duplicate), that's worth reporting - it likely means one of those tools
isn't working as expected on your machine, not that the feature doesn't
exist.


QUESTIONS OR SOMETHING BROKEN?
--------------------------------
Tell the maintainer exactly what you did and what you saw - including any
text in the console window if it closed unexpectedly.
