package cli

import (
	"bytes"
	"strings"
	"testing"
	"time"

	"github.com/tidecomb/tidecomb-server/internal/whisper"
)

// TestVerdictInstalledButNotLoaded is the case that actually happened: the
// Vulkan backend was installed and sat on disk without loading, because the
// image carried the Vulkan loader but no ICD driver. "CPU only" alone is a
// true but useless answer there — the two situations have different fixes,
// so the verdict has to tell them apart.
func TestVerdictInstalledButNotLoaded(t *testing.T) {
	var b bytes.Buffer
	printCapability(&b, whisper.Capability{
		BinaryPath: "/usr/bin/whisper-cli",
		Backends:   []string{"CPU"},
		Available:  []string{"cpu-haswell", "vulkan"},
		Threads:    12, ThreadsAvailable: 12,
		EncodeMS: 764,
	}, time.Second)
	got := b.String()

	if !strings.Contains(got, "present on disk but did NOT load") {
		t.Errorf("the installed-but-idle backend is not called out:\n%s", got)
	}
	if !strings.Contains(got, "is INSTALLED and did not load") {
		t.Errorf("verdict does not distinguish installed-but-idle from missing:\n%s", got)
	}
	// Both remedies must be named: the driver and the device.
	if !strings.Contains(got, "mesa-vulkan-drivers") {
		t.Errorf("verdict does not name the ICD driver:\n%s", got)
	}
	if !strings.Contains(got, "/dev/dri") {
		t.Errorf("verdict does not name device passthrough:\n%s", got)
	}
	if !strings.Contains(got, "vulkaninfo") {
		t.Errorf("verdict does not name the direct diagnostic:\n%s", got)
	}
}

// TestVerdictPlainCPUOnly: with nothing installed beyond CPU there is no
// installed-but-idle backend, so the verdict must not imply one.
func TestVerdictPlainCPUOnly(t *testing.T) {
	var b bytes.Buffer
	printCapability(&b, whisper.Capability{
		Backends:  []string{"CPU"},
		Available: []string{"cpu-haswell"},
		Threads:   12, ThreadsAvailable: 12,
		EncodeMS: 764,
	}, time.Second)
	got := b.String()

	if strings.Contains(got, "is INSTALLED and did not load") {
		t.Errorf("claimed an idle backend where none exists:\n%s", got)
	}
	if !strings.Contains(got, "CPU only") {
		t.Errorf("no CPU-only verdict:\n%s", got)
	}
}

// TestUnderThreadedWarning: whisper-cli defaults to 4 threads whatever the
// machine has, which cost a 12-thread box most of its speed.
func TestUnderThreadedWarning(t *testing.T) {
	var b bytes.Buffer
	printCapability(&b, whisper.Capability{
		Backends: []string{"CPU"}, Available: []string{"cpu-haswell"},
		Threads: 4, ThreadsAvailable: 12, EncodeMS: 24601,
	}, time.Second)
	if !strings.Contains(b.String(), "--threads 12") {
		t.Errorf("no advice to raise the thread count:\n%s", b.String())
	}

	var full bytes.Buffer
	printCapability(&full, whisper.Capability{
		Backends: []string{"CPU"}, Available: []string{"cpu-haswell"},
		Threads: 12, ThreadsAvailable: 12, EncodeMS: 764,
	}, time.Second)
	if strings.Contains(full.String(), "fraction of this machine") {
		t.Errorf("warned about threads when all are in use:\n%s", full.String())
	}
}

// TestVerdictSoftwareRasterizer is the false positive this replaces: with
// Mesa's llvmpipe the Vulkan backend loads, reports success, and computes
// on the CPU — and the tool said "GPU acceleration is working: 1.9x" on a
// machine that had no GPU at all.
func TestVerdictSoftwareRasterizer(t *testing.T) {
	var b bytes.Buffer
	printCapability(&b, whisper.Capability{
		Backends:  []string{"Vulkan", "CPU"},
		Available: []string{"cpu-haswell", "vulkan"},
		Devices: []whisper.Device{{
			Name:   "llvmpipe (LLVM 21.1.8, 256 bits)",
			Type:   "PHYSICAL_DEVICE_TYPE_CPU",
			Driver: "DRIVER_ID_MESA_LLVMPIPE",
		}},
		Threads: 12, ThreadsAvailable: 12,
		EncodeMS: 790, EncodeNoGPUMS: 1466,
	}, time.Second)
	got := b.String()

	if strings.Contains(got, "acceleration is working") {
		t.Errorf("still claims acceleration on a software rasterizer:\n%s", got)
	}
	if !strings.Contains(got, "NOT accelerated") {
		t.Errorf("verdict does not say it is unaccelerated:\n%s", got)
	}
	if !strings.Contains(got, "software rasterizer") {
		t.Errorf("verdict does not name the cause:\n%s", got)
	}
	// The device line must mark it too, not only the verdict.
	if !strings.Contains(got, "SOFTWARE") {
		t.Errorf("device line does not flag it:\n%s", got)
	}
	// And it must disown its own comparison rather than presenting it.
	if !strings.Contains(got, "both CPU") {
		t.Errorf("verdict presents the bogus speedup without disowning it:\n%s", got)
	}
}
