# Setup and usage

The command is `tidecomb`.

## Libraries

There is **no config file**. Library definitions live in the SQLite
database and are managed with the `tidecomb library` subcommands or the
dashboard's Settings > Libraries page. A library has:

| field | notes |
|-------|-------|
| `id` | stable key referenced by the database and CLI; lowercase `[a-z0-9_-]`, starts with a letter/digit, ≤ 40 chars |
| `name` | display name (defaults to id) |
| `path` | absolute base path; must exist when the library is *added* (an *edit* may repoint it to a not-yet-mounted path) |
| `type` | `mixed`, `video`, `photo`, or `audio` (`photos`/`music` accepted as aliases). `mixed` indexes every kind of media in the folder and is the dashboard's default for a new library; pick a narrower type to index only one kind |
| `structure` | optional destination-path template used by the organize action and by uploads (e.g. `{genre}/{rating}/{artist} - {title}`, or `{year}/{month"/"}{filename}` for a date tree that keeps camera filenames). Empty means the library is never reorganized: Organize is unavailable and every upload goes to the inbox. The dashboard offers ready-made layouts for each type, keeps the pattern editable, and shows where a few sample files would land as you change it |
| `columns` | optional list-view column selection (dashboard-managed; falls back to a per-type default) |

In the dashboard, **Browse…** beside **Path** picks a folder instead of typing
it (global admins only). It shows the folders on the **server**, not on the
device you are browsing from. Hidden folders (names starting with a dot) and
files are not listed, and a very large folder shows only its first 1000
subfolders. Typing or pasting the path always works. If the server is not
allowed to read a folder, the dialog says so; on a Mac, check System Settings >
Privacy & Security on the server's Mac, where a permission prompt may also
appear. Choosing a folder fills in **Name** (and so the id) with the folder's
name, unless you have already typed a name of your own.

Creating a library in the dashboard starts its first scan straight away; its
progress shows in the library's row, as if you had clicked **Scan**.

**Home screen.** Settings > Libraries also sets what **All libraries** shows
before anyone searches or picks a library: **Newest media** (the default: every
file you can read, newest capture date first) or **Blank** (just the search
prompt). It applies to every user of the server.

**Language.** Settings > Server sets the server's language. Each account also
has its own language: **Auto** (the default) or one language. An admin sets it
on the user's form under Settings > Users, and each user can change their own
under Settings > Account. Auto uses the browser's language when the interface
is available in it, and otherwise the server's language. The interface is only
in English for now. Spanish can already be chosen while its translation is
being written, but still shows English. The server's language is also the
default language of a new subtitle track.

Add / edit / remove from the CLI:

```sh
tidecomb library add --id videos --name Videos --path /path/to/media/videos --type video
tidecomb library edit videos --path /new/path        # only the flags you pass change
tidecomb library remove videos                      # drops the library and its index rows (files on disk untouched)
tidecomb library list                               # id, name, type, mounted/missing (status), path
```

(If `--id` is omitted on `add`, it is derived from `--name`.) The
dashboard offers the same, plus a per-library **Scan** button and a
per-library **page** (`#/libraries/{id}`). For an admin, that page holds
every setting of the library in one form (general, browsing, scanning and
maintenance, video), saved together: changed settings are marked, a bar at
the bottom offers **Save** and **Discard**, and leaving with unsaved changes
asks first. **Remove library** is in the page's danger zone at the end.

All records store paths *relative* to the library base path, so a
library can be moved (new drive, container volume mount) by only editing
its `path` — the database does not change. The path may be edited even
while the library is offline.

**Offline libraries**: when a library's base path is missing at scan
time, the scan is skipped and its records are always kept — the library
is *offline* but stays fully searchable/browsable read-only from the
index (there is no separate "removable" flag; this is the unconditional
behavior, and a purge never runs against a missing path). Playback,
download, and metadata/chapter editing need the actual files and are
unavailable while offline. When *adding* a library the path must exist,
but it may later be repointed to a not-yet-mounted location.

## Database

The database is an **embedded SQLite file** — there is no database
service to run. Its location comes from `--db-path` or
`$TIDECOMB_DB_PATH`; the default is `index.db` in the config
directory (`~/.config/tidecomb/` on Linux). The file (and its
parent directory) and the schema are created automatically on first use.

The **files index** is derived — the media files are the source of
truth — so it can be rebuilt with `tidecomb scan` at any time. Note the same
database file also holds authoritative state that is *not* derived
(library definitions, user accounts, sessions), so deleting the whole
file discards those too; a schema-version bump only rebuilds the derived
index and preserves the control-plane tables. The dashboard's thumbnail
cache lives separately under `--data-dir` / `$TIDECOMB_DATA_DIR`
(default user cache dir).

## Scanning

```sh
tidecomb scan              # all libraries
tidecomb scan videos       # one library
```

Each scan: walks the base path, upserts every video file (by extension:
mp4, m4v, mkv, mov, avi, webm, mpg, mpeg, wmv, flv, ts), detects
changes by size+mtime, purges records whose files are gone, updates
library stats, then extracts metadata for new/changed files only.

- Dot-directories are skipped: `.Trash-1000` and friends on removable
  drives, and the library's own `.tc-trash/` (see "Deleting files").
- Metadata phase flags: `--jobs N` (default 8 parallel workers),
  `--refresh-all` (re-extract everything), `--skip-metadata`.
- `--verify` additionally re-reads each file's head+tail content
  signature and re-extracts on a mismatch. Use it after some *other*
  tool has edited tags in a way that preserved both the modification
  time and the file size — a plain scan cannot see that. It reads
  ~128 KiB per file, far less than `--refresh-all`, but because it
  samples only the first and last 64 KiB it is a strong check rather
  than a proof.

All three tiers are also reachable from the dashboard, so routine
re-indexing needs no shell: **Settings → Libraries**, then the **Scan**
button (the default tier) or the **⋯** menu beside it for *Check files
for damage* (`--verify`) and *Rebuild all metadata* (`--refresh-all`).
Dashboard scans run in the background — the row shows live progress, and
closing the tab does not stop the scan. For what each kind of scan checks
and where its findings appear, see [scanning.md](scanning.md).
- Descriptive tags are read natively from MP4 `ilst` atoms — including
  the `rate` (star rating) atom and freeform tags like CATALOGNUMBER,
  which ffprobe/ffmpeg do not expose. Technical fields come from
  `ffprobe`.

### Rating semantics

Two on-disk rating scales are normalized to 0–5 stars:

- percent scale (Kid3 default): `stars × 20` → 20/40/60/80/100
- ID3 POPM scale: 1, 64, 128, 196, 255 → 1–5

A file without a `rate` atom is unrated. Find untagged files with
`tidecomb search --missing rating` and add ratings in bulk from the dashboard
(multi-select → bulk edit).

### Dates

The `date` field stores the tag text as-is (`2022` or `2022-05-01`),
preserving whatever granularity the tag has. Beware: some players
(e.g. VLC) truncate full dates to the year when they save metadata.

## Photo libraries (type: photo)

`type: photo` (alias `photos`) libraries index images instead of
videos: jpg, jpeg, png, heic, heif. Metadata is extracted with
**exiftool** (required on PATH for photo scans) from EXIF and XMP —
one pipeline for JPEG and HEIC alike.

Field mapping:

| DB field | Source |
|----------|--------|
| `date` | EXIF `DateTimeOriginal`, normalized to `YYYY-MM-DD HH:MM:SS` |
| `rating` | **XMP `Rating` (0–5)** — the cross-tool star standard written by Lightroom, digiKam, Windows Explorer, XnView. Set it from the dashboard (click the stars under a photo, or press `0`–`5`), or externally with e.g. `exiftool -Rating=4 photo.heic`. A photo without an XMP `Rating` is unrated |
| `album` | the file's **parent directory name** (there is no in-file album standard) — e.g. `2026/03 - Example Trip/IMG_x.heic` → album `03 - Example Trip` |
| `title`, `comment` | XMP/IPTC Title and ImageDescription/Description |
| `width`, `height` | image dimensions |
| `camera`, `gps_lat`, `gps_lon` | EXIF camera model and GPS coordinates (photo-specific table) |

Like video ratings, everything lives in the files themselves — the
database is just an index, and any XMP-aware tool sees the same data.
Dashboard edits write back into the file (exiftool), so a rescan
reproduces exactly what you see. Editable photo fields are `title`,
`comment` (the EXIF/XMP description), `date` and `rating` — the ones the
scanner reads back; `album` is derived from the directory, so it is
changed by moving the file, not by editing a tag.

In the dashboard, photo libraries browse as a thumbnail grid; the
detail page shows a converted JPEG (browsers other than Safari cannot
display HEIC), the camera, and a map link for GPS. ffmpeg handles the
conversions including Apple's tiled HEICs and EXIF auto-rotation
(ffmpeg ≥ 7 recommended; verified on 8).

## Audio libraries (type: audio)

`type: audio` (alias `music`) libraries index m4a, m4b, mp3, flac,
ogg, opus, aac, wav, and wma, expecting the Plex-style
`ARTIST/ALBUM/track` layout.

- **m4a is an MP4 container**, so tags are read by the same native
  parser as video — including the **`rate` star-rating atom**, written
  identically by Kid3 (`kid3-cli -c 'set rating 80'` = 4 stars on the
  0–100 scale). Kid3 also writes a freeform iTunes RATING tag
  alongside, so ratings survive across tools.
- Other formats (mp3/flac/ogg/...) get their tags via ffprobe
  (ID3/Vorbis: title, artist, album, genre, comment, date, track).
  Their rating frames (e.g. ID3 POPM) are not read yet — use m4a if
  ratings matter.
- Missing tags fall back to the directory layout: artist ← first path
  segment, album ← parent directory, title ← filename.
- Technical metadata per file: duration, codec, bitrate, sample rate,
  channels, and track number (audio-specific table).

In the dashboard, audio files play in an inline audio player with
embedded cover art shown when present.

### Artwork

Tidecomb **shows the artwork that is already inside your audio files**. It
never generates a picture, and it only looks one up online when the server's
admin has turned on [online artwork lookup](artwork-lookup.md) (off by
default) and someone runs a lookup. Otherwise, use a tag editor, or the music
app that built your library, to embed artwork; the next scan picks it up. A
separate tool can also hand Tidecomb a picture to store in a track: see
[Setting artwork](#setting-artwork-from-another-tool).

- **Only embedded pictures count.** A `folder.jpg` or `cover.jpg` sitting
  beside the tracks is not used.
- **One picture per track.** A file can carry several (front, back,
  booklet); Tidecomb shows the **first** one, which is the picture Apple
  Music and iTunes show.
- **Where it appears:** list rows, grid tiles (square, so the cover isn't
  cropped), the track page, and, in the iPhone/iPad and Android apps, the
  lock screen and notification while a track plays. A synced collection
  keeps its artwork for offline use.
- **A track with no artwork is normal.** It shows a small music note and
  costs nothing: the app knows from the scan and doesn't ask the server
  for a picture it doesn't have.

### Setting artwork from another tool

`PUT /api/files/{id}/artwork` embeds a picture in one track. The request body
is the picture itself, JPEG or PNG, and the track's library needs write access
(the API token works):

```sh
curl -X PUT --data-binary @cover.jpg \
  -H "Authorization: Bearer $TOKEN" -H "Content-Type: image/jpeg" \
  "http://server:8080/api/files/<file-id>/artwork"
```

- **The picture is embedded exactly as sent.** Tidecomb doesn't resize or
  re-encode it; a cover is at most 10 MB and 6000 px on its long edge.
- **mp3, m4a/m4b and flac** tracks only. Other formats are refused.
- **A track with no picture gains one; a track with one has it replaced.**
  A track that already holds **two or more** pictures (front and back cover,
  a booklet) is refused and left alone, because Tidecomb can't tell which one
  to replace. Tags, rating and the audio are never touched.
- The file is rewritten through a copy, so the library volume needs free space
  for about one track while it runs, and the library must be mounted
  read-write.
- It sets one track. To cover an album, send the same picture to each track.

Audio libraries open as a list. For a browsable wall of covers, switch the
library to **Grid** (the view switcher, or the library's default view in
*Settings → Libraries*). A library indexed before artwork was recorded needs
**Rebuild all metadata** once; see [Scanning](scanning.md).

### Volume Leveling

A collection gathers songs from many places, and a few are often much quieter
than the rest. Volume Leveling raises those few as they play. It is a setting
of each **audio** collection, which its owner or an admin chooses in the
dashboard, in the collection's settings under *Playback*. That applies to
everyone who plays the collection.

| Choice | What it does |
|---|---|
| **Off** | Every song plays as it is. |
| **Normal** (default) | Raises songs that are much quieter than the rest. |
| **Stronger** | Raises them further by holding down their loudest moments, which suits a car. The phone apps do this; a browser plays Stronger as Normal. |

An app from before a collection could be set to Stronger also plays it as
Normal. Choosing Stronger on the device itself, where its app offers it, works
either way.

In the Android, iPhone, iPad and Mac apps each device can choose for itself,
under *Playback…* in the collection's menu: the collection's setting, **Off**,
**Normal** or **Stronger**. That works offline too, and changes nothing for
anyone else.

- **It only raises.** Louder songs play as they are, and your files are never
  changed.
- **Only inside the collection.** The same song played from its library or
  from a search is not raised, and neither is a mixed collection.
- **The songs will not all sound alike.** A raised song can still be quieter
  than a loud one. Normal raises it by one fixed amount, and no further than its
  own loudest moment allows, so that raising it does not distort it.
- Choose Off for music that is meant to be quiet, such as classical.
- In a browser on an iPhone or iPad it has no effect; use the app there.

**The numbers.** After a scan the server [measures](scanning.md#measuring-loudness)
each song. The result is in the file's **Raw** tab:

```json
"loudness": { "status": "measured", "integrated_lufs": -16.6, "true_peak_dbtp": -8.3 }
```

| Value | Meaning |
|---|---|
| `status` | `measured`: both numbers are there. `silent`: nothing loud enough to measure. `unreadable`: the sound could not be decoded. |
| `integrated_lufs` | How loud the whole song is, in LUFS. Closer to 0 is louder; much of today's pop is between -10 and -6. |
| `true_peak_dbtp` | The song's loudest instant, in dB. 0 is full scale, and some songs are mastered slightly above it. |

With no `loudness` at all, the song has not been measured yet: scan the
library. Only `measured` songs are raised.

At Normal, a song quieter than **-9 LUFS** is raised to that level, unless its loudest
instant would pass **-1 dB**; then it is raised only as far as that. So the
boost is the smaller of `-9 - integrated_lufs` and `-1 - true_peak_dbtp`,
never below 0 and at most 12 dB. The song above asks for 7.6 dB but has room
for 7.3, so it gets 7.3. One at -14.1 LUFS with a peak of -6.6 asks for 5.1 and
has room for 5.6, so it gets 5.1.

## Searching

```sh
tidecomb search --genre Drama --min-rating 4    # criteria filters (AND-combined)
tidecomb search "road trip"                     # full-text (whole words, "phrases", -negation)
tidecomb search --artist smith -o json          # machine-readable output
tidecomb search --missing genre,rating          # files lacking key tags
tidecomb search --library videos --path Vacation --limit 20 --offset 20
```

- Criteria: `--library`, `--path` (substring), `--genre` / `--album` /
  `--album-artist` (exact, case-insensitive), `--artist` / `--comment`
  (substring), `--min-rating`, `--limit`, `--offset` (pagination).
- The positional full-text query (SQLite FTS5) searches title, artist,
  album, album artist, genre, comment, date, catalog number, and the
  relative path — so untagged files are still findable by filename. It
  matches **whole words** (with quoted phrases, `-negation`, and in-word
  prefix `wat*`).
- `--missing` accepts any metadata field (`title`, `artist`, `album`,
  `album_artist`, `genre`, `comment`, `date`, `catalog_number`,
  `rating`); `--missing rating` finds files with no rating tag.
- `-o tabular` (default) prints a table with the result count on
  stderr; `-o json` / `-o yaml` emit full records (all metadata and
  technical fields) with nulls omitted, safe to pipe.

## Finding duplicates

Two tools, because there are two different problems. Exact copies are cheap to
find because the index already knows every file's content signature. Re-encoded
or resized copies are the ones that quietly eat the most disk, and they are
only found by looking at what the files actually contain.

**Exact duplicates** — byte-identical copies — are found from the index alone,
with no file reads, by grouping on each file's stored content signature. In
the dashboard this is **Tools › Find duplicates › Identical**, with an
Images · Videos · Audio switch at the top of the page. It is instant and
always up to date.

**Similar media** — the same photo re-exported at another size, a video
re-encoded at a lower bitrate, one song ripped twice — shares no bytes and no
file size, so no signature can relate the copies. Finding those means decoding
and perceptually hashing the files, which takes minutes to hours, so the
dashboard keeps the result of the last scan: **Tools › Find duplicates ›
Similar**.

- **Anyone signed in can view the last report**, showing only files in
  libraries they can read. Cleanup works as in Identical: select copies (by
  hand or with a path pattern), then move, organize or delete them. Each
  action still needs write access to the file's library.
- **Only a global admin can run a scan** (Scan, then Rescan). The scan runs as
  a job, so it appears on the Jobs screen and can be cancelled from there.
  The previous report stays on screen and usable until the new scan succeeds.
  A failed or cancelled scan leaves the old report as it was.
- **Tolerance** (images and videos) sets how different two files may be and
  still match. Images show a per-file *difference*, where 0 means visually the
  same; videos and audio carry no per-file score.
- **The report is not rewritten as you clean up.** A deleted file drops out
  of its group, a group left with one file disappears, and the header counts
  how many files from the report have since been removed. That count is a
  hint to rescan. A file moved or organized within its library stays, at its
  new path.
- **Scans are never scheduled.** A scan reads every file of that kind in
  every library, so it runs only when an admin presses the button.
- If the server lacks the helper tool, the button is disabled and
  Settings › Server shows what is missing.

The same scan is available from the command line as `tidecomb similar`. It prints
its results rather than saving them as the dashboard's report:

```sh
tidecomb similar photo                    # every library that holds photos
tidecomb similar video videos movies      # just these two libraries
tidecomb similar audio -o json            # machine-readable
tidecomb similar photo --max-difference 15    # match more loosely (0-40, default 5)
```

- **One run spans libraries.** The same file held in two libraries is the
  usual finding, so all eligible libraries are compared together unless you
  name some. Mixed libraries are included for every kind. Offline libraries
  are skipped, and the run continues.
- **It reads file contents**, so on a large library this is tens of minutes to
  hours, not seconds. Hashes are cached under the data directory, so a second
  run skips the hashing it already did.
- **Progress is shown when you run it in a terminal** — czkawka draws its own
  bar, naming the phase (`Scanning files` → `Hashed n/N images` → `Compared
  image hashes of n/N`) with counts. Redirect the output and that bar disables
  itself, so an elapsed-time line is printed every 30s instead.
- **Results are grouped**, and within a group the first file is the one the
  others were compared against. `DIFF` is the perceptual distance from it —
  photos only; czkawka reports no per-file score for video or audio.
- **Nothing is deleted or modified.** The `ID` column is the record id, which
  is what the dashboard's bulk actions operate on.
- Files on disk but **not yet in the index** cannot be shown (they have no
  record id); they are counted and reported so a group is never quietly
  missing a copy. Run `tidecomb scan` first for complete results.
- Requires `czkawka_cli`. The container image and the macOS app bundle it; when you build from source it is
  optional and must be on `PATH`. Without it the command says so and does nothing; the exact-duplicate tool is
  unaffected.

### Tuning a slow or memory-hungry run

`--max-difference` (photos) and `--tolerance` (video) control how loosely
things match; `--ignore-same-size` hides matches the exact-duplicate tool
already covers. If a run on a big photo library is taking hours or eating
memory, the progress bar tells you which phase to attack:

- **Stuck in `Hashed n/N images`** — it is decoding every photo. This is the
  part the cache eliminates on the next run. `--min-size` (bytes) skips
  thumbnails and sprites, which are usually a large share of the file count
  and never what you are looking for.
- **Stuck in `Compared image hashes`** — this is the quadratic-ish part and
  the usual cause of a long tail. `--hash-size 8` (the default is 16) shrinks
  the comparison space substantially; a lower `--max-difference` also narrows
  it. Both trade some recall for a much faster run.
- **Using every core** — `--threads N` caps it, which matters if the server is
  doing anything else.

A first run over a large library is expected to be expensive; it is the
per-file decode that costs, and it only happens once per file version.

## Deleting files

There is no `tidecomb delete` — deleting is a dashboard action. Select files in
the browse view, then **Actions → Delete…**.

**Downloading files.** Tick the files you want (or select all) in a library
or a collection and choose **Actions → Download…**. They are saved as one ZIP, in
a single folder. The dialog shows the file count and size, and lists any file
that is not available. Downloads are limited to 2 GiB and 2,000 files; for more,
download in several selections. An interrupted download starts again from the
beginning, and unzipping needs room for a second copy until you delete the ZIP.

A collection's **Export JSON backup** (in its **⋯** menu) is different: it saves the list of
files, not the files.

A collection never offers Delete, neither its own page nor a file opened from
it, in the dashboard or the Apple app: there, **Remove from collection** takes
the file out of that collection and leaves it in its library. Delete from the
library instead.

Deleted files are **moved into the library's own trash**,
`<library>/.tc-trash/`, keeping their folder structure so you can see where
each came from. Their index records and collection membership are removed,
but the bytes are still there:

- **A delete does not free disk space** until you empty the trash. The trash
  sits on the library's own volume, so `du` will not drop before then.
- **Manage it from Settings → Libraries**, in the **Trash** section. It lists
  what every library you administer has in its trash, and lets you put files
  back, delete selected ones, or empty the whole thing.
- **Put back** returns a file (from its own button), or the ticked files, to
  the folder it was deleted from. If the name has been taken since, a number
  is added (`beach (2).mp4`); nothing is overwritten. The file itself is not
  changed, but it does **not** rejoin the collections it was in.
- **Deleting from the trash — or emptying it — is permanent.**
- Managing the trash needs **admin rights on that library**, and the library
  must be online; an unreachable trash is not reported as an empty one.
- A scan never looks inside `.tc-trash`, so trashed files stay out of the
  index and out of search results even before you empty it.
- A file whose name is already taken in the trash gets a numeric suffix
  (`beach (2).mp4`); a delete never overwrites what is already there.
- An offline or read-only library refuses deletes, and the action is not
  offered for one.

`tidecomb convert` retires converted originals into the same directory.

## Arranging your collections

The gear next to **Collections** in the sidebar opens **Settings → Collections**, which lists
every collection you own or that was shared with you. There you can:

- **Reorder**: drag a row by the handle at its left.
- **Group**: choose **New group…**, then drag collections onto it. Tick several first to move
  them together. A group folds and unfolds in the sidebar.
- **Hide**: click the eye to take a collection, or a whole group, out of the sidebar. Its row
  dims and the eye is struck through; click it again to bring the collection back. It is
  still listed here and in **Add to collection**.
- **Sort by name**: puts groups first, then collections, each by name.

Click a collection's name to open it. The pencil at the end of its row opens its settings; on a
collection you can only read, it is an info icon that opens the same page without the form.
**Settings → Libraries** works the same way.

Without dragging: tick a collection, then use **Move up**, **Move down** or **Move selected to…**
above the list. A group's pencil renames, moves or deletes it. Deleting a group keeps its collections.
The arrangement is yours alone: it does not change a shared collection for anyone else, and the
phone and tablet apps do not use it.

## The file's page

A file's page shows a pencil (**Edit metadata**) and three menus next to its title:

- **File**: download, rename, move to a folder, organize, add to a
  collection, and delete.
- **Edit**: metadata, chapters, subtitles, thumbnail, and cutting a video or
  an audio file.
- **Tools**: convert, encode, transcribe, check for damage, repair, and
  copying metadata between the file and the index.

Which items appear depends on the kind of file and on your access to its
library. On a narrow screen the three menus share one **⋯** button.

**Chapters.** A file with chapters has a **Chapters** tab below the player.
Click a row to play from there; the chapter being played is highlighted. For a
video, each row has a small picture taken from the video, made the first time
the row is on screen and then kept, so a file you have not opened before
fills in over a few seconds. The file itself is not changed. Two settings on the
library's page, under **Video > Chapters**, control them: **Chapter thumbnails**
turns them off, and **Offset** is how far into the chapter the picture is taken
(2 seconds unless you change it, 0 to 60), to get past a black frame or a fade.
It does not change where playback jumps to. The chapter editor (**Edit >
Edit chapters**) shows the same pictures, and a chapter you add gets one right away,
before you save.

**Rotating a photo.** **Edit > Rotate right** and **Rotate left** turn a
JPEG, HEIC or PNG photo (a screen capture, say) a quarter turn, for anyone who can edit its library. The change
is lossless: the server rewrites the setting in the file that says which way
up to show it, and leaves the picture itself alone. A program that ignores
that setting still shows the photo the old way, and more programs ignore it
in a PNG than in a JPEG. To undo, rotate the other
way. The **Resolution** under Details is the stored size, so it does not swap.
iPhone HEIC photos rotate whether they were taken upright or sideways. Some
files cannot be rotated: RAW photos get no menu items, and the page says why
when it refuses one, such as a HEIC with no rotation setting of its own
(which includes many made by converting another photo to HEIC).

**Rotating a video.** The same two entries turn an `.mp4`, `.m4v` or `.mov`
video, by the setting in the file that says which way up to show it, so nothing
is re-encoded and it is usually instant. Playback picks up where it was. A video
with its own cover picture (one you chose with **Pick thumbnail**, for example)
has the cover turned too; the server then writes a new copy of the file, which
takes a moment for a large one. A cover inside a `.mov` cannot be turned, so its
thumbnail stays the old way up and the page says so. Other formats need
**Convert to MP4** first. A synced copy on a phone downloads again, since the
file has changed.

**Cutting audio.** **Edit > Cut audio** trims the start and end of an `.m4a`,
`.mp3`, `.flac` or `.wav` file, for anyone who can edit its library. The editor
shows the cover art, a waveform (click it to load; it reads the whole file) and a
scrub bar. Move the playhead and press **i** to set the in-point and **o** to set
the out-point; the part between them is what is kept. The keys that move the
playhead are the ones the other editors use: **←/→** 20 seconds, **Shift+←/→** 1
minute, **,** and **.** 1 second, **[** and **]** 0.1 second, **Space** to play
and pause, and **?** lists them all. To judge a mark by ear, **Audition in**
plays the 2 seconds after the in-point and **Audition out** plays the 2 seconds
before the out-point, each stopping on its mark. Neither button has a key.
**Save cut** replaces the file and sends the original to the library's trash;
**Save as new** leaves the original alone and writes a sibling named like
`track (cut).m4a`. Tags, cover art and rating are kept. The cut runs as a job and
appears in the Job Queue.

A cut is never a lossy re-encode, but "lossless" differs by format. For `.m4a`
and `.mp3` the audio is copied, not decoded: the start is exact, and the end
falls on the end of the audio frame that holds it, so the file can run up to one
frame (about 23 ms for AAC, 26 ms for MP3) past the out-point, never short. The
editor's finest step is 0.1 second, so you will not see this while editing; the
finished job says where the cut landed. For `.flac` and `.wav` the audio is
decoded and written again with the same lossless codec, so the cut is exact to
the sample at both ends and the samples are identical, but the file's size can
differ a little from what the same length of the original took, and the cut takes
longer than a copy. Some files are refused with a message saying why: **Ogg**
files (Opus and Vorbis) cannot be cut losslessly, because a copy gets the start
wrong and drops the tags, and a file with **chapters** (an audiobook, say) is
refused, because trimming would silently lose or misplace them.

**Subtitles.** **Edit > Edit subtitles** is on every video, including one
with no subtitles yet. In the editor, **+ Add track** starts a new track:
pick its language (it defaults to the server's language, below), add cues,
and **Save**. The track is written into the file on that first save, beside
any tracks it already has. **Import…** starts a new track from an SRT
(`.srt`) or WebVTT (`.vtt`) file on your computer instead: check the timing
against the video, fix what needs fixing, then **Save**. Italics, bold and
underline are kept; positioning and speaker tags are dropped. An imported
track counts as your own, so **Transcribe** will not replace it. Other formats
(ASS/SSA, TTML) need converting to SRT first. A file with several text tracks shows a **Track**
picker above the cues. Picture-based subtitles (from a DVD or Blu-ray) are
not listed, because they hold images rather than text. Only an MP4-family
file (`.mp4`, `.m4v`, `.mov`) can take a new track; convert others with
**Tools > Convert to MP4** first.

### Keyboard shortcuts

Press **?** on a file's page (or click the **ⓘ** at the right of its title row) to list the keys that work for
that file. They include:

| Key | Does |
|---|---|
| Space | Play / pause (video) |
| ← / → | Back / forward 20 seconds (video); previous / next photo in a slideshow |
| Shift+← / Shift+→ | Previous / next chapter, or 1 minute when there are none (video) |
| [ / ] | Previous / next chapter (video) |
| m | Mute / unmute (video) |
| c | Subtitles on / off (video with subtitles) |
| f | Fullscreen on / off |
| + / − | Zoom in / out (the **Fit** button above the zoom controls returns to the whole picture) |
| 0–5 | Set the rating (0 clears it) |
| e | Edit metadata |

## Repairing files

A file with a known structural problem (stray data after the media, a
file cut short by an interrupted copy, or an edit list that plays its
video twice) is reported by Validate and by library scans, and fixed
without re-encoding by **Repair file…** on the file's page. See
[repair.md](repair.md) for what it fixes and how, and
[scanning.md](scanning.md) for everything the checks look for.

## Screen sleep during playback

In the **iPhone, iPad and Mac app**, the screen stays on in fullscreen while
you are watching. On the file's page (not fullscreen), your device's normal
sleep settings apply.

| What's showing | On the file's page | In fullscreen |
|---|---|---|
| A video playing, or pausing to buffer | normal (the device usually stays on while it plays) | **stays on** |
| A paused or finished video | may sleep | may sleep |
| A video sent to a TV with AirPlay | may sleep; the TV keeps playing | may sleep; the TV keeps playing |
| Music or other audio | may sleep; audio keeps playing | may sleep; audio keeps playing |
| A single photo | may sleep | may sleep |
| A slideshow (auto-advance on) | may sleep | **stays on** until the last photo |

- Zooming into a photo pauses the slideshow, so the screen may sleep while
  you look around the photo.
- Low battery doesn't change any of this. Use your device's own Low Power
  Mode or sleep settings if you want to save power.
- **Web dashboard:** not yet. Your browser keeps the screen on while a video
  is playing, but not while it pauses to buffer or during a slideshow. When
  the dashboard gains this, it will only work when opened over `https://`
  (for example behind a reverse proxy or Tailscale), because browsers only
  allow it there.

## Library status

```sh
tidecomb library list           # id, name, type, mounted/missing (status), path
tidecomb library list -o json
```
