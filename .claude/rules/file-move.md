---
paths:
  - "internal/server/filemove.go"
  - "internal/server/organize.go"
  - "internal/fsmove/**"
  - "internal/layout/**"
  - "web/src/movefiles.tsx"
  - "web/src/organize.tsx"
---

# Moving and organizing files

**Moving** (`internal/server/filemove.go`): `POST /api/files/move[/summary]` relocates a selection into a caller-supplied `dest_dir` (library-relative, created on apply, optional cross-library `to_library`, `on_conflict` fail|rename) preserving record ids — the general form of the template-driven **organize** action (`internal/server/organize.go`), with which it shares one plan type (`plannedMove`) and executor (`applyMoves`); `cleanDestDir` rejects any dot-prefixed segment because the scan walk skips dot directories (which is what keeps `.tc-trash/` and `.tc-staging/` out of the index), and the gate is modelled on `libDeletable`, not `libOrganizable`, since a chosen destination needs no `structure` template.

The dashboard reaches it through **"Move to folder…"** in the selection bar → `MoveModal` (`web/src/movefiles.tsx`), which renders a second, **independent** folder tree from its own `useTreeState()` instance (sharing App's singleton would make the modal and the sidebar fight over one expansion state) plus a free-text destination field — the typed path *is* the "new folder" affordance, since `TreeChildren` derives the tree from indexed file paths and so cannot show a directory that does not exist yet, and `fsmove.Move` does the `os.MkdirAll` on apply.

Its summary is fetched on an **explicit Preview**, not in an effect: unlike every other bulk modal the plan depends on state edited *inside* the dialog, which auto-fetching would turn into a request per keystroke needing debounce + a stale-response guard.

The destination-library list mirrors `identity.canWrite` client-side (`session.admin || session.roles[id] === "admin"`) because **`Library.writable` reports the mount being read-write, not the caller's permission** (`/api/libraries` filters only on `canRead`), and an unwritable destination fails the whole request with 403 rather than as a per-file status.

See `TC-0018`.
