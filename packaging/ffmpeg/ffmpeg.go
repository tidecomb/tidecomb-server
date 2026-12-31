// Package ffmpeg is the definition of the ffmpeg this project builds and ships:
// ffmpeg.conf, which the container image, the Windows build and install.sh read.
//
// The Go side exists for tests only. They hold what cannot read the file (the
// macOS pins, the documents that name a version) to it, and compare the ffmpeg
// a machine has with it. The file is embedded so that a compiled test, copied
// into a container or run against an app bundle, still knows it. The server does
// not import this package.
package ffmpeg

import (
	_ "embed"
	"fmt"
	"os"
	"slices"
	"strings"
)

//go:embed ffmpeg.conf
var conf string

// Definition returns ffmpeg.conf's values by name, with ${NAME} replaced.
func Definition() (map[string]string, error) {
	values := map[string]string{}
	for n, line := range strings.Split(conf, "\n") {
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		name, value, ok := strings.Cut(line, "=")
		if !ok {
			return nil, fmt.Errorf("ffmpeg.conf:%d: not NAME=value", n+1)
		}
		if len(value) > 1 && value[0] == '"' && value[len(value)-1] == '"' {
			value = value[1 : len(value)-1]
		}
		values[name] = os.Expand(value, func(k string) string { return values[k] })
	}
	return values, nil
}

// Differences compares the output of "ffmpeg -version" with the definition for a
// platform (a GOOS) and says, one line each, how that ffmpeg is not ours. Only
// the version is compared where the definition has no feature list.
func Differences(versionOutput, goos string) ([]string, error) {
	def, err := Definition()
	if err != nil {
		return nil, err
	}
	var version string
	var configured []string
	for _, line := range strings.Split(versionOutput, "\n") {
		if rest, ok := strings.CutPrefix(line, "ffmpeg version "); ok {
			version, _, _ = strings.Cut(rest, " ")
		}
		if rest, ok := strings.CutPrefix(line, "configuration: "); ok {
			configured = strings.Fields(rest)
		}
	}
	var out []string
	if version != def["FFMPEG_VERSION"] {
		out = append(out, fmt.Sprintf("it is version %s, we ship %s", version, def["FFMPEG_VERSION"]))
	}
	platform, ok := def["FFMPEG_"+strings.ToUpper(goos)]
	if !ok {
		return out, nil
	}
	var missing []string
	for _, flag := range strings.Fields(def["FFMPEG_BASE"] + " " + def["FFMPEG_LIBS"] + " " + platform) {
		if !slices.Contains(configured, flag) {
			missing = append(missing, flag)
		}
	}
	if len(missing) > 0 {
		out = append(out, "it was built without "+strings.Join(missing, " "))
	}
	return out, nil
}
