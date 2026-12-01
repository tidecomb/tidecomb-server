package x265

import (
	"bytes"
	"context"
	"os/exec"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"time"
)

// noPool is what x265 logs when it starts without a thread pool.
const noPool = "No thread pool allocated"

// probeTimeout bounds the one-frame encode PoolParam runs.
const probeTimeout = 30 * time.Second

var (
	mu     sync.Mutex
	probed bool
	pool   string
)

// PoolParam is the "-x265-params" entry an HEVC encode needs for libx265 to
// have a thread pool here: "pools=N", or "" when it makes one by itself.
//
// The answer is probed once, with a one-frame encode. A probe that cannot
// run (no ffmpeg, no libx265, a canceled ctx) returns "" and is retried by
// the next caller.
func PoolParam(ctx context.Context) string {
	mu.Lock()
	defer mu.Unlock()
	if probed {
		return pool
	}
	ctx, cancel := context.WithTimeout(ctx, probeTimeout)
	defer cancel()
	out, err := exec.CommandContext(ctx, "ffmpeg", "-nostdin", "-hide_banner",
		"-f", "lavfi", "-i", "color=size=256x256:rate=25",
		"-frames:v", "1", "-pix_fmt", "yuv420p", "-c:v", "libx265", "-f", "null", "-").CombinedOutput()
	if err != nil {
		return ""
	}
	probed, pool = true, poolParam(out, runtime.NumCPU())
	return pool
}

// poolParam reads the probe's log. cpus is the number this process may run
// on, which follows a container's CPU set.
func poolParam(log []byte, cpus int) string {
	if !bytes.Contains(log, []byte(noPool)) {
		return ""
	}
	return "pools=" + strconv.Itoa(cpus)
}

// Args renders params as ffmpeg arguments, skipping empty entries, and
// returns nil when none is left. They go in one "-x265-params": ffmpeg keeps
// only the last of a repeated option.
func Args(params ...string) []string {
	var kept []string
	for _, p := range params {
		if p != "" {
			kept = append(kept, p)
		}
	}
	if len(kept) == 0 {
		return nil
	}
	return []string{"-x265-params", strings.Join(kept, ":")}
}
