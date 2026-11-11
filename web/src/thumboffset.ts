// Format/parse helpers for the library's default video-thumbnail seek
// offset (settings.tsx's ThumbTimeConfig).
//
// Blank means "use the built-in default". A literal 0 is never sent as a
// real value — it's the wire's "revert to default" sentinel — so a user
// who types 0 is silently pinned to 0.1s instead: a hundredth of a second
// into a fade-in is indistinguishable from frame zero, and this way "0"
// never means two different things depending on where you look at it.
export const DEFAULT_THUMB_TIME = 5;

export function formatThumbOffset(v: number | undefined): string {
  return v ? String(v) : "";
}

// Returns null for input that doesn't parse as a non-negative number.
export function parseThumbOffset(raw: string): number | null {
  const trimmed = raw.trim();
  if (trimmed === "") return 0; // clear -> use the default
  const n = Number(trimmed);
  if (!Number.isFinite(n) || n < 0) return null;
  const truncated = Math.trunc(n * 10) / 10; // 1 decimal place, truncated
  return truncated === 0 ? 0.1 : truncated;
}
