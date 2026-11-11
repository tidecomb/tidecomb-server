package cli

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"strings"
	"time"

	"github.com/spf13/cobra"

	"github.com/tidecomb/tidecomb-server/internal/whisper"
)

var (
	whisperCheckDataDir    string
	whisperCheckModel      string
	whisperCheckCompareCPU bool
	whisperCheckThreads    int
)

// whisperCheckCmd answers "what will speech-to-text actually cost on this
// machine", which is the one question about this feature that cannot be
// answered from the code.
//
// It exists as a CLI command rather than only a dashboard panel because the
// interesting cases are the ones where the dashboard is inconvenient: a
// headless server, and — the case that motivated it — *inside the
// container*, where the answer can differ from the host entirely. A GPU is
// visible to a container only if its device nodes and driver were passed
// in, so "does this help" has different answers on the two sides of that
// boundary and only one of them matters.
var whisperCheckCmd = &cobra.Command{
	Use:   "whisper-check",
	Short: "Measure what speech-to-text will cost on this machine",
	Long: `Measure what speech-to-text will cost on this machine.

Runs whisper.cpp's own benchmark twice — once as configured and once with
the GPU disabled — and reports which compute backends actually loaded, what
accelerator was found, and how long the encoder takes. The pair of timings
is the point: a machine with a GPU that is not being used produces two
numbers that are the same.

Needs a model. Install one from Settings > Setup, or pass --whisper-model.

Run it inside the container as well as on the host — a GPU reaches a
container only if its device nodes and driver were passed in, and the
answer that matters is the one from inside.`,
	RunE: func(cmd *cobra.Command, args []string) error {
		out := cmd.OutOrStdout()

		if !whisper.Available() {
			fmt.Fprintf(out, "whisper-cli: NOT INSTALLED\n\n")
			fmt.Fprintf(out, "The binary is a build-time component, not something the server can\n")
			fmt.Fprintf(out, "fetch at runtime. What to do depends on where you are:\n\n")
			if inContainer() {
				fmt.Fprintf(out, "  You appear to be INSIDE a container.\n\n")
				fmt.Fprintf(out, "  The image was built without whisper.cpp. Rebuild it — `task up`\n")
				fmt.Fprintf(out, "  runs `docker compose up -d --build` — and make sure the build is\n")
				fmt.Fprintf(out, "  not reusing a cached layer from before whisper.cpp was added to\n")
				fmt.Fprintf(out, "  the Dockerfile.\n")
			} else {
				fmt.Fprintf(out, "  You appear to be on the HOST, not inside the container.\n\n")
				fmt.Fprintf(out, "  If tidecomb runs in Docker here, the host's answer is not the one that\n")
				fmt.Fprintf(out, "  matters — a GPU reaches a container only if its device nodes and\n")
				fmt.Fprintf(out, "  driver were passed in, so host and container can disagree. Run it\n")
				fmt.Fprintf(out, "  where the server actually runs:\n\n")
				fmt.Fprintf(out, "      docker compose exec tidecomb tidecomb whisper-check\n\n")
				fmt.Fprintf(out, "  To measure the host itself instead: apt install whisper.cpp\n")
			}
			return errors.New("speech-to-text unavailable: whisper-cli is not installed")
		}

		dataDir, err := resolveDataDir(whisperCheckDataDir)
		if err != nil {
			return err
		}
		model := whisper.ModelPath(dataDir, whisperCheckModel)
		if model == "" {
			fmt.Fprintf(out, "whisper-cli: installed\n")
			fmt.Fprintf(out, "model:       NONE\n\n")
			fmt.Fprintf(out, "No model resolved. Install one from Settings > Setup (it lands in\n")
			fmt.Fprintf(out, "%s/plugins), or pass --whisper-model.\n", dataDir)
			return errors.New("speech-to-text unavailable: no model installed")
		}

		if whisperCheckCompareCPU {
			fmt.Fprintf(out, "Measuring… (with --compare-cpu this runs whisper-bench's full suite\n")
			fmt.Fprintf(out, "and can take many minutes on a slow CPU-only machine)\n\n")
		} else {
			fmt.Fprintf(out, "Measuring… (one encoder pass over generated silence; no media file needed)\n\n")
		}
		start := time.Now()
		c, err := whisper.Probe(context.Background(), model, whisperCheckThreads, whisperCheckCompareCPU)
		if err != nil {
			return err
		}
		printCapability(out, c, time.Since(start))
		return nil
	},
}

func printCapability(out io.Writer, c whisper.Capability, took time.Duration) {
	p := func(format string, a ...any) { fmt.Fprintf(out, format, a...) }

	p("whisper-cli   %s%s\n", c.BinaryPath, versionSuffix(c.Version))
	p("whisper-bench %s\n", c.BenchPath)
	p("model         %s (%.1f MiB)\n", c.Model, float64(c.ModelBytes)/(1<<20))
	if c.ThreadsAvailable > 0 {
		p("threads       %d of %d", c.Threads, c.ThreadsAvailable)
		if c.Threads > 0 && c.ThreadsAvailable >= c.Threads*2 {
			p("   ⚠️ using a fraction of this machine; try --threads %d", c.ThreadsAvailable)
		}
		p("\n")
	}
	p("backends      %s   (loaded)\n", strings.Join(c.Backends, ", "))
	notLoaded := c.NotLoaded()
	if len(notLoaded) > 0 {
		p("              %s   ⚠️ present on disk but did NOT load\n", strings.Join(notLoaded, ", "))
	}
	switch {
	case c.GPU != "":
		p("GPU           %s\n", c.GPU)
	case len(c.Devices) > 0:
		for _, d := range c.Devices {
			kind := "GPU"
			if d.Software() {
				kind = "⚠️ SOFTWARE (this is the CPU, not a GPU)"
			}
			p("device        %s — %s\n", d.Name, kind)
		}
	default:
		p("GPU           none found\n")
	}
	p("\n")

	p("encoder       %.0f ms per 30 s of audio\n", c.EncodeMS)
	if c.EncodeNoGPUMS > 0 {
		p("              %.0f ms with the GPU disabled\n", c.EncodeNoGPUMS)
	} else if c.Accelerated() {
		p("              (--compare-cpu also measures this with the GPU off)\n")
	}
	p("\n")

	// The verdict, which is the reason to run this at all.
	switch {
	case c.SoftwareOnly():
		p("VERDICT  ⚠️ NOT accelerated. A Vulkan backend loaded, but every device\n")
		p("         behind it is a software rasterizer — Mesa's llvmpipe and its\n")
		p("         kin present themselves as valid Vulkan devices and run\n")
		p("         entirely on the CPU. There is no GPU here.\n\n")
		if c.EncodeNoGPUMS > 0 {
			p("         The two timings above are therefore both CPU, and any\n")
			p("         difference between them is noise or thread count, not\n")
			p("         acceleration.\n\n")
		}
		p("         This is usually SLOWER than the plain CPU backend, whose\n")
		p("         AVX2 kernels are hand-written for this job. Turn the Vulkan\n")
		p("         backend back off (WHISPER_BLAS-style build arg) unless a\n")
		p("         real device shows up.\n\n")
		p("         To get a real one: pass the host GPU into the container\n")
		p("           devices:\n")
		p("             - /dev/dri:/dev/dri\n")
		p("         and confirm with `vulkaninfo --summary` that a device\n")
		p("         appears whose deviceType is not PHYSICAL_DEVICE_TYPE_CPU.\n")
	case c.GPU == "" && !c.Accelerated() && len(notLoaded) > 0:
		p("VERDICT  CPU only — but %s is INSTALLED and did not load.\n", strings.Join(notLoaded, ", "))
		p("         That means it found no usable device, which is a different\n")
		p("         problem from a missing package. Two things it needs:\n\n")
		p("           1. An ICD driver. libvulkan1 is only the loader;\n")
		p("              mesa-vulkan-drivers is what enumerates Intel and AMD\n")
		p("              GPUs. Run `vulkaninfo --summary` here to see what, if\n")
		p("              anything, this container can see.\n")
		p("           2. The device itself passed in. In compose:\n")
		p("                devices:\n")
		p("                  - /dev/dri:/dev/dri\n\n")
		p("         NVIDIA is the harder case: its Vulkan ICD is not in the\n")
		p("         Ubuntu archive, so it needs the proprietary driver plus the\n")
		p("         NVIDIA container runtime. Nouveau's NVK officially supports\n")
		p("         only Turing (RTX 20xx) and newer.\n")
	case c.GPU == "" && !c.Accelerated():
		p("VERDICT  CPU only. No GPU backend loaded — so nothing to compare against,\n")
		p("         and --compare-cpu would measure the same path twice.\n")
		p("         This works — efficient CPU inference is why whisper.cpp exists —\n")
		p("         but it is the slow path. If this machine has a GPU, it is not\n")
		p("         reaching whisper: on Linux that means installing a ggml backend\n")
		p("         package (libggml0-backend-vulkan) and, in a container, passing\n")
		p("         the device through. Note there is no CUDA backend in the Ubuntu\n")
		p("         archive at all, so NVIDIA acceleration means Vulkan.\n")
	case c.GPUSpeedup() >= 1.5:
		p("VERDICT  GPU acceleration is working: %.1fx faster than CPU alone.\n", c.GPUSpeedup())
	case c.GPUSpeedup() > 0:
		p("VERDICT  A GPU backend loaded but is barely helping (%.1fx).\n", c.GPUSpeedup())
		p("         Worth checking whether the device is really being used, or\n")
		p("         whether the CPU path is simply fast on this machine.\n")
	case c.Accelerated():
		p("VERDICT  A GPU backend loaded (%s) and is being used.\n", strings.Join(c.Backends, ", "))
		p("         Re-run with --compare-cpu to measure how much it is helping.\n")
	default:
		p("VERDICT  See the numbers above; nothing conclusive to add.\n")
	}
	p("\n")

	p("⚠️  The encoder is a FLOOR, not a prediction. It runs once per 30 s window\n")
	p("    whatever is in it; decoding adds more, in proportion to how much is\n")
	p("    actually said. A real transcription is the only honest measure of\n")
	p("    total cost, and the server records that ratio after it has run one.\n")
	if c.SystemInfo != "" {
		p("\n%s\n", c.SystemInfo)
	}
	p("\nmeasured in %s\n", took.Round(100*time.Millisecond))
}

// inContainer reports whether this process is running inside a container.
//
// A heuristic, and labelled as one in the output ("appear to be"): the
// /.dockerenv marker is Docker's own and /run/.containerenv is Podman's.
// Being wrong costs a misdirected suggestion, not a wrong measurement.
func inContainer() bool {
	for _, marker := range []string{"/.dockerenv", "/run/.containerenv"} {
		if _, err := os.Stat(marker); err == nil {
			return true
		}
	}
	return false
}

func versionSuffix(v string) string {
	if v == "" {
		return ""
	}
	return "  (" + v + ")"
}

func init() {
	whisperCheckCmd.Flags().StringVar(&whisperCheckDataDir, "data-dir", os.Getenv("TIDECOMB_DATA_DIR"),
		"data directory holding the installed model (also $TIDECOMB_DATA_DIR)")
	whisperCheckCmd.Flags().IntVar(&whisperCheckThreads, "threads", 0,
		"threads to measure with. 0 uses whisper-cli's own default, which is 4 "+
			"regardless of how many the machine has — worth raising on a box with "+
			"more, since the encoder scales well with threads")
	whisperCheckCmd.Flags().BoolVar(&whisperCheckCompareCPU, "compare-cpu", false,
		"also measure the encoder with the GPU disabled, to show whether the GPU is "+
			"helping. Uses whisper-bench, which runs a full benchmark suite and can "+
			"take many minutes on a slow CPU-only machine")
	whisperCheckCmd.Flags().StringVar(&whisperCheckModel, "whisper-model", os.Getenv("TIDECOMB_WHISPER_MODEL"),
		"model file to measure with, overriding the installed one (also $TIDECOMB_WHISPER_MODEL)")
	rootCmd.AddCommand(whisperCheckCmd)
}
