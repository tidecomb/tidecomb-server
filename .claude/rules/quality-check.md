---
paths:
  - "internal/server/qualitycheck.go"
  - "internal/server/encodeapply*.go"
---

# Encode quality check

**Encode quality check** (`internal/server/qualitycheck.go`, the tail of `runEncodeApply`, `TC-0154`, `TC-0151`, capability `video.encode_quality_check`): `POST /api/files/encode` takes `quality_check: "default"|"quick"`, and after the one file commits the **same encode job** runs vidqc as a Go library (`github.com/tidecomb/vidqc/check`, pinned in `go.mod`, not a subprocess) — VMAF/PSNR/SSIM of the original against the committed output.

Its plain-text report streams into the job log and is read back as that job's **saved output** (`GET /api/jobs/history/{id}/log`, see `job-queue.md`); the history summary gains only `encode_seconds` and `quality_check: {level, status, seconds, error?}` — **no score or verdict anywhere, by decision**, and **no separate job kind** (rejected).

⚠️ **After the commit, never before**: a check held between remux and commit would leave the finished encode in a `.tcencode-` temp that restart sweeps.

⚠️ **A check never decides the encode's fate** — a failed or cancelled check leaves the file `applied` and the job not failed; `skipped` means the encode didn't apply.

⚠️ **The encode slot is held through the check** (`releaseEncode` moved after it), since libvmaf decodes two streams at once.

**Single-file only** (422 otherwise). libvmaf availability is **not** a capability — it's probed once per process and reported as `quality_check_available`/`_unavailable_reason` on every `/files/encode/summary`, and a start asking for an unavailable check is 503'd before any job registers.

While it runs, `phase` is `quality_check` on both `jobView` and `encodeApplyJob`, `done` is held back and `percent` is 0 (clients show indeterminate).

Report and `quality_check.error` carry absolute server paths — both stay behind `summary`'s gate.

Shipped on both clients 2026-09-23 and maintainer-validated end to end 2026-09-24.

⚠️ **vidqc v0.1.2 pairs frames by position when both files declare the same frame count** — libvmaf pairs by timestamp, and a variable-frame-rate phone clip re-encoded to a constant rate was compared one frame out of step wherever the clocks crossed, reported as VMAF collapsing to single digits (the first real report's only problem area).

It also densifies sampling on short clips (≥300 samples at default), so don't read `default`/`quick` as a fixed 1-per-second / 1-per-3-seconds.
