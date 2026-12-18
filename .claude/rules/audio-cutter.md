---
paths:
  - "internal/audiocut/**"
  - "internal/scan/audiocut.go"
  - "internal/server/videocut.go"
  - "web/src/audiocut.tsx"
---

# Audio cutter

**Audio cutter** (`internal/audiocut`, `internal/scan/audiocut.go`'s `CutAudioFile`, the audio branch of `internal/server/videocut.go`, `web/src/audiocut.tsx`, TC-0249): `POST /api/files/{id}/cut` on an audio file (capability `audio.cut`) is the same job as a video cut (202 + poll `GET .../cut`, kind `cut`), committed by the same `commitCutResult` (Save cut: original to the trash; Save as new: a `(cut)` sibling). The branch is chosen by **file kind**, never library type.

**No keyframes and no smart cut**: every audio packet decodes on its own, so there is no 422 and `smart`/`profile_id` are a 400. **A cut is a cut, not an encode**: no fallback re-encode, as for video.

⚠️ **The start needs a priming frame; do not simplify `SrcArgs` to a plain `-ss`.** AAC frames overlap-add with the one before, so a copy that begins at a frame decodes it wrong for ~1000 samples (an audible click, no error anywhere). `audiocut.SrcArgs` seeks 0.1 s early and shifts timestamps back with a negative `-itsoffset`, so the muxer writes the extra frame as edit-list priming. The result is sample-exact at the start; `TestCutStartIsSampleExact` compares the first 4096 decoded samples with the source and fails for the plain version. Output-side `-ss` drops the priming frame too.

**The end is frame-granular**: the cut ends at the end of the frame holding `end`, up to one frame late, never short. The job's `result.notes` says so (`audiocut.Note`).

**A file with chapters is refused** (`ErrHasChapters`) rather than losing them silently; re-timing them is a separate item (TC-0249, "Audio chapters").

**A format joins `audiocut.formats` only with its own measured test.** Measured on synthetic tones: mp3 and wav cut cleanly; a cut FLAC keeps the source's length in its header; an Ogg Opus cut has a negative start and the wrong preroll and loses its tags. ffmpeg drops the m4a rating atom, so `Write` restores it (`tagwrite`), as `videocut.Write` does.
