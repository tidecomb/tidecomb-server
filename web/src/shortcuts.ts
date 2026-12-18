// The keyboard shortcuts of the media view (#/file/{id}), as one table the
// "?" dialog reads. The handlers stay where they are; this table only
// describes them:
//
//   - detail.tsx, the photo key effect: f, + / -, arrows (queue / pan)
//   - detail.tsx, the page key effect: ?, e
//   - detail.tsx, InlineRating: 0-5
//   - player.tsx, Player's key effect: Space, arrows, Shift+arrows, [ ], m, c, f, + / -
//
// The chapter editor, subtitle editor and thumbnail picker have their own,
// smaller tables below (CHAPTER_EDITOR_SHORTCUTS, SUBTITLE_EDITOR_SHORTCUTS,
// THUMBNAIL_PICKER_SHORTCUTS), describing those files' key effects and the
// chapter title inputs' onKeyDown.
//
// A binding added, changed or removed in one of those handlers changes its
// row here in the same edit, or the dialog will promise a key that does
// nothing.

export type ShortcutKind = "video" | "audio" | "photo";

// Conditions under which a row applies, beyond the file's kind. A row with
// several needs all of them.
export type ShortcutWhen =
  | "session" // a play session (prev/next queue) is active
  | "chapters" // the file has chapters
  | "noChapters" // the file has none
  | "subtitles" // the file has a text subtitle track
  | "rate" // the viewer can set this file's rating
  | "edit"; // the viewer can open Edit metadata

export type ShortcutGroup = "Playback" | "Chapters" | "View" | "Photo" | "Queue" | "File";

// ShortcutRow is what the dialog draws: the keys and what they do.
export interface ShortcutRow {
  // Each entry is one key combination; alternatives are separate entries.
  keys: string[];
  label: string;
}

export interface Shortcut extends ShortcutRow {
  group: ShortcutGroup;
  kinds: ShortcutKind[];
  when?: ShortcutWhen[];
}

const ALL: ShortcutKind[] = ["video", "audio", "photo"];

export const SHORTCUTS: Shortcut[] = [
  // Player (video).
  { keys: ["Space"], label: "Play / pause", group: "Playback", kinds: ["video"] },
  { keys: ["←", "→"], label: "Back / forward 20 seconds", group: "Playback", kinds: ["video"] },
  {
    keys: ["Shift+←", "Shift+→"],
    label: "Back / forward 1 minute",
    group: "Playback",
    kinds: ["video"],
    when: ["noChapters"],
  },
  { keys: ["m"], label: "Mute / unmute", group: "Playback", kinds: ["video"] },
  {
    keys: ["c"],
    label: "Subtitles on / off",
    group: "Playback",
    kinds: ["video"],
    when: ["subtitles"],
  },
  {
    keys: ["[", "]"],
    label: "Previous / next chapter",
    group: "Chapters",
    kinds: ["video"],
    when: ["chapters"],
  },
  {
    keys: ["Shift+←", "Shift+→"],
    label: "Previous / next chapter",
    group: "Chapters",
    kinds: ["video"],
    when: ["chapters"],
  },

  // View: fullscreen and zoom, shared by the player and the photo viewer.
  { keys: ["f"], label: "Fullscreen on / off", group: "View", kinds: ["video", "photo"] },
  { keys: ["+", "-"], label: "Zoom in / out", group: "View", kinds: ["video", "photo"] },
  { keys: ["←", "↑", "→", "↓"], label: "Pan while zoomed", group: "Photo", kinds: ["photo"] },

  // Queue: only photos step with the arrows; video and audio keep them for
  // seeking, so their queue arrows stay click-only.
  {
    keys: ["←", "→"],
    label: "Previous / next (at fit)",
    group: "Queue",
    kinds: ["photo"],
    when: ["session"],
  },

  // File.
  { keys: ["0–5"], label: "Set the rating (0 clears it)", group: "File", kinds: ALL, when: ["rate"] },
  { keys: ["e"], label: "Edit metadata", group: "File", kinds: ALL, when: ["edit"] },
  { keys: ["?"], label: "Show these shortcuts", group: "File", kinds: ALL },
];

export const GROUP_ORDER: ShortcutGroup[] = ["Playback", "Chapters", "View", "Photo", "Queue", "File"];

// shortcutsFor returns the rows that apply to one file as the viewer sees
// it, grouped in display order. Pure, so it can be checked without a DOM.
export function shortcutsFor(
  kind: ShortcutKind,
  flags: Partial<Record<ShortcutWhen, boolean>>
): { group: ShortcutGroup; rows: Shortcut[] }[] {
  const rows = SHORTCUTS.filter(
    (s) => s.kinds.includes(kind) && (s.when ?? []).every((w) => flags[w])
  );
  return GROUP_ORDER.map((group) => ({
    group,
    rows: rows.filter((r) => r.group === group),
  })).filter((g) => g.rows.length > 0);
}

// The editors' playback keys, shared by the chapter and subtitle editors'
// tables (their key effects, and EditorTransport's button titles).
const EDITOR_PLAYBACK_ROWS: ShortcutRow[] = [
  { keys: ["Space"], label: "Play / pause" },
  { keys: ["←", "→"], label: "Back / forward 20 seconds" },
  { keys: ["Shift+←", "Shift+→"], label: "Back / forward 1 minute" },
  { keys: [",", "."], label: "Back / forward 1 second" },
  { keys: ["[", "]"], label: "Back / forward 0.1 second" },
  { keys: ["m"], label: "Mute / unmute" },
];

// CHAPTER_EDITOR_SHORTCUTS is the chapter editor's table (its ⓘ and ?).
// Unconditional, so it is already grouped rather than filtered per file.
export const CHAPTER_EDITOR_SHORTCUTS: { group: string; rows: ShortcutRow[] }[] = [
  { group: "Playback", rows: EDITOR_PLAYBACK_ROWS },
  {
    group: "Chapters",
    rows: [
      { keys: ["c"], label: "Add a chapter at the playhead and type its title" },
      { keys: ["Enter", "Tab"], label: "Finish the title and return to these shortcuts" },
      { keys: ["?"], label: "Show these shortcuts" },
    ],
  },
];

// SUBTITLE_EDITOR_SHORTCUTS is the subtitle editor's table (its ⓘ and ?).
// Retiming a cue is a mouse gesture, described in the editor's hint line.
export const SUBTITLE_EDITOR_SHORTCUTS: { group: string; rows: ShortcutRow[] }[] = [
  { group: "Playback", rows: EDITOR_PLAYBACK_ROWS },
  { group: "Editing", rows: [{ keys: ["?"], label: "Show these shortcuts" }] },
];

// THUMBNAIL_PICKER_SHORTCUTS is the thumbnail picker's table (its ⓘ and
// ?). Positioning the crop box is a mouse gesture, described in its hint.
export const THUMBNAIL_PICKER_SHORTCUTS: { group: string; rows: ShortcutRow[] }[] = [
  { group: "Playback", rows: EDITOR_PLAYBACK_ROWS },
  { group: "Thumbnail", rows: [{ keys: ["?"], label: "Show these shortcuts" }] },
];

// AUDIO_CUTTER_SHORTCUTS is the audio cutter's table (its ⓘ and ?). The
// audition buttons are mouse-only, described in the editor's hint.
export const AUDIO_CUTTER_SHORTCUTS: { group: string; rows: ShortcutRow[] }[] = [
  { group: "Playback", rows: EDITOR_PLAYBACK_ROWS },
  {
    group: "Cut",
    rows: [
      { keys: ["i"], label: "Set the in-point at the playhead" },
      { keys: ["o"], label: "Set the out-point at the playhead" },
      { keys: ["?"], label: "Show these shortcuts" },
    ],
  },
];
