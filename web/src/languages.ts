// Language lists for the server's language setting and for a new subtitle
// track. Names come from the browser (Intl.DisplayNames) so this file holds
// codes only, and a translated dashboard later gets translated names free.

// SERVER_LANGUAGES mirrors db.Languages: the languages the dashboard is
// available in. The server refuses anything else, so this moves only with a
// translation (TC-0220, multi-language support, not yet designed).
export const SERVER_LANGUAGES = ["en"];

// SubtitleLanguage pairs the ISO 639-2 code a subtitle track stores (what
// the MP4 muxer keeps, and what SubtitleTrack.language reads back) with the
// ISO 639-1 code a BCP 47 tag like the server language starts with.
export interface SubtitleLanguage {
  code: string; // ISO 639-2, stored on the track
  short: string; // ISO 639-1
}

// SUBTITLE_LANGUAGES is the Add track picker's short list. Anything else is
// typed as a three-letter code ("Other…"), which the server stores as given.
export const SUBTITLE_LANGUAGES: SubtitleLanguage[] = [
  { code: "eng", short: "en" },
  { code: "spa", short: "es" },
  { code: "fra", short: "fr" },
  { code: "deu", short: "de" },
  { code: "ita", short: "it" },
  { code: "por", short: "pt" },
  { code: "nld", short: "nl" },
  { code: "swe", short: "sv" },
  { code: "nor", short: "no" },
  { code: "dan", short: "da" },
  { code: "fin", short: "fi" },
  { code: "pol", short: "pl" },
  { code: "ces", short: "cs" },
  { code: "rus", short: "ru" },
  { code: "ukr", short: "uk" },
  { code: "ell", short: "el" },
  { code: "tur", short: "tr" },
  { code: "heb", short: "he" },
  { code: "ara", short: "ar" },
  { code: "hin", short: "hi" },
  { code: "tha", short: "th" },
  { code: "vie", short: "vi" },
  { code: "ind", short: "id" },
  { code: "zho", short: "zh" },
  { code: "jpn", short: "ja" },
  { code: "kor", short: "ko" },
];

// UNKNOWN_LANGUAGE is mov's "not stated" (subwrite.UnknownLanguage).
export const UNKNOWN_LANGUAGE = "und";

// languageName is a code's display name in English, or the code itself when
// the browser cannot name it. "und" reads as "Unspecified", not ICU's "root".
export function languageName(code: string): string {
  if (!code || code === UNKNOWN_LANGUAGE) return "Unspecified";
  try {
    const name = new Intl.DisplayNames(["en"], { type: "language" }).of(code);
    return name && name !== code ? name : code;
  } catch {
    return code;
  }
}

// subtitleLanguageFor picks the subtitle code matching a BCP 47 tag (the
// server language, e.g. "en" or "en-GB"), or "und" when the short list has
// none.
export function subtitleLanguageFor(tag: string | undefined): string {
  const primary = (tag ?? "").toLowerCase().split("-")[0];
  return SUBTITLE_LANGUAGES.find((l) => l.short === primary)?.code ?? UNKNOWN_LANGUAGE;
}

// isLanguageCode accepts what "Other…" may submit: three lowercase letters.
export function isLanguageCode(s: string): boolean {
  return /^[a-z]{3}$/.test(s);
}
