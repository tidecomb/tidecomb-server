// Chapter thumbnails: the small picture beside each row of the Chapters tab
// (TC-0258). There is no endpoint of their own. Each is an ordinary
// GET /files/{id}/thumb?t=&w=, so the client decides which second to ask for,
// and every client uses the rule in chapterThumbTime below (it is written
// down for the native ones on `chapter_thumbnail_offset` in openapi.yaml).
//
// The defaults and bounds mirror internal/config/config.go.
import { noVideoStream } from "./api";
import type { Chapter, Library, MediaFile } from "./api";

export const DEFAULT_CHAPTER_THUMB_OFFSET = 2;
export const MAX_CHAPTER_THUMB_OFFSET = 60;

// chapterThumbOffset resolves a library's stored offset. 0 is a real value
// (the chapter's first frame), so only an absent field, which means a server
// older than the setting, takes the default. Never `||` here.
export function chapterThumbOffset(lib: Pick<Library, "chapter_thumbnail_offset">): number {
  return lib.chapter_thumbnail_offset ?? DEFAULT_CHAPTER_THUMB_OFFSET;
}

// chapterThumbSource says whether a file's chapters get pictures, and with
// which offset: the one gate the Chapters tab and the chapter editor share.
// undefined means rows of text alone. It waits for the library's record,
// because asking with a guessed offset would render a second set once the
// real one arrived.
export function chapterThumbSource(
  file: MediaFile,
  isVideo: boolean,
  mounted: boolean,
  lib?: Library,
): { file: MediaFile; offset: number } | undefined {
  return isVideo && mounted && !noVideoStream(file) && lib && lib.chapter_thumbnails !== false
    ? { file, offset: chapterThumbOffset(lib) }
    : undefined;
}

// chapterThumbTime is the whole second chapter i's picture is taken from: the
// chapter's start rounded up, plus the offset, held before the next chapter's
// start (the end of the file for the last chapter). The start always wins: a
// chapter too short to contain a whole second still gets its rounded-up
// start, never a frame from the chapter before it.
//
// undefined means no picture: a last chapter that starts within the file's
// final second has no whole second left. /thumb must not be asked anyway,
// because past the last frame it answers with the file's first one.
//
// Whole seconds because /thumb rounds t to one. Rounding here instead is what
// keeps 90.4 from becoming 90, a frame of the previous chapter.
export function chapterThumbTime(
  chapters: Chapter[],
  i: number,
  offset: number,
  duration?: number,
): number | undefined {
  const first = Math.ceil(chapters[i].start);
  if (duration && first >= duration) return undefined;
  const limit = chapters[i + 1]?.start ?? duration ?? chapters[i].end ?? Infinity;
  const last = Math.ceil(limit) - 1; // the last whole second before the limit
  return Math.max(first, Math.min(first + offset, last));
}
