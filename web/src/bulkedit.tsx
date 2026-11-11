import { useEffect, useState } from "react";
import { api, BatchResult, BatchSummary, BulkPatch, KeywordMode, Selector } from "./api";
import { StarPicker } from "./components";
import { GPS_HINT, GPS_PLACEHOLDER, parseCoordinates } from "./geo";

// splitKeywords parses comma-separated input into a list; the server
// normalizes (trims, lowercases, dedupes).
function splitKeywords(s: string): string[] {
  return s
    .split(",")
    .map((k) => k.trim())
    .filter(Boolean);
}

type TextKey = "genre" | "artist" | "album" | "album_artist" | "comment" | "date";

const TEXT_FIELDS: { key: TextKey; label: string }[] = [
  { key: "genre", label: "Genre" },
  { key: "artist", label: "Artist" },
  { key: "album", label: "Album" },
  { key: "album_artist", label: "Album Artist" },
  { key: "comment", label: "Comment" },
  { key: "date", label: "Date" },
];

// A photo stores only these of the bulk-editable tags — the rest are never
// read back from a photo file, so the server drops them. Mirrors
// PHOTO_FIELDS in detail.tsx and photoFieldsFrom on the server.
const PHOTO_TEXT_KEYS = new Set<TextKey>(["comment", "date"]);

// Only "comment" needs a photo-specific label; every other field keeps the
// name TEXT_FIELDS gives it.
const PHOTO_LABELS: Partial<Record<TextKey, string>> = { comment: "Description" };

// Location runs the opposite way to every field above: those are video/audio
// tags that photos cannot store, while this is a photo tag that video and
// audio cannot store — the coordinate lives in an MP4 atom the tag writer
// cannot reach, so the server rejects it for them. It is therefore offered
// whenever the selection contains any photos, and warned about when it also
// contains anything else.
//
// It is also the field this whole bulk form matters most for: pasting one
// coordinate onto every photo of a trip that no camera geotagged is the
// motivating case, which is why it is offered even though the summary cannot
// pre-fill it.
const GPS_KEY = "gps";

// fieldsForSelection narrows the form to what the selection can take. A
// photos-only selection drops the fields photos cannot store; a mixed
// selection keeps them all (they still apply to its video/audio files)
// and is labelled to say so.
function fieldsForSelection(kinds: Record<string, number> | undefined) {
  const photosOnly = !!kinds && (kinds.photo ?? 0) > 0 && (kinds.video ?? 0) + (kinds.audio ?? 0) === 0;
  const fields = photosOnly ? TEXT_FIELDS.filter((f) => PHOTO_TEXT_KEYS.has(f.key)) : TEXT_FIELDS;
  return {
    photosOnly,
    // A mixed selection holds photos alongside video/audio, so some
    // fields will apply to only part of it.
    mixedKinds: !!kinds && (kinds.photo ?? 0) > 0 && (kinds.video ?? 0) + (kinds.audio ?? 0) > 0,
    photoCount: kinds?.photo ?? 0,
    fields: fields.map((f) => ({ ...f, label: (photosOnly && PHOTO_LABELS[f.key]) || f.label })),
  };
}

// photoImpact describes, for the fields actually edited so far, what will
// happen to the photos in a mixed selection. The server drops fields a
// photo cannot store rather than rejecting the whole edit (so the video
// and audio files still get written), which means a genre-only change
// silently writes nothing to the photos — this is what says so up front,
// while the values are still editable.
// avImpact is photoImpact's mirror, for the one field audio cannot take.
// ⚠️ Video took no location before 2026-08-27 and this note used to say so.
// Without it, adding a location to a mixed selection would silently skip the
// video and audio files, which is exactly the confusion photoImpact exists to
// prevent in the other direction.
function avImpact(touched: Set<string>, kinds: Record<string, number> | undefined): string {
  if (!touched.has(GPS_KEY)) return "";
  const audio = kinds?.audio ?? 0;
  if (audio === 0) return "";
  return `A location cannot be written to an audio file, so the ${audio} audio file${
    audio === 1 ? "" : "s"
  } in this selection will not get one.`;
}

function photoImpact(touched: Set<string>, photoCount: number): string {
  if (photoCount === 0) return "";
  const edited = TEXT_FIELDS.filter((f) => touched.has(f.key));
  const dropped = edited.filter((f) => !PHOTO_TEXT_KEYS.has(f.key));
  if (dropped.length === 0) return "";
  const names = dropped.map((f) => f.label).join(", ");
  const kept = edited.filter((f) => PHOTO_TEXT_KEYS.has(f.key)).map((f) => PHOTO_LABELS[f.key] ?? f.label);
  if (touched.has("rating")) kept.push("Rating");
  // Location applies to the photos, so a selection that sets one is never
  // "nothing will be written to them".
  if (touched.has(GPS_KEY)) kept.push("Location");
  const photos = `${photoCount} photo${photoCount === 1 ? "" : "s"}`;
  return kept.length === 0
    ? `${names} cannot be stored in a photo, so the ${photos} in this selection will be skipped — nothing will be written to them. Also change Description, Date or Rating to include them.`
    : `${names} cannot be stored in a photo: the ${photos} in this selection will get only the ${kept.join(", ")} change.`;
}

// BulkEditModal edits the shared tags of a selection. It fetches a
// summary to seed each field (the shared value, or "(multiple)" with a
// dropdown of the values present) and applies only the fields the user
// changes, to every selected file. On success it reports per-file
// outcomes, then onDone clears the selection and refreshes.
export function BulkEditModal({
  selector,
  onClose,
  onDone,
}: {
  selector: Selector;
  onClose: () => void;
  onDone: () => void;
}) {
  const [summary, setSummary] = useState<BatchSummary>();
  const [error, setError] = useState("");
  const [text, setText] = useState<Record<string, string>>({});
  const [rating, setRating] = useState(0);
  const [keywordsInput, setKeywordsInput] = useState("");
  const [keywordMode, setKeywordMode] = useState<KeywordMode>("add");
  const [touched, setTouched] = useState<Set<string>>(new Set());
  const [saving, setSaving] = useState(false);
  const [result, setResult] = useState<BatchResult>();

  useEffect(() => {
    api
      .batchSummary(selector)
      .then((s) => {
        setSummary(s);
        const seed: Record<string, string> = {};
        for (const f of TEXT_FIELDS) {
          seed[f.key] = s.fields[f.key]?.mixed ? "" : s.fields[f.key]?.common ?? "";
        }
        setText(seed);
        setRating(s.rating.mixed ? 0 : s.rating.common ?? 0);
      })
      .catch((e) => setError(String(e.message ?? e)));
  }, [selector]);

  // Dismissing the dialog (overlay click / ✕ / Escape). Once a partial-failure
  // result is showing, some files were updated, so dismissing must refresh via
  // onDone rather than discard; otherwise it just closes.
  const dismiss = () => (result ? onDone() : onClose());

  useEffect(() => {
    const onKey = (e: KeyboardEvent) => {
      if (e.key === "Escape") dismiss();
    };
    window.addEventListener("keydown", onKey);
    return () => window.removeEventListener("keydown", onKey);
    // dismiss is recreated each render; re-bind so it sees the latest result.
  });

  const setField = (k: string, v: string) => {
    setText((t) => ({ ...t, [k]: v }));
    setTouched((s) => new Set(s).add(k));
  };
  const touchRating = (n: number) => {
    setRating(n);
    setTouched((s) => new Set(s).add("rating"));
  };
  const setKeywords = (v: string) => {
    setKeywordsInput(v);
    setTouched((s) => new Set(s).add("keywords"));
  };

  // Which fields this selection can actually take, derived from its kinds.
  const { fields, photosOnly, mixedKinds, photoCount } = fieldsForSelection(summary?.kinds);
  // Photos and video can hold a location; audio cannot.
  const locatableCount = (summary?.kinds?.photo ?? 0) + (summary?.kinds?.video ?? 0);
  const impact = photoImpact(touched, photoCount);
  const avNote = avImpact(touched, summary?.kinds);
  const gpsError = touched.has(GPS_KEY) && text[GPS_KEY]?.trim()
    ? (() => {
        const r = parseCoordinates(text[GPS_KEY]);
        return "error" in r ? r.error : "";
      })()
    : "";

  const save = async () => {
    const patch: BulkPatch = {};
    // Only the fields on offer for this selection: a photos-only selection
    // must not send a field the server would reject.
    for (const f of fields) if (touched.has(f.key)) patch[f.key] = text[f.key];
    if (touched.has("rating")) patch.rating = rating;
    // Only when the selection actually holds photos: sending it for a
    // video-only selection would be a 400 for the whole request.
    if (touched.has(GPS_KEY) && locatableCount > 0) {
      if (gpsError) {
        setError(gpsError);
        return;
      }
      patch.gps = text[GPS_KEY];
    }
    const editingKeywords = touched.has("keywords");
    if (editingKeywords) patch.keywords = splitKeywords(keywordsInput);
    if (Object.keys(patch).length === 0) {
      setError("Change at least one field to apply.");
      return;
    }
    setSaving(true);
    setError("");
    try {
      const res = await api.batchUpdate(selector, patch, editingKeywords ? keywordMode : undefined);
      // Log the full outcome for debugging edge cases without a popup.
      console.info("bulk edit result", res);
      if (res.updated < res.requested) {
        // Part of the selection was not written — a failure, or a skip
        // (read-only library, or a photo none of the edited fields apply
        // to). Keep the dialog open and show the per-file outcome: a
        // silent close would report those files as edited when they were
        // not.
        setResult(res);
      } else {
        // Every requested file was updated: close and refresh straight
        // away, no extra click.
        onDone();
      }
    } catch (e) {
      setError(String((e as Error).message ?? e));
    } finally {
      setSaving(false);
    }
  };

  return (
    <div className="modal-overlay" onClick={dismiss}>
      <div className="modal" onClick={(e) => e.stopPropagation()}>
        <div className="modal-header">
          <span className="modal-title">
            {!result
              ? "Edit metadata for selected files"
              : result.failed.length > 0
                ? "Bulk edit — some files failed"
                : "Bulk edit — some files were not updated"}
          </span>
          <div className="modal-actions">
            {!result && (
              <button onClick={save} disabled={saving || !summary}>
                {saving ? "Saving…" : "Save"}
              </button>
            )}
            {result && <button onClick={onDone}>Done</button>}
            <button className="modal-close" onClick={dismiss} aria-label="Close">
              ✕
            </button>
          </div>
        </div>

        {error && <div className="empty">{error}</div>}

        {result ? (
          <BatchOutcome result={result} />
        ) : !summary ? (
          <div className="empty">Loading…</div>
        ) : (
          <div className="edit-form">
            <div className="bulk-note">
              {summary.editable < summary.count
                ? `Editing ${summary.editable} of ${summary.count} selected — the rest are read-only or not editable and will be skipped.`
                : `Editing ${summary.editable} file(s). Only the fields you change are written.`}
              {summary.capped && " (Selection is very large; narrow it if the save is rejected.)"}
              {photosOnly && " Photos store a smaller set of tags, so only these fields are offered."}
              {photoCount > 0 &&
                " Location is written only to photos, and only if you set one — an empty box leaves each file's own location alone."}
              {mixedKinds &&
                " Artist, album and genre apply to the video and audio files only; photos are skipped for those."}
            </div>
            {impact && <div className="bulk-note warn">{impact}</div>}
            {avNote && <div className="bulk-note warn">{avNote}</div>}
            {fields.map(({ key, label }) => {
              const fs = summary.fields[key];
              const mixed = fs?.mixed;
              return (
                <label key={key} className="edit-field">
                  <span>
                    {label}
                    {mixed && <em className="muted"> — multiple values</em>}
                  </span>
                  {key === "comment" ? (
                    <textarea
                      value={text[key] ?? ""}
                      rows={2}
                      placeholder={mixed ? "(multiple)" : ""}
                      onChange={(e) => setField(key, e.target.value)}
                    />
                  ) : (
                    <>
                      <input
                        type="text"
                        list={mixed ? `bulk-${key}` : undefined}
                        value={text[key] ?? ""}
                        placeholder={mixed ? "(multiple)" : ""}
                        onChange={(e) => setField(key, e.target.value)}
                      />
                      {mixed && fs?.values && (
                        <datalist id={`bulk-${key}`}>
                          {fs.values.map((v) => (
                            <option key={v} value={v} />
                          ))}
                        </datalist>
                      )}
                    </>
                  )}
                </label>
              );
            })}
            {locatableCount > 0 && (
              <label className="edit-field">
                <span>
                  Location
                  <em className="muted"> — {GPS_HINT}; blank leaves each file's own</em>
                </span>
                <input
                  type="text"
                  value={text[GPS_KEY] ?? ""}
                  placeholder={GPS_PLACEHOLDER}
                  onChange={(e) => setField(GPS_KEY, e.target.value)}
                />
                {gpsError && <span className="edit-error">{gpsError}</span>}
              </label>
            )}
            <label className="edit-field">
              <span>
                Keywords
                <em className="muted">
                  {" "}
                  — {keywordMode === "add" ? "added to each file's tags" : "replaces each file's tags"}
                </em>
              </span>
              <div className="bulk-keyword-mode" role="radiogroup" aria-label="Keyword mode">
                <label>
                  <input
                    type="radio"
                    name="keyword-mode"
                    checked={keywordMode === "add"}
                    onChange={() => setKeywordMode("add")}
                  />{" "}
                  Add
                </label>
                <label>
                  <input
                    type="radio"
                    name="keyword-mode"
                    checked={keywordMode === "replace"}
                    onChange={() => setKeywordMode("replace")}
                  />{" "}
                  Replace
                </label>
              </div>
              <input
                type="text"
                value={keywordsInput}
                placeholder="comma, separated, tags"
                onChange={(e) => setKeywords(e.target.value)}
              />
            </label>
            <label className="edit-field">
              <span>
                Rating
                {summary.rating.mixed && !touched.has("rating") && (
                  <em className="muted"> — multiple values (leave to keep)</em>
                )}
              </span>
              <StarPicker value={rating} onChange={touchRating} />
            </label>
          </div>
        )}
      </div>
    </div>
  );
}

function BatchOutcome({ result }: { result: BatchResult }) {
  return (
    <div className="edit-form">
      <div className="bulk-note">
        Updated <b>{result.updated}</b> of {result.requested} file(s).
      </div>
      {result.skipped.length > 0 && (
        <details>
          <summary>{result.skipped.length} skipped</summary>
          <ul className="batch-list">
            {result.skipped.map((s, i) => (
              <li key={i}>
                <span className="path-dim">{s.path}</span> — {s.reason}
              </li>
            ))}
          </ul>
        </details>
      )}
      {result.failed.length > 0 && (
        <details open>
          <summary>{result.failed.length} failed</summary>
          <ul className="batch-list">
            {result.failed.map((s, i) => (
              <li key={i}>
                <span className="path-dim">{s.path}</span> — {s.reason}
              </li>
            ))}
          </ul>
        </details>
      )}
    </div>
  );
}
