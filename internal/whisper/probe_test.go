package whisper

import (
	"context"
	"encoding/binary"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// benchOutput is real whisper-bench output, captured from a run rather than
// written from the documentation. The GPU-name line in particular is why
// this fixture exists: the first parser used `$` without (?m), so it never
// matched, and a machine with working Metal reported "GPU: none found"
// directly above a verdict saying acceleration was 14x. Two outputs
// disagreeing is exactly what a fixture catches and a live run does not.
const benchOutput = `load_backend: loaded BLAS backend from /opt/homebrew/Cellar/ggml/0.22.0/libexec/libggml-blas.so
ggml_metal_device_init: GPU name:   MTL0 (Apple M4)
ggml_metal_device_init: has unified memory    = true
ggml_metal_device_init: recommendedMaxWorkingSetSize  = 12713.12 MB
load_backend: loaded MTL backend from /opt/homebrew/Cellar/ggml/0.22.0/libexec/libggml-metal.so
load_backend: loaded CPU backend from /opt/homebrew/Cellar/ggml/0.22.0/libexec/libggml-cpu-apple_m4.so

system_info: n_threads = 4 / 10 | WHISPER : COREML = 0 | OPENVINO = 0 | MTL : EMBED_LIBRARY = 1 | CPU : NEON = 1 | ACCELERATE = 1 |
whisper_init_from_file_with_params_no_state: loading model from 'ggml-base.bin'
whisper_print_timings:     load time =    51.01 ms
whisper_print_timings:   encode time =    47.01 ms /     1 runs (    47.01 ms per run)
whisper_print_timings:   decode time =   516.74 ms /   256 runs (     2.02 ms per run)
whisper_print_timings:    total time =  1381.19 ms
`

// cpuOnlyOutput stands in for a Linux server with no usable GPU — the case
// the whole probe exists to identify. No GPU-name line, and only CPU
// backends load even though the machine may physically have a card.
const cpuOnlyOutput = `load_backend: loaded BLAS backend from /usr/lib/x86_64-linux-gnu/ggml/libggml-blas.so
load_backend: loaded CPU backend from /usr/lib/x86_64-linux-gnu/ggml/libggml-cpu-haswell.so

system_info: n_threads = 4 / 4 | WHISPER : COREML = 0 | OPENVINO = 0 | CPU : SSE3 = 1 | AVX2 = 1 |
whisper_print_timings:   encode time =  2480.55 ms /     1 runs (  2480.55 ms per run)
`

func TestParseBenchAccelerated(t *testing.T) {
	var c Capability
	parseBench(&c, benchOutput, false)

	if c.GPU != "MTL0 (Apple M4)" {
		t.Errorf("GPU = %q, want the name from the output", c.GPU)
	}
	if got, want := strings.Join(c.Backends, ","), "BLAS,MTL,CPU"; got != want {
		t.Errorf("backends = %q, want %q", got, want)
	}
	if c.Threads != 4 || c.ThreadsAvailable != 10 {
		t.Errorf("threads = %d/%d, want 4/10", c.Threads, c.ThreadsAvailable)
	}
	if c.EncodeMS != 47.01 {
		t.Errorf("encode = %v, want 47.01", c.EncodeMS)
	}
	if !c.Accelerated() {
		t.Error("Accelerated() is false with an MTL backend loaded")
	}
	if !strings.Contains(c.SystemInfo, "ACCELERATE") {
		t.Errorf("system_info not captured: %q", c.SystemInfo)
	}
	// ⚠️ The consistency the (?m) bug broke: a machine reporting a GPU name
	// must not simultaneously report having no accelerator.
	if c.GPU != "" && !c.Accelerated() {
		t.Error("a GPU was named but Accelerated() says otherwise")
	}
}

func TestParseBenchCPUOnly(t *testing.T) {
	var c Capability
	parseBench(&c, cpuOnlyOutput, false)

	if c.GPU != "" {
		t.Errorf("GPU = %q, want empty on a CPU-only machine", c.GPU)
	}
	if c.Accelerated() {
		t.Errorf("Accelerated() is true with backends %v", c.Backends)
	}
	if c.EncodeMS != 2480.55 {
		t.Errorf("encode = %v, want 2480.55", c.EncodeMS)
	}
	// 2.48 s per 30 s window is a floor of ~0.083x real time — slow, but
	// the point is that it is reported rather than guessed.
	if rt := c.EncodeRealtime(); rt < 0.08 || rt > 0.09 {
		t.Errorf("EncodeRealtime = %v, want ~0.083", rt)
	}
}

// TestParseBenchNoGPURunOnlyTakesTiming: the second run measures the same
// machine, so it must contribute its timing and nothing else — otherwise a
// CPU-only re-run would erase the GPU discovered by the first.
func TestParseBenchNoGPURunOnlyTakesTiming(t *testing.T) {
	var c Capability
	parseBench(&c, benchOutput, false)
	parseBench(&c, cpuOnlyOutput, true)

	if c.GPU != "MTL0 (Apple M4)" {
		t.Errorf("the --no-gpu run overwrote the GPU name: %q", c.GPU)
	}
	if got := strings.Join(c.Backends, ","); got != "BLAS,MTL,CPU" {
		t.Errorf("the --no-gpu run appended backends: %q", got)
	}
	if c.EncodeNoGPUMS != 2480.55 {
		t.Errorf("EncodeNoGPUMS = %v, want 2480.55", c.EncodeNoGPUMS)
	}
	if speedup := c.GPUSpeedup(); speedup < 52 || speedup > 53 {
		t.Errorf("GPUSpeedup = %v, want ~52.8", speedup)
	}
}

func TestGPUSpeedupUnmeasured(t *testing.T) {
	if got := (Capability{EncodeMS: 47}).GPUSpeedup(); got != 0 {
		t.Errorf("GPUSpeedup with no CPU measurement = %v, want 0", got)
	}
	if got := (Capability{}).EncodeRealtime(); got != 0 {
		t.Errorf("EncodeRealtime with no measurement = %v, want 0", got)
	}
}

// TestWriteSilenceWAV pins the header the probe generates. whisper.cpp
// reads WAV through miniaudio and rejects anything malformed, so a wrong
// byte here turns every probe into "failed to read audio file".
func TestWriteSilenceWAV(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "s.wav")
	if err := writeSilenceWAV(path, 30); err != nil {
		t.Fatal(err)
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	// 44-byte canonical header + 30 s * 16 kHz * 2 bytes mono.
	const wantData = 30 * 16000 * 2
	if len(raw) != 44+wantData {
		t.Fatalf("file is %d bytes, want %d", len(raw), 44+wantData)
	}
	if string(raw[0:4]) != "RIFF" || string(raw[8:12]) != "WAVE" {
		t.Errorf("not a RIFF/WAVE file: %q", raw[:12])
	}
	if got := binary.LittleEndian.Uint32(raw[4:8]); got != uint32(36+wantData) {
		t.Errorf("RIFF size = %d, want %d", got, 36+wantData)
	}
	if got := binary.LittleEndian.Uint16(raw[22:24]); got != 1 {
		t.Errorf("channels = %d, want 1 (mono is what whisper.cpp requires)", got)
	}
	if got := binary.LittleEndian.Uint32(raw[24:28]); got != 16000 {
		t.Errorf("sample rate = %d, want 16000", got)
	}
	if got := binary.LittleEndian.Uint16(raw[34:36]); got != 16 {
		t.Errorf("bits per sample = %d, want 16", got)
	}
	if string(raw[36:40]) != "data" {
		t.Errorf("no data chunk: %q", raw[36:40])
	}
	if got := binary.LittleEndian.Uint32(raw[40:44]); got != wantData {
		t.Errorf("data size = %d, want %d", got, wantData)
	}
}

// TestProbeUsesWhisperCLINotBench guards the fix for the failure that
// motivated it: `whisper-bench -w 0` runs one encode, 256 decodes, 320
// batched and 4096 prompt runs, of which only the first was ever read —
// minutes of work on a CPU-only server for a number one encoder pass
// gives. Probe must reach for whisper-cli unless the CPU comparison is
// asked for.
func TestProbeUsesWhisperCLINotBench(t *testing.T) {
	if _, err := exec.LookPath(Binary); err != nil {
		t.Skip("whisper-cli not installed")
	}
	// No model: Probe must fail on that rather than on a missing binary,
	// which proves it looked up whisper-cli and not whisper-bench.
	_, err := Probe(context.Background(), "", 0, false)
	if !errors.Is(err, ErrNoModel) {
		t.Fatalf("err = %v, want ErrNoModel", err)
	}
}

// TestBackendKeyAliases pins the name normalisation. ggml prints "MTL"
// when loading and ships the file as libggml-metal.so; treating those as
// different backends made Metal report itself present-but-not-loaded on
// every Mac, directly above a verdict saying acceleration was working.
func TestBackendKeyAliases(t *testing.T) {
	for in, want := range map[string]string{
		"MTL": "metal", "metal": "metal",
		"CPU": "cpu", "cpu-haswell": "cpu", "cpu-apple_m4": "cpu",
		"BLAS": "blas", "blas": "blas",
		"Vulkan": "vulkan", "vulkan": "vulkan",
	} {
		if got := backendKey(in); got != want {
			t.Errorf("backendKey(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestNotLoaded(t *testing.T) {
	// Metal loaded; its on-disk name differs. Vulkan is installed and did
	// not load — the case that matters, and the one this field exists for.
	c := Capability{
		Backends:  []string{"BLAS", "MTL", "CPU"},
		Available: []string{"blas", "cpu-haswell", "metal", "vulkan"},
	}
	got := c.NotLoaded()
	if len(got) != 1 || got[0] != "vulkan" {
		t.Fatalf("NotLoaded = %v, want [vulkan]", got)
	}

	// Nothing installed beyond what loaded: no warning at all.
	clean := Capability{Backends: []string{"BLAS", "CPU"}, Available: []string{"blas", "cpu-haswell"}}
	if got := clean.NotLoaded(); len(got) != 0 {
		t.Errorf("NotLoaded = %v on a consistent machine, want none", got)
	}
}

// vulkanInfoLLVMPipe is real `vulkaninfo --summary` output from a container
// with no GPU passed through. Mesa's llvmpipe presents itself as a
// perfectly valid Vulkan device — deviceType is the only thing that says
// otherwise, and getting this wrong made the tool report "GPU acceleration
// is working" on a machine with no GPU at all.
const vulkanInfoLLVMPipe = `Devices:
========
GPU0:
	apiVersion         = 1.4.335
	driverVersion      = 26.0.8
	vendorID           = 0x10005
	deviceID           = 0x0000
	deviceType         = PHYSICAL_DEVICE_TYPE_CPU
	deviceName         = llvmpipe (LLVM 21.1.8, 256 bits)
	driverID           = DRIVER_ID_MESA_LLVMPIPE
	driverName         = llvmpipe
`

const vulkanInfoRealGPU = `Devices:
========
GPU0:
	apiVersion         = 1.3.289
	deviceType         = PHYSICAL_DEVICE_TYPE_INTEGRATED_GPU
	deviceName         = Intel(R) HD Graphics 620 (KBL GT2)
	driverID           = DRIVER_ID_INTEL_OPEN_SOURCE_MESA
`

func TestParseVulkanInfoSoftwareDevice(t *testing.T) {
	devs := parseVulkanInfo(vulkanInfoLLVMPipe)
	if len(devs) != 1 {
		t.Fatalf("parsed %d devices, want 1: %+v", len(devs), devs)
	}
	if devs[0].Name != "llvmpipe (LLVM 21.1.8, 256 bits)" {
		t.Errorf("name = %q", devs[0].Name)
	}
	if !devs[0].Software() {
		t.Error("llvmpipe was not recognised as software — this is the bug that reported a phantom GPU")
	}
}

func TestParseVulkanInfoRealDevice(t *testing.T) {
	devs := parseVulkanInfo(vulkanInfoRealGPU)
	if len(devs) != 1 {
		t.Fatalf("parsed %d devices, want 1", len(devs))
	}
	if devs[0].Software() {
		t.Errorf("an integrated GPU was misread as software: %+v", devs[0])
	}
}

// TestAcceleratedRejectsSoftwareOnly is the corrected behaviour: a loaded
// Vulkan backend is not, by itself, evidence of acceleration.
func TestAcceleratedRejectsSoftwareOnly(t *testing.T) {
	soft := Capability{
		Backends: []string{"Vulkan", "CPU"},
		Devices:  parseVulkanInfo(vulkanInfoLLVMPipe),
	}
	if soft.Accelerated() {
		t.Error("Accelerated() is true with only a software rasterizer")
	}
	if !soft.SoftwareOnly() {
		t.Error("SoftwareOnly() should flag this")
	}

	real := Capability{
		Backends: []string{"Vulkan", "CPU"},
		Devices:  parseVulkanInfo(vulkanInfoRealGPU),
	}
	if !real.Accelerated() {
		t.Error("Accelerated() is false with a real integrated GPU")
	}
	if real.SoftwareOnly() {
		t.Error("SoftwareOnly() should not flag a real GPU")
	}

	// No device list at all (Metal, or an image without vulkan-tools):
	// fall back to trusting the backend, since nothing contradicts it.
	metal := Capability{Backends: []string{"MTL", "CPU"}}
	if !metal.Accelerated() {
		t.Error("Accelerated() is false for Metal with no device list")
	}
}
