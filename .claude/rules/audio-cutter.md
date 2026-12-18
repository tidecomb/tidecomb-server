---
paths:
  - "internal/audiocut/**"
  - "internal/scan/audiocut.go"
  - "internal/server/videocut.go"
  - "web/src/audiocut.tsx"
  - "web/src/cutroute.tsx"
---

# Audio cutter

**Audio cutter** (`internal/audiocut`, `internal/scan/audiocut.go`'s `CutAudioFile`, the audio branch of `internal/server/videocut.go`, `web/src/audiocut.tsx`, TC-0249): `POST /api/files/{id}/cut` on an audio file (capability `audio.cut`) is the same job as a video cut (202 + poll `GET .../cut`, kind `cut`), committed by the same `commitCutResult` (Save cut: original to the trash; Save as new: a `(cut)` sibling). The branch is chosen by **file kind**, never library type.

**No keyframes and no smart cut**: every audio packet decodes on its own, so there is no 422 and `smart`/`profile_id` are a 400. **A cut is a cut, not an encode**: no fallback re-encode, as for video.

⚠️ **The start needs a priming frame; do not simplify `SrcArgs` to a plain `-ss`.** AAC frames overlap-add with the one before, so a copy that begins at a frame decodes it wrong for ~1000 samples (an audible click, no error anywhere). `audiocut.SrcArgs` seeks 0.1 s early and shifts timestamps back with a negative `-itsoffset`, so the muxer writes the extra frame as edit-list priming. The result is sample-exact at the start; `TestCutStartIsSampleExact` compares the first 4096 decoded samples with the source and fails for the plain version. Output-side `-ss` drops the priming frame too.

**The end is frame-granular**: the cut ends at the end of the frame holding `end`, up to one frame late, never short. The job's `result.notes` says so (`audiocut.Note`).

**A file with chapters is refused** (`ErrHasChapters`) rather than losing them silently; re-timing them is a separate item (TC-0249, "Audio chapters").

**A format joins `audiocut.formats` only with its own measured test.** Measured on synthetic tones: mp3 and wav cut cleanly; a cut FLAC keeps the source's length in its header; an Ogg Opus cut has a negative start and the wrong preroll and loses its tags. ffmpeg drops the m4a rating atom, so `Write` restores it (`tagwrite`), as `videocut.Write` does.

**The web editor** (`web/src/audiocut.tsx`, TC-0249 stage 2) is a fork of the video cutter's shell, not a mode of it. `CutRoute` (`cutroute.tsx`) picks it for the `/cut` route by **file kind**. Things that are easy to break:

- **Its entry is `Cut audio` in the Edit menu**, shown for any audio file and enabled on `writable`, `audioCutSupported(path)` and capability `audio.cut`. `AUDIO_CUT_EXTENSIONS` mirrors `audiocut.Supported`: widen them together, and only with the server's measured test.
- **The `<audio>` is remounted after Save cut** (`streamRev` in `key` and in `&r=`), never `.load()`, and the `Timeline` is keyed the same way because a save rewrites the audio under the unchanging waveform URL. Cover art is `GridThumb`, so the `has_cover` gate and the no-art glyph come with it.
- **Seeks write `currentTime` directly** (no `useVideoRecovery`: that guards a video buffer eviction). `lastTime` is the base for the ±step keys and is re-synced on `seeked`, so a seek the editor did not make (a drag, the browser) cannot leave the next step measuring from a stale spot.
- **Audition** (last 2 s before the out mark, first 2 s after the in mark) stops with a `requestAnimationFrame` loop, not `timeupdate`, which fires about 4 times a second and would overshoot a boundary by up to 250 ms. Any manual seek, pause or play clears the stop time.
- **A save's `result.notes` is shown** (the precision line) and a failed job's `error` is the banner (a file with chapters says so).
- Keys are `AUDIO_CUTTER_SHORTCUTS` in `shortcuts.ts`; a binding changed in `audiocut.tsx` updates it in the same edit. Sending `smart`/`profile_id` is a 400: `api.cutFile` omits both unless `smart` is set.
