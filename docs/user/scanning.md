# Scanning and checking files

The server keeps an index of every file in your libraries: its tags,
technical details and where it lives. Scanning keeps that index in step
with the files on disk. Some kinds of scan also check files for problems.
This page covers the kinds of scan, what they look for, and where their
findings show up.

## Kinds of scan

| Scan | Where | What it reads | Use it when |
|---|---|---|---|
| **Scan** (the default) | *Settings → Libraries*, the **Scan** button; the nightly schedule; `tidecomb scan` | Only files that are new, or whose size or modification time changed | Routine: after adding, removing or editing files |
| **Check files for damage…** | The **⋯** menu beside Scan; `tidecomb scan --verify` | A small part (the first and last 64 KiB) of **every** file | After copying a library, restoring a backup, or when a file won't play or looks wrong |
| **Rebuild all metadata…** | The **⋯** menu; `tidecomb scan --refresh-all` | All the tags of every file, changed or not | Rarely. It is the slowest; use it when the index seems wrong across the board |

**Audio artwork after an upgrade.** Whether a track has embedded artwork is read
when its tags are read, and a routine scan re-reads only new or changed files. An
audio library indexed before this was recorded shows no artwork for its existing
tracks until you run **Rebuild all metadata…** on it once. Tracks added or changed
afterwards are picked up by the normal scan.

Dashboard scans run in the background. The library row shows progress,
and closing the tab doesn't stop the scan.

Libraries are scanned **one at a time**. Click Scan on several libraries
and the first one starts; the others show **Queued** and start in turn,
in the order you clicked. A scheduled scan waits its turn the same way.
Running them side by side would only make each slower, since they read
the same drives and write the same index. While a library is queued, it
can't be converted, encoded, cut or removed, just as while it is
scanning.

If a scan fails, the library shows **Last scan failed**; hover over it
for the reason. Scan again once that is fixed. Each library can scan on a
**schedule** (its page, *Schedule*), which runs the default Scan, never the
slower two.

### Measuring loudness

After a scan, the server measures how loud each new audio file is, so that
the apps can even out the volume of a collection where a few songs are much
quieter than the rest. The files themselves are not changed.

This reads each file from start to end, so the first time takes a while:
about 45 minutes for 10,000 songs on a network drive, less on a local one.
After that, only new and changed files are measured. It runs in the
background at low priority, as its own job in *Settings → Job Queue*, one
library at a time. Meanwhile other scans can run and you can use the library
as usual.

You can cancel the job there. What it has measured is kept, and the next scan
carries on with the rest. `tidecomb scan` measures too, once every library is
scanned; interrupting it is just as safe.

A file keeps its measurement when you edit its tags or move it. It is
measured again, after the next scan, when its audio may have changed: you cut
or repaired it, or replaced it with another file. **Rebuild all metadata…**
measures every file again. A silent file, or one that can't be decoded, is
noted as such and not tried again until it changes.

What the numbers mean, and how they are used, is under
[Volume Leveling](usage.md#volume-leveling).

### Scanning all libraries

**Scan all…**, above the library list in *Settings → Libraries*, scans
several libraries in one go. Pick the kind of scan and which libraries;
every library that is online starts ticked. They are scanned **one at a
time**, in list order, so only one library is ever being read. If another
scan is already running, it waits for that one to finish first, and
scheduled scans wait for it.

It runs in the background, like any dashboard scan, and shows as one job
in *Settings → Job Queue*. **Stop after this library** lets the library
being scanned finish and skips the rest. A library that is offline, or busy
with a conversion, encode or cut when its turn comes, is skipped and listed
with the reason in the summary.

For a few files rather than a whole library, select them (or open one)
and use:

- **Validate (check for damage)…**: the same checks as *Check files for
  damage*, for just those files. Files whose content changed are re-read;
  the rest are checked as they are.
- **Refresh metadata from file…**: re-reads the tags even if the file
  looks unchanged. Use it after replacing a file with a copy that has the
  same size and date.

## What the checks look for

The default Scan checks new and changed files as it reads them. *Check
files for damage* and Validate check every file you ask about. That is
the only way to catch a problem a file already had when it was first
added.

| Finding | What it means | What to do |
|---|---|---|
| **Could not read metadata** | The file's tags or technical details couldn't be read. The finding includes the reason from the tool that tried. | Often a damaged or unusual file; check that it plays. |
| **File was cut short** | The end of the file is missing, usually from a copy that was interrupted. The finding says how much playing time is gone. The rest plays normally. | **Repair file** ends it cleanly at what is there. Only a backup can bring the missing part back. |
| **Stray data after the media** | Another program left a few bytes after the end of the file. Nothing is missing, but the file isn't clean, and edits such as ratings are refused until it is. | **Repair file** removes the stray bytes. |
| **Edit list replays media** | The file's edit list plays its video more than once, so it reads (and encodes) longer than it really is. | **Repair file** removes the duplicate entry. |
| **Date could not be set** | A scan tried to give the file a date from its modification time (only when that setting is on) and the write didn't work. | Usually a format the server can't write tags into; set the date another way or leave it. |
| **Changed outside the app** | Not a problem: *Check files for damage* and Validate notice files edited by another program and re-read their tags. | Nothing. |

*Stray data*, *cut short* and *edit list* findings clear themselves the
next time the file is checked and found clean, for example after a repair
or a Validate. Until then they are kept: the diagnostics cleanup setting
trims old scan history, not findings about a file that is still damaged.
*Date could not be set* is kept the same way.

## Where findings show up

- **Settings → Libraries**: the **Damaged files** section, below Trash,
  counts the damaged files (cut short, stray data, edit list) in every
  library you manage. *Show* lists each one with its library, what was
  found and a link to the file, where *Repair file* is. A library with
  diagnostics off is named there as not recorded.
- **The library's page** (*Settings → Libraries*, then the library):
  its **Diagnostics** section lists what the last scans found, one row
  per file, with a link to each. The scan summary's counts link there
  too.
- **Validate's result** lists what it found in the files you picked,
  with links.
- **The file's page**: *Repair file…* checks the file when opened and
  says what, if anything, it can fix. See [repair.md](repair.md).

A library can turn diagnostics off (its page, *Diagnostics*). It then
keeps no findings at all.
