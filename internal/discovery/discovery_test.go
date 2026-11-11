package discovery

import (
	"strings"
	"testing"
	"unicode/utf8"
)

func TestInstanceName(t *testing.T) {
	tests := []struct {
		name string
		host string
		want string
	}{
		{"plain", "studio", "studio"},
		{"macos fqdn", "studio.local", "studio"},
		{"trailing dot", "studio.local.", "studio"},
		{"router suffix", "nas.lan", "nas"},
		{"longest suffix wins", "box.home.arpa", "box"},
		{"strips at most one suffix", "nas.lan.local", "nas.lan"},
		{"keeps inner dots", "media.studio", "media.studio"},
		{"keeps spaces", "Mike's Mac mini", "Mike's Mac mini"},
		{"strips control chars", "stu\x00di\x07o", "studio"},
		{"trims whitespace", "  studio  ", "studio"},
		{"empty falls back", "", fallbackInstance},
		{"degenerate falls back", "\x01\x02", fallbackInstance},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := InstanceName(tt.host); got != tt.want {
				t.Errorf("InstanceName(%q) = %q, want %q", tt.host, got, tt.want)
			}
		})
	}
}

// The instance name has to fit one DNS label. Truncation must not split a
// multi-byte rune, or the record stops being valid UTF-8.
func TestInstanceNameTruncatesAtRuneBoundary(t *testing.T) {
	// 3 bytes per rune, so 63 bytes is not a whole number of runes away from
	// any cut point that ignores encoding.
	host := strings.Repeat("日", 40)
	got := InstanceName(host)

	if len(got) > maxInstanceBytes {
		t.Errorf("got %d bytes, want <= %d", len(got), maxInstanceBytes)
	}
	if !utf8.ValidString(got) {
		t.Errorf("truncated name is not valid UTF-8: %q", got)
	}
	if want := strings.Repeat("日", 21); got != want {
		t.Errorf("got %q, want %q", got, want)
	}
}

func TestInstanceNameKeepsExactlyMaxBytes(t *testing.T) {
	host := strings.Repeat("a", maxInstanceBytes)
	if got := InstanceName(host); got != host {
		t.Errorf("a %d-byte name should pass through unchanged, got %d bytes",
			maxInstanceBytes, len(got))
	}
}

// The published host record must never equal the machine's own host name: the
// system responder already owns that, and losing the resulting conflict renames
// the user's machine persistently.
func TestHostLabel(t *testing.T) {
	tests := []struct {
		name string
		host string
		want string
	}{
		{"simple", "studio", "studio-tidecomb"},
		{"strips local", "studio.local", "studio-tidecomb"},
		{"lowercases", "Studio", "studio-tidecomb"},
		{"spaces and apostrophes collapse", "Mike's Mac mini", "mike-s-mac-mini-tidecomb"},
		{"inner dots become dashes", "media.studio", "media-studio-tidecomb"},
		{"no leading or trailing dash", "--studio--", "studio-tidecomb"},
		{"empty falls back", "", fallbackInstance + "-tidecomb"},
		{"non-ascii falls back", "日本", fallbackInstance + "-tidecomb"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := HostLabel(tt.host); got != tt.want {
				t.Errorf("HostLabel(%q) = %q, want %q", tt.host, got, tt.want)
			}
		})
	}
}

func TestHostLabelNeverMatchesTheMachineName(t *testing.T) {
	for _, host := range []string{"studio", "studio.local", "Mike's Mac mini", ""} {
		label := HostLabel(host)
		if label == host || label == InstanceName(host) {
			t.Errorf("HostLabel(%q) = %q collides with the system host record", host, label)
		}
		if !strings.HasSuffix(label, hostSuffix) {
			t.Errorf("HostLabel(%q) = %q, want the %q namespace suffix", host, label, hostSuffix)
		}
	}
}

func TestHostLabelFitsLabelLimit(t *testing.T) {
	label := HostLabel(strings.Repeat("a", 200))
	if len(label) > maxInstanceBytes {
		t.Errorf("got %d bytes, want <= %d", len(label), maxInstanceBytes)
	}
	if !strings.HasSuffix(label, hostSuffix) {
		t.Errorf("truncation dropped the %q suffix: %q", hostSuffix, label)
	}
}

func TestTXT(t *testing.T) {
	txt := TXT("0.1.0")

	want := map[string]string{
		"api":   "0.1.0",
		"path":  "/api",
		"proto": "http",
	}
	if len(txt) != len(want) {
		t.Fatalf("got %d keys, want %d: %v", len(txt), len(want), txt)
	}
	for k, v := range want {
		if txt[k] != v {
			t.Errorf("TXT[%q] = %q, want %q", k, txt[k], v)
		}
	}
}

func TestAdvertiseRejectsInvalidPort(t *testing.T) {
	for _, port := range []int{0, -1} {
		if _, err := Advertise(Options{Port: port}); err == nil {
			t.Errorf("Advertise(port=%d) succeeded, want error", port)
		}
	}
}
