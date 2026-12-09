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

## Turning it on

A global admin opens **Settings › Setup › Online integrations**:

- **Allow online artwork lookup** is the switch. It is off on a new server.
- **Lookups may fill**: Album name, Genre, Year and Catalog ids, all ticked by
  default. Untick one and no lookup may write that field; the picture itself is
  always allowed.
- **Keep artwork lookup results for N days** (7 by default, 1 to 90): how long
  the Album art page keeps a result (see [Album art](#tools--album-art)).

The section also lists what is sent and the hosts below, and links to
**Tools › Album art**.

While the feature is off, the **Artwork Lookup…** menu entries are hidden, and
**Tools › Album art** still appears for anyone who can change a library, so the
feature can be found: it explains what lookup does, what it would send and to
whom, and either links a global admin to the switch or says that only the
server's admin can turn it on. Nothing is requested while it is off.

## Looking up one file

On an audio file's page, **Tools › Artwork Lookup…** (or **Artwork Lookup…** on
the selection bar with exactly one audio file selected). A lookup for one file
runs even when the file already has a cover, and applying a candidate replaces
it.

- **Auto-apply** chooses whether the best candidate is applied without asking
  (the confidence tiers are below). For one file it starts at **Always ask**.
- **Fill** lists the fields the admin allows, all ticked; untick any you want
  left alone for this lookup.
- **Look up** shows the candidates: the cover, album, artist, release kind,
  year, which catalog it came from and its score, and what it would change
  ("album: Unknown Album → …"). A field the file already has a value for offers
  a **replace** tick. **Use this** applies that candidate at once.
- When the file was looked up recently, its stored candidates are shown at once,
  labelled with when they were found, without asking the catalogs again.
  **Search again** asks anyway and replaces them.

For a single file Tidecomb searches by album, and also by artist and title,
since the album tag may be the thing that is wrong; that is at most two
requests. Your choices (tier and unticked fields) are remembered for you.

## Looking up many files

Select audio files in a library, a search or a collection and choose
**Artwork Lookup…** on the selection bar. The usual bulk limit applies: up to
2,000 files at a time, and "select all matching" works. There is no
library-wide run. The easy way to find the work is the **needs thumbnail**
filter: on an audio library it lists the tracks with no embedded picture. Filter,
select all matching, run, and repeat for the next batch; tracks that got a
cover drop out of the filter.

A run looks up **only tracks without artwork** and never replaces a cover.
Tracks of one album are looked up once, as a group.

- **Auto-apply** starts at **Exact** for many files. Matches at or above the
  tier are applied as the run goes; the rest wait on the Album art page.
- **Fill** works as for one file. A run never replaces a value a track already
  has; to fix wrong tags, use the Album art page's **Replace existing**.
- **Look these up again** (off by default): files that already have a result
  from the last N days are left out of a run, so repeating a selection costs
  nothing. Tick it to ask the catalogs again; the new results replace the old.

Before you start, the dialog shows how many tracks and how many lookups (albums
and singles) the run will make, **an estimate of how long it will take**, and
what it leaves out and why: tracks that already have artwork, files that are
not audio, files in libraries you cannot change, and files already looked up.
Apple allows about 20 lookups a minute, so a selection of 2,000 singles takes
about 1 h 40 min; an album-tagged selection is much faster, at one lookup per
album.

Progress shows in the dialog and in the **Job Queue**, which keeps showing it if
you close the dialog; its finished entry links to the run's results. **Review**, in the dialog, closes
it and opens the run's results on the Album art page, which then has a link back
to where you started. **Stop** ends the run early; anything applied stays applied. Only
one run goes at a time on the whole server, and a one-file lookup started during
it waits its turn ("Waiting for the catalog: a lookup run is in progress").

If a catalog refuses requests (its rate limit), the run **stops** rather than
failing: the Job Queue and the dialog say which catalog refused, how much was
looked up, and to run again later on the rest. Everything applied stays
applied, and the results so far are on the Album art page. A one-file lookup
that is refused says so and changes nothing.

### The confidence tiers

Each candidate is labelled with the strictest tier that would take it:

| Tier | Applied without asking when |
|---|---|
| **Exact matches (0.95+)** | the same artist and album, or the artist's own release of the title |
| **Also compilations (0.85+)** | also the exact title found only on a compilation |
| **Best match** | the best candidate, unless it is only noise |
| **Always ask** | never: every result waits for you |

Only the best candidate is considered for auto-apply. If it does not qualify,
nothing is applied and the candidates wait for a decision, rather than a
lower-ranked one being applied quietly.

## Tools › Album art

**Tools › Album art** in the sidebar collects the results of every run and
every one-file lookup, for everyone who can change the library. It is laid out
like Find duplicates: one wide row per album or single, with what the files
have now on the left and a strip of candidate covers on the right.

- **Tabs**: To review, Applied, Nothing found, Skipped, each with its count. A
  library filter narrows the list; a link from a run shows only that run's files.
- **Pick one thing in each row**: a cover, or **None of these** (on rows to
  review). Nothing happens until you press the button at the top, which says
  what it will do, such as **Apply 2, skip 1**. Rows you picked nothing in stay
  as they are. **Deselect** takes a row's pick back.
- **The track count** ("2 tracks ▸") opens a list of what each track would get:
  the picture, each tag filled, replaced or kept, and the catalog id. Applying
  keeps to the fields that were ticked when the lookup ran, plus any ticked
  under Replace existing. An applied row stays visible until it expires,
  with the applied cover marked, so an automatic choice can be looked over and
  changed; choosing another replaces it.
- **Replace existing: Album name / Genre / Year** (off by default, remembered
  for you): when ticked, applying overwrites those values even when the files
  already have them, so wrong tags can be corrected. Each row shows which values
  it would fill, replace or keep.
- **None of these** moves a row to Skipped, so later runs leave its tracks
  alone. **Clear** forgets a row on any tab,
  or a whole Applied, Nothing found or Skipped tab at once (across every
  library you can change); To review is cleared one row at a time.
- **Each row expires on its own** after the number of days the admin set, and
  says when ("expires in 3 days"). Removing expired rows is local housekeeping
  in the server's maintenance and makes no request. Results survive a restart.

The number beside **Album art** in the sidebar is how many rows wait for a
decision (an album counts once), in libraries you can change. It is hidden at
0 and while the feature is off, and is updated when the dashboard loads, when a
run finishes and after a decision; it does not poll.

## Custom search

When none of the covers is right, **Custom search** (under a row on Album art,
and in the one-file dialog) lets you type the artist and the album or song to
search for. It starts from the tags with featured artists and mix or version
notes removed, such as "(ft. Someone)" or "(Dance Mix)"; edit it as you like,
for example to add a second artist the release is credited to. Choose iTunes,
or MusicBrainz for an album search. Covers it finds are added after the ones
already there, and none is applied until you pick it.

A catalog's passing server errors are retried a couple of times. A lookup that
still could not be answered is listed under **Nothing found** with the reason, so you can search it by hand; the next run asks again by itself. In a
run over several tracks, an album with no confident match is also searched by
song title, and what that finds always waits for you to choose.

The text you type is used only for that search. Applying a cover found this way
writes what applying any cover writes; the track's artist and title are not
changed.

## What is sent, and where

A lookup sends **the artist, album and title text** of the track or album being
looked up (or what you type into a custom search), or, when the file already carries one, **the release's catalog id**
(see [Catalog ids](#catalog-ids-written-into-your-files)). Nothing else: no
file name or path, no other tags, no server name or id, no user name, no
cookies.

It may contact only these hosts, and refuses any other, including when a
catalog redirects somewhere else:

| Host | Who runs it | What for |
|---|---|---|
| `itunes.apple.com` | Apple (iTunes Search API) | searching for albums and songs |
| `*.mzstatic.com` | Apple | the cover images |
| `musicbrainz.org` | MetaBrainz Foundation (MusicBrainz) | searching when iTunes has no confident match, or when you choose it in a custom search |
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
- **Album, genre and date.** A missing value or a placeholder ("Unknown
  Album", a genre of "Other") is filled. A value the file already has is kept,
  unless the person applying ticks **replace** for that field (in the one-file
  dialog, or **Replace existing** on the Album art page); an automatic apply
  never replaces one. The date is written as the year of the release the cover
  came from, which for a reissue is the reissue's year. Genre comes from iTunes
  only.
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
