package remux

import (
	"go/ast"
	"go/parser"
	"go/token"
	"io/fs"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
)

// TestTempPrefixesCoverEveryDstlessSpecLiteral is the general form of
// TestSweepOrphans' three new fixtures: rather than enumerating the strings
// `.subout-`/`.subedit-`/`.thumbembed-` and trusting nothing else in the
// tree shares their shape, it statically finds every `Spec` literal in the
// module with no `Dst` field — which is exactly the set that ends up
// beside the *source* file rather than in scratch space, per `Spec.dst()`
// — and asserts its `Prefix` is registered in TempPrefixes.
//
// This is the check finding 5 asks for: `.mmtag-`, `.movconvert-` and now
// `.subout-`/`.subedit-`/`.thumbembed-` all went unregistered because
// nothing re-derived the rule from the call sites themselves. A future
// fourth recurrence fails this test instead of waiting to be found by
// planning the next item.
//
// Deliberately conservative: a `Dst` key present with any value (even a
// variable ffmpeg.Run cannot resolve statically) is treated as "has a
// destination" and skipped, since dst() only falls back to Src when Dst is
// the empty string. Every real call site today either omits Dst entirely
// or sets it to a non-empty value — none passes an empty string literal —
// so this does not need to prove that case too; if one ever does, it will
// still be caught because the fallback path is unconditional.
func TestTempPrefixesCoverEveryDstlessSpecLiteral(t *testing.T) {
	root, err := filepath.Abs(filepath.Join("..", ".."))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(root, "go.mod")); err != nil {
		t.Fatalf("resolving module root: %v", err)
	}

	fset := token.NewFileSet()
	skipDirs := map[string]bool{
		".git": true, "node_modules": true, "web": true, ".data": true,
	}

	err = filepath.WalkDir(root, func(path string, d fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		if d.IsDir() {
			if path != root && (skipDirs[d.Name()] || strings.HasPrefix(d.Name(), ".")) {
				return filepath.SkipDir
			}
			return nil
		}
		if !strings.HasSuffix(path, ".go") || strings.HasSuffix(path, "_test.go") {
			// A test's own Spec literal writes into t.TempDir(), never a
			// real library, so it is not a leak surface this list needs to
			// know about — registering "remuxtest" would just be noise.
			return nil
		}
		file, err := parser.ParseFile(fset, path, nil, parser.SkipObjectResolution)
		if err != nil {
			return err
		}
		isRemuxPkg := file.Name.Name == "remux"

		ast.Inspect(file, func(n ast.Node) bool {
			cl, ok := n.(*ast.CompositeLit)
			if !ok {
				return true
			}
			if !namesSpec(cl.Type, isRemuxPkg) {
				return true
			}

			var hasDst bool
			var prefix string
			for _, elt := range cl.Elts {
				kv, ok := elt.(*ast.KeyValueExpr)
				if !ok {
					continue // a positional literal is not used anywhere for Spec; nothing to key off
				}
				key, ok := kv.Key.(*ast.Ident)
				if !ok {
					continue
				}
				switch key.Name {
				case "Dst":
					if lit, ok := kv.Value.(*ast.BasicLit); ok && lit.Kind == token.STRING {
						if s, err := strconv.Unquote(lit.Value); err == nil && s == "" {
							continue // an explicit empty string is still "no Dst" per Spec.dst()
						}
					}
					hasDst = true
				case "Prefix":
					if lit, ok := kv.Value.(*ast.BasicLit); ok && lit.Kind == token.STRING {
						if s, err := strconv.Unquote(lit.Value); err == nil {
							prefix = s
						}
					}
				}
			}
			if hasDst || prefix == "" {
				return true
			}
			want := "." + prefix + "-"
			if !registered(want) {
				pos := fset.Position(cl.Pos())
				t.Errorf("%s: remux.Spec{Prefix: %q} has no Dst, so Run places its temp beside Src — add %q to TempPrefixes (internal/remux/sweep.go)", pos, prefix, want)
			}
			return true
		})
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
}

// namesSpec reports whether typ is a reference to the remux package's Spec
// type — either `remux.Spec` from any package, or the bare `Spec` from
// within the remux package's own files.
func namesSpec(typ ast.Expr, isRemuxPkg bool) bool {
	switch t := typ.(type) {
	case *ast.SelectorExpr:
		pkg, ok := t.X.(*ast.Ident)
		return ok && pkg.Name == "remux" && t.Sel.Name == "Spec"
	case *ast.Ident:
		return isRemuxPkg && t.Name == "Spec"
	}
	return false
}

func registered(prefix string) bool {
	for _, p := range TempPrefixes {
		if p == prefix {
			return true
		}
	}
	return false
}
