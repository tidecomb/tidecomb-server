// srt.ts: SRT parse + render for the subtitle editor (web/src/subtitles.tsx).
//
// The server never grows an SRT parser — it only renders one
// (subwrite.renderSRT) — per the enhance-subtitles item's own decision.
// This is that parser's one and only home: the editor needs it twice,
// once to seed its rows from GET .../subtitles?format=srt, and once for
// the raw-SRT view's "Apply". renderSRT here mirrors subwrite's rendering
// rules exactly, so the raw view always shows the document the server
// would actually write, not a preview that could disagree with it.
//
// Finding 11 (no test runner in web/) means this leans on the server's
// own round-trip test rather than a unit test of its own — correctness
// here is "produces what subwrite.renderSRT produces, parses what it
// emits", not independently verified in isolation.

// EditCue is one subtitle cue in the editor's own working state: seconds,
// not the timestamp strings SRT stores them as — the same "server-side
// offsets, client sends plain numbers" convention chapterInput/
// subtitleCueInput already use.
export interface EditCue {
  start: number;
  end: number;
  text: string;
}

// ParseSRTError names the 1-based line where parsing gave up, so the raw
// view's "Apply" can point at exactly what needs fixing instead of a bare
// "invalid SRT".
export class ParseSRTError extends Error {
  line: number;
  constructor(line: number, message: string) {
    super(`line ${line}: ${message}`);
    this.line = line;
  }
}

const TIME_RE = /^(\d{2}):(\d{2}):(\d{2})[,.](\d{3})$/;

function parseTime(raw: string, line: number): number {
  const m = TIME_RE.exec(raw.trim());
  if (!m) throw new ParseSRTError(line, `not a valid timestamp: "${raw.trim()}"`);
  const [, h, mi, sec, ms] = m;
  return Number(h) * 3600 + Number(mi) * 60 + Number(sec) + Number(ms) / 1000;
}

// parseSRT parses an SRT document into cues, in file order. Tolerant of
// CRLF line endings, a missing trailing blank line, and an index line
// that disagrees with position (it's read and discarded — cues are
// ordered by where they sit in the file, not by what the index number
// says, the same as every real SRT consumer). A malformed timing line is
// the one thing this refuses to guess past.
export function parseSRT(doc: string): EditCue[] {
  const lines = doc.replace(/\r\n/g, "\n").split("\n");
  const cues: EditCue[] = [];
  let i = 0;
  while (i < lines.length) {
    while (i < lines.length && lines[i].trim() === "") i++;
    if (i >= lines.length) break;

    // The index line is conventional, not load-bearing, so it is simply
    // skipped when present rather than validated against position.
    if (/^\d+$/.test(lines[i].trim())) i++;
    if (i >= lines.length) throw new ParseSRTError(i, "expected a timing line, found end of file");

    const timingLineNo = i + 1;
    const timingLine = lines[i];
    const parts = timingLine.split("-->");
    if (parts.length !== 2) {
      throw new ParseSRTError(timingLineNo, `expected "start --> end", got "${timingLine.trim()}"`);
    }
    const start = parseTime(parts[0], timingLineNo);
    // The end side may carry position cues (X1:.. etc.) after the
    // timestamp; only the leading token is a time.
    const end = parseTime(parts[1].trim().split(/\s+/)[0] ?? "", timingLineNo);
    i++;

    const textLines: string[] = [];
    while (i < lines.length && lines[i].trim() !== "") {
      textLines.push(lines[i]);
      i++;
    }
    cues.push({ start, end, text: textLines.join("\n") });
  }
  return cues;
}

// minCue mirrors subwrite's own minCue (100ms) — the span given to a cue
// whose end is not after its start, rather than dropping it: the words
// were said.
const MIN_CUE = 0.1;

// cleanText mirrors subwrite's cleanText exactly: trims each line, drops
// blank lines inside the cue (one would terminate it early in real SRT
// and shift every later index), and neutralizes "-->" so it can't be
// mistaken for a timing line.
function cleanText(s: string): string {
  return s
    .split("\n")
    .map((l) => l.trim().replace(/-->/g, "->"))
    .filter((l) => l !== "")
    .join("\n");
}

function srtTime(seconds: number): string {
  const ms = Math.floor(Math.max(0, seconds) * 1000);
  const h = Math.floor(ms / 3600000);
  const m = Math.floor((ms / 60000) % 60);
  const s = Math.floor((ms / 1000) % 60);
  const pad = (n: number, w = 2) => String(n).padStart(w, "0");
  return `${pad(h)}:${pad(m)}:${pad(s)},${pad(ms % 1000, 3)}`;
}

// renderSRT renders cues as an SRT document, mirroring
// internal/subwrite.renderSRT/cleanText exactly: sort by start, renumber,
// drop a cue whose text is empty once cleaned, give a zero-length or
// reversed cue a 100ms minimum span, and clean every cue's text. The
// server re-applies these same rules on save regardless of what this
// renders — this exists so the raw-SRT view shows the viewer the same
// document the save would actually write, not a preview that could
// disagree with it.
export function renderSRT(cues: EditCue[]): string {
  const sorted = [...cues].sort((a, b) => a.start - b.start);
  const blocks: string[] = [];
  let n = 0;
  for (const c of sorted) {
    const text = cleanText(c.text);
    if (text === "") continue;
    const end = c.end > c.start ? c.end : c.start + MIN_CUE;
    n++;
    blocks.push(`${n}\n${srtTime(c.start)} --> ${srtTime(end)}\n${text}\n`);
  }
  return blocks.join("\n");
}
