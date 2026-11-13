// Package cutover is temporary code for the mm → tc rename (TC-0181): what a
// server needs to carry data written under the old names over to the new
// ones. It runs on the maintainer's servers while they are cut over and is
// then deleted, before the dev branch merges, so the shipped product never
// contains the old names. Nothing outside this package should spell them.
//
// To remove: delete this package, then fix what the compiler reports (the
// call sites are the folder migration in internal/server/cutover.go and
// the old temp prefixes in remux.Sweep). The old transcript track name was
// removed on 2026-11-13, once every transcript on the maintainer's three
// servers had been re-saved under the new one.
package cutover
