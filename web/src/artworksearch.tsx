// The custom search form (TC-0228): the user's own artist and album or song in
// place of the file's tags, against one catalog. Used under an Album art row
// and in the one-file dialog.
import { useId, useState } from "react";
import { cleanSearchText, isPlaceholderAlbum, SearchTerms } from "./artworklookup";

export function ArtworkSearchForm({
  single,
  artist,
  album,
  title,
  disabled,
  onSearch,
}: {
  // What the file or row was looked up as, which picks the starting mode.
  single: boolean;
  artist: string;
  album: string;
  title: string;
  disabled: boolean;
  // Resolves to a line saying what came of it.
  onSearch: (terms: SearchTerms) => Promise<string>;
}) {
  const name = useId();
  const [bySong, setBySong] = useState(single);
  const [a, setArtist] = useState(() => cleanSearchText(artist));
  const [al, setAlbum] = useState(() => (isPlaceholderAlbum(album) ? "" : cleanSearchText(album)));
  const [t, setTitle] = useState(() => cleanSearchText(title));
  const [source, setSource] = useState<SearchTerms["source"]>("itunes");
  const [busy, setBusy] = useState(false);
  const [note, setNote] = useState("");
  const [error, setError] = useState("");
  const what = (bySong ? t : al).trim();

  const submit = async (e: React.FormEvent) => {
    e.preventDefault();
    if (disabled || busy || !a.trim() || !what) return;
    setBusy(true);
    setNote("");
    setError("");
    try {
      const terms: SearchTerms = bySong
        ? { source: "itunes", artist: a.trim(), title: what }
        : { source, artist: a.trim(), album: what };
      setNote(await onSearch(terms));
    } catch (err) {
      setError(String((err as Error).message ?? err));
    } finally {
      setBusy(false);
    }
  };

  return (
    <form className="art-search" onSubmit={submit}>
      <div className="art-search-row">
        <span className="path-dim">Search by</span>
        <label className="ack">
          <input type="radio" name={`${name}-by`} checked={bySong} onChange={() => setBySong(true)} /> Song
        </label>
        <label className="ack">
          <input type="radio" name={`${name}-by`} checked={!bySong} onChange={() => setBySong(false)} /> Album
        </label>
        <span className="path-dim">in</span>
        <select
          value={bySong ? "itunes" : source}
          onChange={(e) => setSource(e.target.value as SearchTerms["source"])}
          aria-label="Catalog"
        >
          <option value="itunes">iTunes</option>
          <option value="musicbrainz" disabled={bySong}>
            MusicBrainz (albums only)
          </option>
        </select>
      </div>
      <div className="art-search-row">
        <input value={a} onChange={(e) => setArtist(e.target.value)} placeholder="Artist" aria-label="Artist" maxLength={200} />
        {bySong ? (
          <input value={t} onChange={(e) => setTitle(e.target.value)} placeholder="Song" aria-label="Song" maxLength={200} />
        ) : (
          <input value={al} onChange={(e) => setAlbum(e.target.value)} placeholder="Album" aria-label="Album" maxLength={200} />
        )}
        <button type="submit" disabled={disabled || busy || !a.trim() || !what}>
          {busy ? "Searching…" : "Search"}
        </button>
      </div>
      <div className="hint">Only used for this search; your files' tags are not changed by it.</div>
      {note && <div className="bulk-note">{note}</div>}
      {error && <div className="bulk-note warn">{error}</div>}
    </form>
  );
}
