# Online artwork lookup

Tidecomb can look up a missing album cover for your audio files in two public
music catalogs, and fill in a missing album name, genre or year at the same
time. It is the only Tidecomb feature that sends anything about your library
to another service, so it is **off until the server's admin turns it on**, and
this page says exactly what it sends and where.

## Off by default

- A new server never contacts a catalog. Until a global admin turns the
  feature on in **Settings › Setup**, every lookup is refused and nothing
  leaves the server.
- **Nothing runs on its own.** No scan, schedule or maintenance task ever looks
  anything up. Every lookup is started by a person, on files they chose.
- Turning it off stops the next request at once; no restart is needed.

## Who can do what

- **Only a global admin can turn it on or off**, and choose which fields it may
  fill (below) and how long results are kept.
- **Once it is on, anyone with write access to a library** (that library's
  admin, or a global admin) can run lookups on its files and apply what they
  find. Viewers cannot.
- Every signed-in user can see whether it is on, what it sends and where, so
  the feature can explain itself to people who cannot turn it on.

## What is sent, and where

A lookup sends **the artist, album and title text** of the track or album being
looked up, or, when the file already carries one, **the release's catalog id**
(see [Catalog ids](#catalog-ids-written-into-your-files)). Nothing else: no
file name or path, no other tags, no server name or id, no user name, no
cookies.

It may contact only these hosts, and refuses any other, including when a
catalog redirects somewhere else:

| Host | Who runs it | What for |
|---|---|---|
| `itunes.apple.com` | Apple (iTunes Search API) | searching for albums and songs |
| `*.mzstatic.com` | Apple | the cover images |
| `musicbrainz.org` | MetaBrainz Foundation (MusicBrainz) | searching when iTunes has no confident match |
| `coverartarchive.org` | MetaBrainz Foundation and the Internet Archive (Cover Art Archive) | the cover images for MusicBrainz releases |
| `archive.org`, `*.archive.org` | Internet Archive | where the Cover Art Archive keeps its images |

Like any website you visit, these services see **your server's IP address**.
Requests are identified as Tidecomb, with its version and the address of its
source code, which is what MusicBrainz asks clients to send. Nothing is sent to
the Tidecomb project.

When you look at the candidates in the dashboard, **your browser** loads the
small cover pictures straight from Apple's and the Cover Art Archive's image
servers, so those services also see your browser's address. The full-size
picture is downloaded by the server only when you apply it.

The catalogs publish rate limits (Apple: about 20 requests a minute;
MusicBrainz: one a second). Tidecomb stays inside them for the whole server,
however many people run lookups. If a catalog refuses requests anyway, Tidecomb
waits and tries a few more times, then stops the run cleanly: everything already
applied stays applied, and you can run the rest again later.

## What it may change in your files

- **The front cover** of a track with no artwork. A lookup for a single track
  can also replace a cover that is wrong. A track that carries two or more
  pictures is left alone, as with [setting artwork](usage.md#setting-artwork-from-another-tool).
- **Album, genre and date**, each only when the file's value is missing or a
  placeholder ("Unknown Album", a genre of "Other"). The date is written as the
  year of the release the cover came from, which for a reissue is the reissue's
  year. Genre comes from iTunes only.
- **The release's catalog ids**, in their own tags (below).

The admin chooses which of album, genre, date and catalog ids lookups may fill
(all four by default); a person running a lookup can untick some for that run,
never add one back.

**Never changed:** title, artist, album artist, track number, comment, rating
and keywords. Long comments, such as a mix's track list, are never touched.

## Catalog ids written into your files

When a lookup matches a release, it can write that release's catalog id into
the file: a MusicBrainz release-group id, in the tag MusicBrainz Picard and
other taggers use for it, and an iTunes collection id, in a Tidecomb tag of its
own. The next lookup of that file asks for the release by id instead of
searching, which is both more exact and sends less (one number instead of the
artist and album). Catalog ids are written to mp3, m4a/m4b and flac files:

| Id | mp3 (ID3) | m4a/m4b (MP4) | flac (Vorbis comment) |
|---|---|---|---|
| MusicBrainz release group | `TXXX:MusicBrainz Release Group Id` | `----:com.apple.iTunes:MusicBrainz Release Group Id` | `MUSICBRAINZ_RELEASEGROUPID` |
| iTunes collection | `TXXX:TIDECOMB_ITUNES_COLLECTION_ID` | `----:com.apple.iTunes:TIDECOMB_ITUNES_COLLECTION_ID` | `TIDECOMB_ITUNES_COLLECTION_ID` |

A scan reads these tags whoever wrote them, so a file Picard already tagged
is looked up by its MusicBrainz id. They appear in a file's Raw data, not in
search filters.

A catalog id names a public catalog entry for a commercial release. It says
nothing the album and artist tags beside it do not, and nothing about you or
your server. Like any tag, it **travels with the file** when you copy or share
it. It is never put in the comment.

## Results

What a lookup finds but does not apply (a match below the confidence you chose,
or several close candidates) waits for a decision. Each result is kept for a
number of days the admin sets (7 by default, 1 to 90), then removed on its own;
removing it is local housekeeping and makes no request.
