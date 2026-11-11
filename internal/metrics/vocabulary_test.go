package metrics

import (
	"go/ast"
	"go/parser"
	"go/token"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
)

// The label vocabularies in this package duplicate names that are declared
// elsewhere — telemetry's events, db's events and job names — because those
// packages must not import this one. The duplication is fine; the drift is
// not.
//
// This test is the coupling. Without it, adding an event name at a call site
// silently counts it as "other": the event appears in the log and in
// library_events, and the metric that was supposed to alert on it stays flat.
// That is exactly what happened to temp_swept and upload_failed, and it is
// why the file that declares knownEvents claims a test like this already
// existed. Now it does.
//
// It reads the constant declarations rather than importing the packages, so
// it cannot itself introduce the import this arrangement exists to avoid.
func TestKnownEventsCoversTheVocabulary(t *testing.T) {
	for _, c := range []struct {
		file   string
		prefix string
		known  map[string]bool
		label  string
	}{
		{"../telemetry/telemetry.go", "Event", knownEvents, "knownEvents"},
		{"../db/events.go", "Event", knownEvents, "knownEvents"},
		{"../db/jobs.go", "Job", knownJobs, "knownJobs"},
	} {
		for name, value := range stringConsts(t, c.file, c.prefix) {
			if !c.known[value] {
				t.Errorf("%s declares %s = %q, which %s does not list — "+
					"it would be counted as \"other\" and never alert",
					filepath.Base(c.file), name, value, c.label)
			}
		}
	}
}

// And the reverse: a name in the metric vocabulary that nothing declares is
// either a typo or a leftover, and both make the list lie about what it
// covers.
func TestKnownEventsHasNoStrays(t *testing.T) {
	declared := map[string]bool{}
	for _, f := range []string{"../telemetry/telemetry.go", "../db/events.go"} {
		for _, v := range stringConsts(t, f, "Event") {
			declared[v] = true
		}
	}
	for name := range knownEvents {
		if !declared[name] {
			t.Errorf("knownEvents lists %q, which no package declares", name)
		}
	}
	declaredJobs := stringConsts(t, "../db/jobs.go", "Job")
	byValue := map[string]bool{}
	for _, v := range declaredJobs {
		byValue[v] = true
	}
	for name := range knownJobs {
		if !byValue[name] {
			t.Errorf("knownJobs lists %q, which db declares no constant for", name)
		}
	}
}

// stringConsts returns the string-valued constants in file whose names start
// with prefix, as name -> value.
func stringConsts(t *testing.T, file, prefix string) map[string]string {
	t.Helper()
	fset := token.NewFileSet()
	f, err := parser.ParseFile(fset, file, nil, 0)
	if err != nil {
		t.Fatalf("parsing %s: %v", file, err)
	}
	out := map[string]string{}
	for _, decl := range f.Decls {
		gd, ok := decl.(*ast.GenDecl)
		if !ok || gd.Tok != token.CONST {
			continue
		}
		for _, spec := range gd.Specs {
			vs, ok := spec.(*ast.ValueSpec)
			if !ok {
				continue
			}
			for i, ident := range vs.Names {
				if !strings.HasPrefix(ident.Name, prefix) || i >= len(vs.Values) {
					continue
				}
				lit, ok := vs.Values[i].(*ast.BasicLit)
				if !ok || lit.Kind != token.STRING {
					continue
				}
				v, err := strconv.Unquote(lit.Value)
				if err != nil {
					continue
				}
				out[ident.Name] = v
			}
		}
	}
	if len(out) == 0 {
		t.Fatalf("found no %s* string constants in %s — has it been renamed?", prefix, file)
	}
	return out
}
