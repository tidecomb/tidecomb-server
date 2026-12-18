---
paths:
  - "internal/audiocut/**"
  - "internal/ffmpegcompat/audiocut_test.go"
  - "internal/scan/audiocut.go"
  - "internal/server/videocut.go"
  - "web/src/audiocut.tsx"
  - "web/src/cutroute.tsx"
---

# Audio cutter

**Audio cutter** (`internal/audiocut`, `internal/scan/audiocut.go`'s `CutAudioFile`, the audio branch of `internal/server/videocut.go`, `web/src/audiocut.tsx`, TC-0249): `POST /api/files/{id}/cut` on an audio file (capability `audio.cut`) is the same job as a video cut (202 + poll `GET .../cut`, kind `cut`), committed by the same `commitCutResult` (Save cut: original to the trash; Save as new: a `(cut)` sibling). The branch is chosen by **file kind**, never library type.

**No keyframes and no smart cut**: every audio packet decodes on its own, so there is no 422 and `smart`/`profile_id` are a 400. **No fallback re-encode when a copy is imprecise** (as for video): the formats that are re-encoded (FLAC, WAV) are always re-encoded, to the same lossless codec, and the others never are.

⚠️ **The start needs a priming frame; do not simplify `SrcArgs` to a plain `-ss`.** AAC frames overlap-add with the one before, so a copy that begins at a frame decodes it wrong for ~1000 samples (an audible click, no error anywhere). `audiocut.SrcArgs` seeks 0.1 s early and shifts timestamps back with a negative `-itsoffset`, so the muxer writes the extra frame as edit-list priming. The result is sample-exact at the start; `TestCutStartIsSampleExact` compares the first 4096 decoded samples with the source and fails for the plain version. Output-side `-ss` drops the priming frame too.

**The end of m4a and mp3 is frame-granular**: the cut ends at the end of the frame holding `end`, up to one frame late (23 ms AAC, 26 ms MP3), never short. The job's `result.notes` says so (`audiocut.Note(path)`; FLAC and WAV say they are exact to the sample).

⚠️ **mp3 is cut by `internal/audiocut/mp3.go`, not by ffmpeg, and FLAC/WAV are re-encoded, on purpose.** An ffmpeg mp3 copy decodes its first ~1700 samples wrong (the bit reservoir: a frame reads up to 511 bytes back into frames the copy dropped) and has no edit list to hide them in, so `mp3.go` starts a frame or two early behind a silent priming frame that carries the reservoir, and writes the Xing/Info frame's delay and padding. Do not hand mp3 back to `-c copy`, and do not "fix" the priming frame away: `TestMP3CutIsSampleExactAtTheStart` (CBR, VBR, 64k, mono 22 kHz) compares decoded samples with the source. FLAC and WAV are `-c:a flac` / the source's own `pcm_*`: a copied FLAC starts up to a 4096-sample frame early and keeps the old length and MD5 in STREAMINFO, a copied WAV ends on a packet. `remux.MuxFormat` only knows the MP4 family, so `Write` passes `Format` ("flac", "wav") itself. Ogg Opus and Vorbis are refused by `audiocut.Refusal`, which the server returns as the 400.

**A file with chapters is refused** (`ErrHasChapters`) rather than losing them silently; re-timing them is a separate item (TC-0249, "Audio chapters").

**A format joins `audiocut.formats` only with its own measured test** (`internal/audiocut/formats_test.go`, the per-format matrix in `internal/ffmpegcompat/audiocut_test.go`, the endpoint in `internal/server/audiocut_test.go`). An Ogg Opus cut has a negative start and the wrong preroll and loses its tags. ffmpeg drops the m4a rating atom, so `Write` restores it (`tagwrite`), as `videocut.Write` does; an mp3's POPM rating travels in the ID3v2 tag that `mp3.go` copies verbatim, and a FLAC's is a Vorbis comment ffmpeg maps.

**The web editor** (`web/src/audiocut.tsx`, TC-0249 stage 2) is a fork of the video cutter's shell, not a mode of it. `CutRoute` (`cutroute.tsx`) picks it for the `/cut` route by **file kind**. Things that are easy to break:

- **Its entry is `Cut audio` in the Edit menu**, shown for any audio file and enabled on `writable`, `audioCutSupported(path)` and capability `audio.cut`. `AUDIO_CUT_EXTENSIONS` mirrors `audiocut.Supported`: widen them together, and only with the server's measured test.
- **The `<audio>` is remounted after Save cut** (`streamRev` in `key` and in `&r=`), never `.load()`, and the `Timeline` is keyed the same way because a save rewrites the audio under the unchanging waveform URL. Cover art is `GridThumb`, so the `has_cover` gate and the no-art glyph come with it.
- **Seeks write `currentTime` directly** (no `useVideoRecovery`: that guards a video buffer eviction). `lastTime` is the base for the ±step keys and is re-synced on `seeked`, so a seek the editor did not make (a drag, the browser) cannot leave the next step measuring from a stale spot.
- **The waveform loads itself** (`autoLoad` on the shared `Timeline`, `waveform.tsx`): an audio file's render is quick and the lane is the point of the editor, so there is no "Click to load" strip as in the video cutter and chapter editor, which keep it. A lane that loads itself says "Loading waveform…" while the render is pending and "Waveform unavailable" if it never comes, because nothing the viewer did explains an empty lane; a click-to-load lane stays unlabelled. Words, not a spinner. The subtitle editor opts in too and gets the same label.
- **Audition** (last 2 s before the out mark, first 2 s after the in mark) stops with a `requestAnimationFrame` loop, not `timeupdate`, which fires about 4 times a second and would overshoot a boundary by up to 250 ms. Any manual seek, pause or play clears the stop time.
- **A save's `result.notes` is shown** (the precision line) and a failed job's `error` is the banner (a file with chapters says so).
- Keys are `AUDIO_CUTTER_SHORTCUTS` in `shortcuts.ts`; a binding changed in `audiocut.tsx` updates it in the same edit. Sending `smart`/`profile_id` is a 400: `api.cutFile` omits both unless `smart` is set.
