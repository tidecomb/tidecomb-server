package cli

import (
	"testing"

	"github.com/tidecomb/tidecomb-server/internal/passwords"
)

// TestPasswordFloorOption: unset means home; a typo stops the server
// rather than running weaker than the deployment asked for.
func TestPasswordFloorOption(t *testing.T) {
	defer func(v string) { servePasswordPolicy = v }(servePasswordPolicy)
	for in, want := range map[string]passwords.Policy{"": passwords.Home, "Exposed": passwords.Exposed} {
		servePasswordPolicy = in
		if got, err := passwordFloorOption(); err != nil || got != want {
			t.Errorf("%q: got %q, %v; want %q", in, got, err, want)
		}
	}
	servePasswordPolicy = "exposd"
	if _, err := passwordFloorOption(); err == nil {
		t.Error("a misspelt policy was accepted")
	}
}
