---
paths:
  - "internal/keyframes/**"
  - "internal/videocut/**"
  - "internal/smartcut/**"
  - "internal/scan/videocut.go"
  - "internal/server/videocut.go"
  - "web/src/videocut.tsx"
---

# Video cutter and smart cut

**Video cutter and smart cut** (`internal/keyframes`, `internal/videocut`, `internal/smartcut`, `internal/scan/videocut.go`'s `CutFile`/`CutFileSmart`, `internal/server/videocut.go`, `web/src/videocut.tsx`, Apple's `VideoCutterView`, TC-0121 to TC-0125, TC-0128 to TC-0130 and TC-0127): `POST /api/files/{id}/cut` is a job (202 + poll `GET .../cut`, kind `cut` in the Job Queue; a smart cut's log and plan are saved to job history).

A plain cut is a lossless `-c copy` trim (`videocut.Write`, `-map 0 -map -0:d`) whose `start` must be a keyframe from `GET .../keyframes`, snapped to the keyframe's own indexed time (`videocut.SnapToKeyframe`).

**`smart: true` is frame-exact**: `smartcut.PlanCut` is pure keyframe arithmetic; `Write` re-encodes only the video between each mark and its nearest keyframe (≤ one GOP per edge, in the source's codec, pixel format and colour signalling, `-fps_mode passthrough`), stream-copies the middle, joins video-only MPEG-TS segments with explicit `duration`s, and copies audio once for the whole range from the source.

⚠️ **It never re-encodes the whole range**: no keyframe inside the range (`ErrNothingToCopy`) or a join that fails `decodeCheck` (`ErrVerificationFailed`) refuses the cut — maintainer decision, "a cut is a cut, not an encode"; don't reintroduce a fallback.

⚠️ **Boundaries lean away from the frame they must not cross**: `videocut.CopyStart` (keyframe + 2 µs) for a copy start, `videocut.SeekBias` (0.5 ms) for decoded boundaries, rendered to the microsecond.

A millisecond-truncated `-ss` lands *before* a keyframe and a stream copy then starts a whole GOP early — that bug hit both cutters.

⚠️ **Open GOP splices fine once handled**: the copied middle's first keyframe loses its leading (RASL) pictures via `middleFilter` (a `noise=drop` bitstream filter keyed on packet timestamps, which also sets its end — `-t` is only a read limit, since MPEG-TS shifts the copy's clock) and is rewritten CRA→BLA (`markBrokenLink`); the middle ends where its end keyframe's leading pictures begin (`keyframes.LeadingStart`).

⚠️ **HEVC edges take the source's coding tools** (`hevcTools` in `internal/smartcut/hevcparams.go`): WPP, CTU and transform sizes, SAO, sign hiding, weighted prediction, transform skip, strong and constrained intra, temporal MVP, transform depth, chroma QP offsets, reference buffer size and B-frame reorder depth are read from the source's parameter sets and passed to x265. A mismatch either fails to decode or, for constrained intra and the chroma QP offsets, decodes to the wrong picture with no warning. Add a setting to the table only after a synthetic source in `internal/ffmpegcompat` shows it breaks. Under Docker's default seccomp profile Ubuntu's x265 makes no thread pool and turns WPP off (`internal/x265`).

⚠️ **Known limitation: Apple-encoder HEVC (VideoToolbox, as an iPhone writes it) is refused whenever the cut needs a re-encode.** In `internal/ffmpegcompat` a cut with a head, a tail or both is refused; only a cut with both marks on keyframes (nothing re-encoded) works. An `hvc1` MP4 track holds one set of parameter sets, taken from the first segment, and the muxer strips the later segments' in-band ones, so the source's and the re-encoded edges' settings must be compatible. `hev1` would keep them, but Apple's players don't play it. The suite pins this per cut, and fails when it changes.

⚠️ **A rotated source (a phone video with a display rotation) is cut from its coded pixels**: the head and tail are encoded with `-noautorotate`, so they match the copied middle in size and orientation, and the joined video gets `-display_rotation` back in the final remux (`remux.Spec.InputOpts`), because MPEG-TS cannot carry a rotation. Without it the edges came out upright and the middle sideways (found by `internal/ffmpegcompat`, `TestShapesSmartCut`).

⚠️ **A head with no frame is dropped, not joined**: when the start is less than one frame before a keyframe, the head encode writes an empty file; the cut then begins at the keyframe (`videoPackets`). A start between frames begins the cut at the first frame at or after it (`firstFrameFrom`): the head seeks and trims from that frame and the join uses its real length, so the seam stays on the frame grid.

**Streams**: `planStreams` starts from `convert.EncodeFates`, copies audio and cover art, re-times text subtitles in Go (`subwrite.ParseSRT`, clip, shift; ffmpeg's `-ss` loses or mis-shifts cues), and names what it drops in `result.notes`; `verify` checks exact audio/subtitle/cover counts.

Never add `-sn` beside an explicit subtitle map (it blocks mapped subtitle inputs too).
