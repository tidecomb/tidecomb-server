package whisper

import (
	"bytes"
	"context"
	"encoding/binary"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"
)

// BenchBinary is whisper.cpp's benchmark tool. It ships alongside
// whisper-cli in both targets — Ubuntu's whisper.cpp package and Homebrew's
// whisper-cpp formula — so its absence means an unusual install rather than
// a supported configuration.
const BenchBinary = "whisper-bench"

// probeTimeout bounds a measurement.
//
// ⚠️ Generous on purpose. The first version used three minutes against
// whisper-bench and killed a CPU-only server mid-run, reporting
// "signal: killed" and a fragment of allocator output — which reads as a
// crash or an OOM and is neither. Slow hardware is exactly what this
// command exists to measure, so it must not have a deadline that the slow
// case trips.
const probeTimeout = 15 * time.Minute

// Capability is what this server can actually do, measured rather than
// assumed.
//
// It exists because this feature's cost is entirely hardware-dependent and
// nothing else in the product is: the same request is seconds on one
// machine and hours on another, and the difference is not visible from
// anything the server otherwise knows about itself.
type Capability struct {
	// BinaryPath is whisper-cli, which does the work. BenchPath is
	// whisper-bench, which produced these measurements. Separate
	// executables that can in principle come from different installs, so
	// both are reported rather than conflated.
	BinaryPath string
	BenchPath  string
	Version    string // "1.9.2", empty if it could not be read
	Model      string
	ModelBytes int64

	// Backends are the ggml compute backends that actually loaded, in load
	// order — "BLAS", "CPU", "MTL" (Metal), "Vulkan", "RPC".
	//
	// ⚠️ This is the runtime truth and the thing worth reading. The
	// system_info line reports *compile-time* flags, so a build compiled
	// with Vulkan support that finds no usable device still advertises it
	// there while loading nothing here.
	Backends []string
	// GPU is the accelerator ggml found, empty when there is none. On a
	// machine with a card but no usable driver this is empty while the
	// card is plainly present — which is the answer, not a gap.
	GPU string

	// Available are the ggml backend libraries present on disk, whether or
	// not they loaded — derived from the directory the loaded ones came
	// from.
	//
	// ⚠️ This is what separates "the package is not installed" from
	// "installed but it found no usable device", which are the same
	// symptom (the backend does not appear in Backends) with completely
	// different remedies. Without it, someone who enabled a GPU backend
	// and still sees CPU-only has no way to tell which of the two
	// happened.
	Available []string

	// Devices are the Vulkan devices vulkaninfo enumerates, when a Vulkan
	// backend is in play. Empty on other backends and on images without
	// vulkan-tools.
	Devices []Device

	Threads          int // threads whisper will use
	ThreadsAvailable int // threads the machine has

	// EncodeMS is the encoder's cost for one 30-second window of audio,
	// with whatever acceleration is available. EncodeNoGPUMS is the same
	// measurement with the GPU disabled, so the two together say whether
	// the GPU is doing anything at all. Zero means not measured.
	EncodeMS      float64
	EncodeNoGPUMS float64

	SystemInfo string // the raw system_info line, for a bug report
}

// Accelerated reports whether a GPU backend loaded.
func (c Capability) Accelerated() bool {
	if !c.hasGPUBackend() {
		return false
	}
	// ⚠️ A loaded GPU backend is not proof of a GPU. Mesa ships llvmpipe, a
	// software rasterizer that presents itself as a perfectly valid Vulkan
	// device running entirely on the CPU — so the Vulkan backend loads,
	// reports success, and computes on the same cores the "CPU" path uses.
	// Trusting the backend name alone reported "GPU acceleration is
	// working" on a machine with no usable GPU at all.
	if len(c.Devices) > 0 && !c.hasRealDevice() {
		return false
	}
	return true
}

func (c Capability) hasGPUBackend() bool {
	for _, b := range c.Backends {
		switch b {
		case "MTL", "Vulkan", "CUDA", "HIP", "SYCL", "CANN":
			return true
		}
	}
	return false
}

// hasRealDevice reports whether any enumerated device is actual hardware.
func (c Capability) hasRealDevice() bool {
	for _, d := range c.Devices {
		if !d.Software() {
			return true
		}
	}
	return false
}

// SoftwareOnly reports the case worth shouting about: a GPU backend loaded,
// and every device behind it is a software rasterizer.
func (c Capability) SoftwareOnly() bool {
	return c.hasGPUBackend() && len(c.Devices) > 0 && !c.hasRealDevice()
}

// Device is one Vulkan device as vulkaninfo reports it.
type Device struct {
	Name   string
	Type   string // PHYSICAL_DEVICE_TYPE_CPU, _DISCRETE_GPU, _INTEGRATED_GPU…
	Driver string
}

// Software reports whether this "device" is really the CPU wearing a
// Vulkan hat — Mesa's llvmpipe/lavapipe, or SwiftShader.
func (d Device) Software() bool {
	if strings.Contains(strings.ToUpper(d.Type), "TYPE_CPU") {
		return true
	}
	n := strings.ToLower(d.Name + " " + d.Driver)
	for _, s := range []string{"llvmpipe", "lavapipe", "swiftshader", "softpipe"} {
		if strings.Contains(n, s) {
			return true
		}
	}
	return false
}

// NotLoaded are backend libraries present on disk that did not load.
//
// For a GPU backend that means the package is installed and no usable
// device was found — a completely different problem from the package being
// absent, and indistinguishable from it without this.
func (c Capability) NotLoaded() []string {
	loaded := map[string]bool{}
	for _, b := range c.Backends {
		loaded[backendKey(b)] = true
	}
	var out []string
	for _, a := range c.Available {
		if !loaded[backendKey(a)] {
			out = append(out, a)
		}
	}
	return out
}

// backendKey normalises the two names ggml uses for the same backend: the
// short name it prints when loading ("MTL", "CPU") and the library's file
// name ("metal", "cpu-haswell").
//
// ⚠️ Without the alias, Metal reported itself as present-but-not-loaded on
// every Mac — a false warning directly above a verdict saying acceleration
// was working. A spurious warning here is worse than none, because the
// whole point of this field is to be believed.
func backendKey(name string) string {
	n := strings.ToLower(strings.TrimSpace(name))
	// Variant suffixes exist only on disk: cpu-haswell, cpu-apple_m4.
	if i := strings.IndexByte(n, '-'); i > 0 {
		n = n[:i]
	}
	switch n {
	case "mtl":
		return "metal"
	}
	return n
}

// GPUSpeedup is how many times faster the encoder is with the GPU than
// without. Zero when either measurement is missing.
//
// A value at or near 1 on a machine that has a GPU is the interesting
// result: the card is present, a backend may even have loaded, and it is
// not helping.
func (c Capability) GPUSpeedup() float64 {
	if c.EncodeMS <= 0 || c.EncodeNoGPUMS <= 0 {
		return 0
	}
	return c.EncodeNoGPUMS / c.EncodeMS
}

// EncodeRealtime is the encoder's cost as a fraction of the audio it
// covers — 47 ms of work per 30 s window is 0.0016.
//
// ⚠️ A floor, not an estimate of total cost. The encoder runs once per
// window whatever is in it; decoding adds more, in proportion to how much
// is actually said. A silent file costs about this, and a dense one costs
// several times it. The only honest total is a measured one, which is why
// the server records the real ratio after a transcription rather than
// predicting it from here.
func (c Capability) EncodeRealtime() float64 {
	if c.EncodeMS <= 0 {
		return 0
	}
	return c.EncodeMS / 30000
}

var (
	backendRe = regexp.MustCompile(`load_backend: loaded (\S+) backend`)
	// (?m): $ must mean end of line here, not end of the whole output —
	// without it this silently never matches, and a machine with a working
	// GPU reports having none while the speedup number says otherwise.
	gpuNameRe  = regexp.MustCompile(`(?m)GPU name:\s*(.+?)\s*$`)
	threadsRe  = regexp.MustCompile(`n_threads\s*=\s*(\d+)\s*/\s*(\d+)`)
	encodeRe   = regexp.MustCompile(`encode time\s*=\s*([0-9.]+)\s*ms`)
	sysInfoRe  = regexp.MustCompile(`system_info:.*`)
	benchVerRe = regexp.MustCompile(`whisper\.cpp version:?\s*(\S+)`)
)

// Probe measures what this server can do with the given model.
//
// It transcribes 30 seconds of generated silence — one encoder window, the
// unit whisper works in — and reads the backends, accelerator and encoder
// timing out of whisper-cli's own diagnostics. No media file is needed and
// the silence is synthesised here, so this depends on nothing but the
// binary and the model.
//
// ⚠️ It deliberately does NOT use whisper-bench for this. `whisper-bench
// -w 0` runs the whole suite — one encode, 256 decodes, 320 batched, 4096
// prompt — and only the first of those was ever read here. That is
// seconds on a fast machine and *many minutes* on a slow CPU-only one,
// which is precisely the hardware this command exists to characterise.
// One encode pass measures the same thing for a tiny fraction of the work.
//
// compareCPU additionally measures the encoder with the GPU disabled, so
// the two numbers together say whether the GPU is doing anything. That
// path does need whisper-bench, because whisper-cli has no --no-gpu
// switch — and it is therefore slow, which is why it is opt-in rather
// than always on.
func Probe(ctx context.Context, model string, threads int, compareCPU bool) (Capability, error) {
	path, err := exec.LookPath(Binary)
	if err != nil {
		return Capability{}, fmt.Errorf("whisper: %s is not installed: %w", Binary, err)
	}
	if model == "" {
		return Capability{}, ErrNoModel
	}
	c := Capability{BinaryPath: path, Model: model}
	if p, err := exec.LookPath(BenchBinary); err == nil {
		c.BenchPath = p
	}
	if fi, err := statFile(model); err == nil {
		c.ModelBytes = fi
	}
	c.Version = binaryVersion(ctx)

	out, err := runSilence(ctx, model, threads)
	if err != nil {
		return c, err
	}
	parseBench(&c, out, false)

	// Only when Vulkan is in play: it is the backend that can be backed by
	// a software rasterizer, and the extra process is not worth paying on
	// machines where the question cannot arise.
	for _, b := range c.Backends {
		if strings.EqualFold(b, "Vulkan") {
			c.Devices = probeVulkanDevices(ctx)
			break
		}
	}

	if compareCPU {
		if c.BenchPath == "" {
			return c, fmt.Errorf("whisper: %s is not installed, so the CPU comparison cannot run", BenchBinary)
		}
		noGPU, err := runBenchNoGPU(ctx, model, threads)
		if err != nil {
			return c, err
		}
		parseBench(&c, noGPU, true)
	}
	return c, nil
}

// silenceSeconds is the length of the generated sample. Thirty seconds is
// whisper's own context window, so this is exactly one encoder pass —
// shorter would be padded to the same work, longer would be two passes.
const silenceSeconds = 30

// runSilence transcribes generated silence and returns whisper-cli's
// diagnostic output.
//
// Silence rather than speech because the encoder is what is being measured
// and it runs over the window whatever is in it. That is also why the
// resulting number is documented as a floor: real speech adds decoding on
// top, which silence does not exercise.
func runSilence(ctx context.Context, model string, threads int) (string, error) {
	dir, err := os.MkdirTemp("", "mm-whisper-probe-")
	if err != nil {
		return "", err
	}
	defer os.RemoveAll(dir)

	wav := filepath.Join(dir, "silence.wav")
	if err := writeSilenceWAV(wav, silenceSeconds); err != nil {
		return "", err
	}
	// -nt drops timestamps from stdout; the diagnostics this reads are on
	// stderr and are not suppressed by it. Not niced: the whole purpose is
	// to measure how fast this machine is, and measuring at a lower
	// priority than the work being predicted would measure the wrong thing.
	args := []string{"-m", model, "-f", wav, "-l", "en", "-nt"}
	if threads > 0 {
		args = append(args, "-t", strconv.Itoa(threads))
	}
	return runProbe(ctx, Binary, args...)
}

// runBenchNoGPU measures the encoder with the GPU disabled.
//
// ⚠️ It must be given the same thread count as the accelerated run.
// whisper-bench defaults to 4 threads whatever it is told elsewhere, so
// omitting this compared a 12-thread accelerated run against a 4-thread
// CPU one and reported the thread difference as a GPU speedup — a
// fabricated 1.9x on a machine whose "GPU" was a software rasterizer.
func runBenchNoGPU(ctx context.Context, model string, threads int) (string, error) {
	args := []string{"-m", model, "-ng"}
	if threads > 0 {
		args = append(args, "-t", strconv.Itoa(threads))
	}
	return runProbe(ctx, BenchBinary, args...)
}

func runProbe(ctx context.Context, bin string, args ...string) (string, error) {
	ctx, cancel := context.WithTimeout(ctx, probeTimeout)
	defer cancel()
	cmd := exec.CommandContext(ctx, bin, args...)
	// Same GGML_BACKEND_PATH need as run() in whisper.go — see whisperEnv.
	// whisper-bench (bin may be BenchBinary) is not bundled in the DMG as
	// of this writing, but this keeps the probe correct the day it is,
	// and costs nothing when it is not: an unresolved @executable_path is
	// just one more failed dlopen that the default search ignores.
	cmd.Env = whisperEnv()
	out, err := cmd.CombinedOutput()
	if err != nil {
		// A deadline reads as "signal: killed" from Wait, which looks like
		// a crash. Say what actually happened, since on slow hardware this
		// is the likeliest failure and the least self-explanatory.
		if ctx.Err() != nil {
			return string(out), fmt.Errorf(
				"whisper: %s did not finish within %s — this machine may simply be very slow for speech-to-text: %s",
				bin, probeTimeout, lastLines(string(out), 3))
		}
		return string(out), fmt.Errorf("whisper: %s failed: %v: %s",
			bin, err, lastLines(string(out), 4))
	}
	return string(out), nil
}

// writeSilenceWAV writes n seconds of 16 kHz mono silence.
//
// Written here rather than shelled out to ffmpeg: the probe should depend
// on as little as possible, and a machine that can transcribe but cannot
// run ffmpeg should still be able to answer how fast it is.
func writeSilenceWAV(path string, seconds int) error {
	const rate = 16000
	samples := rate * seconds
	dataBytes := samples * 2 // 16-bit mono

	var b bytes.Buffer
	b.WriteString("RIFF")
	binary.Write(&b, binary.LittleEndian, uint32(36+dataBytes))
	b.WriteString("WAVEfmt ")
	binary.Write(&b, binary.LittleEndian, uint32(16))     // fmt chunk size
	binary.Write(&b, binary.LittleEndian, uint16(1))      // PCM
	binary.Write(&b, binary.LittleEndian, uint16(1))      // mono
	binary.Write(&b, binary.LittleEndian, uint32(rate))   // sample rate
	binary.Write(&b, binary.LittleEndian, uint32(rate*2)) // byte rate
	binary.Write(&b, binary.LittleEndian, uint16(2))      // block align
	binary.Write(&b, binary.LittleEndian, uint16(16))     // bits per sample
	b.WriteString("data")
	binary.Write(&b, binary.LittleEndian, uint32(dataBytes))
	b.Write(make([]byte, dataBytes))
	return os.WriteFile(path, b.Bytes(), 0o600)
}

func parseBench(c *Capability, out string, noGPU bool) {
	if m := encodeRe.FindStringSubmatch(out); m != nil {
		if v, err := strconv.ParseFloat(m[1], 64); err == nil {
			if noGPU {
				c.EncodeNoGPUMS = v
			} else {
				c.EncodeMS = v
			}
		}
	}
	if noGPU {
		return // everything below describes the machine, not the run
	}
	for _, m := range backendRe.FindAllStringSubmatch(out, -1) {
		c.Backends = append(c.Backends, m[1])
	}
	c.Available = backendsOnDisk(out)
	if m := gpuNameRe.FindStringSubmatch(out); m != nil {
		c.GPU = strings.TrimSpace(m[1])
	}
	if m := threadsRe.FindStringSubmatch(out); m != nil {
		c.Threads, _ = strconv.Atoi(m[1])
		c.ThreadsAvailable, _ = strconv.Atoi(m[2])
	}
	if m := sysInfoRe.FindString(out); m != "" {
		c.SystemInfo = strings.TrimSpace(m)
	}
}

// backendLoadedFromRe captures the path a backend was loaded from, which is
// how the backend directory is discovered without hardcoding one per
// platform (/usr/lib/<triplet>/ggml on Debian, a Cellar libexec on
// Homebrew, elsewhere in a bundle).
var backendLoadedFromRe = regexp.MustCompile(`load_backend: loaded \S+ backend from (\S+)`)

// backendsOnDisk lists every ggml backend library sitting beside the ones
// that loaded, by their short name ("blas", "vulkan", "cpu-haswell").
//
// A backend present here but absent from Backends is installed and did not
// load — on a GPU backend that almost always means no usable device was
// found. A backend in neither is simply not installed.
func backendsOnDisk(out string) []string {
	m := backendLoadedFromRe.FindStringSubmatch(out)
	if m == nil {
		return nil
	}
	entries, err := os.ReadDir(filepath.Dir(m[1]))
	if err != nil {
		return nil
	}
	var found []string
	for _, e := range entries {
		name := e.Name()
		if !strings.HasPrefix(name, "libggml-") {
			continue
		}
		name = strings.TrimPrefix(name, "libggml-")
		if i := strings.IndexByte(name, '.'); i > 0 {
			name = name[:i]
		}
		if name != "" && name != "base" {
			found = append(found, name)
		}
	}
	sort.Strings(found)
	return found
}

// VulkanInfoBinary enumerates Vulkan devices. It ships in vulkan-tools and
// is installed alongside the Vulkan backend, because it is the only direct
// answer to "what does this machine actually see".
const VulkanInfoBinary = "vulkaninfo"

var (
	vkDeviceNameRe = regexp.MustCompile(`(?m)^\s*deviceName\s*=\s*(.+?)\s*$`)
	vkDeviceTypeRe = regexp.MustCompile(`(?m)^\s*deviceType\s*=\s*(\S+)`)
	vkDriverIDRe   = regexp.MustCompile(`(?m)^\s*driverID\s*=\s*(\S+)`)
)

// probeVulkanDevices asks vulkaninfo what is present.
//
// Best-effort in every direction: no vulkaninfo, a failure, or no devices
// all yield nothing rather than an error, because this only ever adds
// detail to a measurement that already succeeded.
//
// It is worth the extra process precisely because the backend list lies by
// omission here — Mesa's llvmpipe makes the Vulkan backend load on a
// machine with no GPU whatsoever, and only the device type distinguishes
// that from real hardware.
func probeVulkanDevices(ctx context.Context) []Device {
	if _, err := exec.LookPath(VulkanInfoBinary); err != nil {
		return nil
	}
	ctx, cancel := context.WithTimeout(ctx, 60*time.Second)
	defer cancel()
	out, err := exec.CommandContext(ctx, VulkanInfoBinary, "--summary").CombinedOutput()
	if err != nil && len(out) == 0 {
		return nil
	}
	return parseVulkanInfo(string(out))
}

// parseVulkanInfo pulls the device blocks out of `vulkaninfo --summary`.
//
// The blocks are delimited by "GPUn:" headers — a name vulkaninfo uses for
// every device including the ones that are not GPUs at all, which is the
// whole reason deviceType has to be read rather than assumed.
func parseVulkanInfo(out string) []Device {
	i := strings.Index(out, "Devices:")
	if i < 0 {
		return nil
	}
	var devices []Device
	blocks := regexp.MustCompile(`(?m)^GPU\d+:`).Split(out[i:], -1)
	for _, b := range blocks[1:] {
		var d Device
		if m := vkDeviceNameRe.FindStringSubmatch(b); m != nil {
			d.Name = m[1]
		}
		if m := vkDeviceTypeRe.FindStringSubmatch(b); m != nil {
			d.Type = m[1]
		}
		if m := vkDriverIDRe.FindStringSubmatch(b); m != nil {
			d.Driver = m[1]
		}
		if d.Name != "" || d.Type != "" {
			devices = append(devices, d)
		}
	}
	return devices
}

// binaryVersion reads whisper-cli's version, or "" when it cannot.
// Best-effort: a missing version is cosmetic, not a failure.
func binaryVersion(ctx context.Context) string {
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	out, err := exec.CommandContext(ctx, Binary, "--version").Output()
	if err != nil && len(out) == 0 {
		return ""
	}
	if m := benchVerRe.FindStringSubmatch(string(out)); m != nil {
		return m[1]
	}
	return ""
}

func lastLines(s string, n int) string {
	lines := strings.Split(strings.TrimSpace(s), "\n")
	if len(lines) > n {
		lines = lines[len(lines)-n:]
	}
	return strings.Join(lines, "; ")
}

// statFile returns a file's size.
func statFile(path string) (int64, error) {
	fi, err := os.Stat(path)
	if err != nil {
		return 0, err
	}
	return fi.Size(), nil
}
