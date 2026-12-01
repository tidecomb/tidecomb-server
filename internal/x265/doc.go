// Package x265 works around how libx265 starts its threads on some builds.
//
// Ubuntu's libx265 is built with libnuma. Docker's default seccomp profile
// refuses the memory-policy calls libnuma starts with (they need
// CAP_SYS_NICE), and x265 then creates no thread pool at all: it logs "No
// thread pool allocated, --wpp disabled" and carries on. Measured in the
// 0.1.6 container image:
//
//   - HEVC encoding took about 2.5 times as long (12-core amd64 host).
//   - WPP (entropy_coding_sync_enabled_flag) was off, so smart cut's
//     re-encoded edges no longer matched a source encoded with it on.
//
// Naming the pool's size ("pools=N") makes x265 create it under the same
// profile; "*" and "+" do not. x265 then logs "unable to set thread affinity
// for NUMA node mask" once per thread and works anyway. A build without
// libnuma, or one allowed those calls, creates its own pool and is left
// alone: PoolParam asks the ffmpeg on PATH which case this is, rather than
// guessing from the platform.
package x265
