// Hover-preview constants shared by the settings card (this stage) and the
// grid hover slideshow (stage 4). Mirrors config.go's built-in defaults and
// bounds in internal/config/config.go — keep the two in sync.
//
// A library's hover_preview_* fields are raw stored values where 0 means
// "use the built-in default", the same convention as thumb_time
// (thumboffset.ts). There is deliberately no server endpoint that resolves
// these — the client applies the same fallback the server does, so a
// library record already in hand is enough.

export const DEFAULT_HOVER_PREVIEW_FRAMES = 5;
export const MIN_HOVER_PREVIEW_FRAMES = 2;
export const MAX_HOVER_PREVIEW_FRAMES = 10;

// Provisional: 320 is a 1.875x upscale of an L-grid tile at 2x device
// pixel ratio. It stays the default only until stage 4's real-hardware
// comparison against 480/640 settles it.
export const DEFAULT_HOVER_PREVIEW_WIDTH = 320;
export const HOVER_PREVIEW_WIDTHS = [160, 320, 480, 640];

export const DEFAULT_HOVER_PREVIEW_INTERVAL_MS = 600;
export const MIN_HOVER_PREVIEW_INTERVAL_MS = 200;
export const MAX_HOVER_PREVIEW_INTERVAL_MS = 5000;

// HOVER_DWELL_MS is how long the pointer must sit on a tile before the
// slideshow starts — stops it firing on a pointer merely crossing the
// grid. A constant, not a setting: the item names it as one of the
// settings that stay constants (named and documented for a future
// "Advanced" surface, not shipped as UI).
export const HOVER_DWELL_MS = 250;

export function hoverPreviewFrameCount(frames: number | undefined): number {
  return frames || DEFAULT_HOVER_PREVIEW_FRAMES;
}

export function hoverPreviewWidth(width: number | undefined): number {
  return width || DEFAULT_HOVER_PREVIEW_WIDTH;
}

export function hoverPreviewIntervalMs(ms: number | undefined): number {
  return ms || DEFAULT_HOVER_PREVIEW_INTERVAL_MS;
}

// loopSeconds is the derived line the settings card shows beside the
// frame-count and interval fields: how long one full slideshow cycle
// takes. It is the only place the N-versus-interval trade is visible where
// it is actually made — see the tracker item's finding on why a large N
// buys little in ordinary hover use.
export function hoverPreviewLoopSeconds(frames: number, intervalMs: number): number {
  return (frames * intervalMs) / 1000;
}

// prefersReducedMotion gates the grid slideshow's cycling (stage 4): a
// reduced-motion viewer still gets the "what is this?" benefit of one
// sampled frame in place of the poster on hover, just never a cycle
// through the rest of the set.
export function prefersReducedMotion(): boolean {
  return typeof matchMedia === "function" && matchMedia("(prefers-reduced-motion: reduce)").matches;
}
