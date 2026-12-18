import { useEffect, useState } from "react";
import { api } from "./api";
import { AudioCutter, CutEditorProps } from "./audiocut";
import { fileKind } from "./components";
import { VideoCutter } from "./videocut";

// CutRoute is the `/cut` page: the audio cutter for an audio file, the
// video cutter for anything else. Chosen by the file's own kind, never its
// library's type (a mixed library holds both).
export function CutRoute(props: CutEditorProps) {
  const [audio, setAudio] = useState<boolean>();
  useEffect(() => {
    let live = true;
    setAudio(undefined);
    api
      .file(props.id)
      .then((f) => live && setAudio(fileKind(f, props.libTypes) === "audio"))
      // Let the video cutter report the failure in its own words.
      .catch(() => live && setAudio(false));
    return () => {
      live = false;
    };
  }, [props.id]);
  if (audio === undefined) return <div className="empty">Loading…</div>;
  return audio ? <AudioCutter {...props} /> : <VideoCutter {...props} />;
}
