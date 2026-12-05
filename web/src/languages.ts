// Language lists for the interface language and for a new subtitle track.
// Names come from the browser (Intl.DisplayNames) so this file holds codes
// only, and a translated dashboard later gets translated names free.
import { useEffect, useState } from "react";
import { api } from "./api";

// The interface languages are the server's list (db.Languages, sent as
// Settings.languages), never a copy here: one list, so the pickers cannot
// offer a language the server refuses, or miss one it accepts (TC-0220).
// It is fixed for the life of a server process, so it is fetched once.
let interfaceLanguages: Promise<string[]> | undefined;

function loadInterfaceLanguages(): Promise<string[]> {
  interfaceLanguages ??= api
    .settings()
    .then((s) => s.languages ?? [s.language])
    .catch((e) => {
      interfaceLanguages = undefined; // retry on the next mount
      throw e;
    });
  return interfaceLanguages;
}

// useInterfaceLanguages is the server's language list, undefined until it
// loads (or when it cannot be read: a picker then stays disabled rather
// than guessing).
export function useInterfaceLanguages(): string[] | undefined {
  const [langs, setLangs] = useState<string[]>();
  useEffect(() => {
    let live = true;
    loadInterfaceLanguages()
      .then((l) => live && setLangs(l))
      .catch(() => {});
    return () => {
      live = false;
    };
  }, []);
  return langs;
}

// UI_LANGUAGE is the language the interface is rendered in. English until
// translated strings exist; the t() stage of TC-0220 replaces it with the
// resolved language (account, else browser, else server).
export const UI_LANGUAGE = "en";

// languageOptionLabel is a picker's label for an interface language: its
// name in itself, then its name in the interface's language ("Español —
// Spanish", "简体中文 — Simplified Chinese"). The first is what someone who
// cannot read the interface recognizes; the second is what the person
// helping them does. A language shown in its own interface needs only one
// ("English" while the interface is English).
export function languageOptionLabel(code: string, ui: string = UI_LANGUAGE): string {
  const own = nativeLanguageName(code);
  const inUI = nameIn(code, ui);
  if (!inUI || inUI === own || primaryTag(code) === primaryTag(ui)) return own;
  return `${own} — ${inUI}`;
}

function primaryTag(tag: string): string {
  return tag.toLowerCase().split("-")[0];
}

// nameIn is code's name in the language ui, capitalized as a label ("inglés"
// becomes "Inglés"), or "" when the browser cannot name it.
function nameIn(code: string, ui: string): string {
  try {
    const name = new Intl.DisplayNames([ui], { type: "language" }).of(code);
    if (!name || name === code) return "";
    return name.charAt(0).toLocaleUpperCase(ui) + name.slice(1);
  } catch {
    return "";
  }
}

// nativeLanguageName is a language's name in that language ("Español",
// "English"), for a language picker: someone who cannot read the current
// interface can still find their own language in the list. Falls back to
// the code when the browser cannot name it.
export function nativeLanguageName(code: string): string {
  try {
    const name = new Intl.DisplayNames([code], { type: "language" }).of(code);
    if (!name || name === code) return code;
    return name.charAt(0).toLocaleUpperCase(code) + name.slice(1);
  } catch {
    return code;
  }
}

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
