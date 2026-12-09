# Repairing files

Some media files have structural problems left over from whatever program
made or copied them. Most still play, and most apps show nothing wrong,
but they can cause surprising results: an encode that comes out twice as
long as the original, a player that stalls near the end, or a rating
that won't save. **Repair file** fixes the problems it knows about.

## What Repair does

- **Nothing is re-encoded.** Repair changes only the part of the file that
  is wrong, so picture and sound quality are untouched.
- **Your tags are kept.** Title, rating, keywords and the rest stay as
  they were, and the file keeps its place in your collections.
- **The original is safe if something goes wrong.** The fix is made to a
  copy next to the file, checked, and only then swapped in for the original.
  If any step fails, the original is left exactly as it was. When a repair
  has to rewrite the whole file (a file that was cut short), the original is
  also kept in the library's trash afterwards, so you can compare or go back.
- **It can't bring back what isn't there.** If part of a file is missing,
  Repair makes the rest play properly; only a backup restores the
  missing part.

## Finding files that need it

- **Validate** (select files, then *Validate (check for damage)…*, or the
  same action on a file's page) checks each file and lists any that need
  repair.
- **Check files for damage…** on a library checks every file, and an
  ordinary scan checks new and changed files. What they find appears in
  the **Damaged files** section of *Settings → Libraries*, across all
  your libraries, and in the **Diagnostics** section of each library's
  page.

Each finding names the file and says whether Repair can fix it. For more
on scans and the checks they run, see [scanning.md](scanning.md).

## Running a repair

Open the file, choose **Tools → Repair file…**, review what
it found, and click **Repair**. The dialog checks the file when it opens,
so it also tells you when there is nothing to repair. The finding clears
once the file is repaired.

You need edit access to the library, and the library must be online and
writable.

## What Repair can fix

| Problem | What it means | What Repair does |
|---|---|---|
| **Stray data after the media** | Another program left a few bytes (text, a fragment of a tag) after the end of the file. Nothing is missing, but the file isn't clean, and edits such as ratings are refused. | Removes the stray bytes. Nothing else changes. |
| **File was cut short** | The end of the file is missing, usually because a copy was interrupted. The file claims to be longer than it is, so players can stall or stop early near the end. | Ends the file cleanly at what is there, so it plays, seeks and edits normally. Everything that is present is kept; the missing end can't be recovered without a backup. Chapters past the new end are dropped. The original is kept in the library's trash until you empty it. |
| **Edit list that replays the file** | The file's edit list (its "play this part, then that part" instructions) plays the same video more than once, so the file reads (and encodes) longer than it really is. | Removes the duplicate entry. The file stays the same size and nothing else changes. |

A file with more than one of these problems gets all of them fixed in one
repair. More problems will be added to this table as Repair learns to fix
them.
