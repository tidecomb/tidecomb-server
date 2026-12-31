// Package loudness measures how loud an audio file is: its integrated
// loudness (EBU R 128, in LUFS) and its true peak (in dBTP).
//
// It exists for Volume Leveling (TC-0266): a client raises a quiet song by a
// fixed amount, which it works out from these two numbers. The server stores
// the measurements and never the boost, so the minimum can change without
// measuring again, and writes nothing into the file: a tag would change every
// file and make synced devices download it again.
//
// ffmpeg's ebur128 filter does the work. It decodes the whole file, so this is
// a background job (scan.MeasureLoudness) and never part of a scan.
//
// # What must not be simplified away
//
//   - **ErrUnreadable is a statement about the file, not about the attempt.**
//     It is recorded and the file is not tried again until it changes, so
//     anything that could be the machine's fault (no ffmpeg, a killed or
//     interrupted process) is a different error. ffmpeg exits 255 when it is
//     interrupted, and nice exits 126 or 127 when it cannot run ffmpeg.
//   - **An integrated loudness of -70 means "nothing above the gate"**, which is
//     silence, or a file shorter than the filter's 400 ms block. It is reported
//     as Silent, never as a number: -70 would ask a client for a huge boost.
//   - **A file whose sample rate or channel count changes part way prints one
//     summary for each part**, because ffmpeg rebuilds the filter. The loudest
//     part and the highest peak are kept, so the boost can only come out smaller.
package loudness
