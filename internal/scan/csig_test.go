package scan

import (
	"bytes"
	"os"
	"path/filepath"
	"testing"
)

func writeFile(t *testing.T, dir, name string, data []byte) string {
	t.Helper()
	p := filepath.Join(dir, name)
	if err := os.WriteFile(p, data, 0o644); err != nil {
		t.Fatal(err)
	}
	return p
}

func sig(t *testing.T, path string) string {
	t.Helper()
	s, err := ContentSignature(path)
	if err != nil {
		t.Fatalf("ContentSignature(%s): %v", path, err)
	}
	return s
}

func TestContentSignatureIdenticalContent(t *testing.T) {
	dir := t.TempDir()
	data := bytes.Repeat([]byte("media-bytes"), 5000) // ~55 KiB, under one sample
	a := writeFile(t, dir, "a.mp4", data)
	b := writeFile(t, dir, "b.mp4", data)
	if sig(t, a) != sig(t, b) {
		t.Fatal("identical content produced different signatures")
	}
}

func TestContentSignatureDiffersOnContent(t *testing.T) {
	dir := t.TempDir()
	// Files larger than 128 KiB so head and tail are distinct regions.
	base := bytes.Repeat([]byte("x"), 300<<10)

	head := append([]byte(nil), base...)
	head[10] = 'Y' // change a byte in the head region
	tail := append([]byte(nil), base...)
	tail[len(tail)-10] = 'Z' // change a byte in the tail region

	sBase := sig(t, writeFile(t, dir, "base.mp4", base))
	sHead := sig(t, writeFile(t, dir, "head.mp4", head))
	sTail := sig(t, writeFile(t, dir, "tail.mp4", tail))

	if sBase == sHead {
		t.Error("head-region change did not alter the signature")
	}
	if sBase == sTail {
		t.Error("tail-region change did not alter the signature")
	}
}

func TestContentSignatureDiffersOnSize(t *testing.T) {
	dir := t.TempDir()
	// Same leading bytes, different length: the folded-in size must
	// distinguish them even though the head sample is identical.
	a := writeFile(t, dir, "a.mp4", bytes.Repeat([]byte("z"), 1000))
	b := writeFile(t, dir, "b.mp4", bytes.Repeat([]byte("z"), 2000))
	if sig(t, a) == sig(t, b) {
		t.Fatal("different sizes with identical prefix collided")
	}
}

func TestContentSignatureSmallFile(t *testing.T) {
	dir := t.TempDir()
	// A file well under the sample size hashes its whole content without error.
	if got := sig(t, writeFile(t, dir, "tiny.mp4", []byte("aaaa"))); got == "" {
		t.Fatal("empty signature for small file")
	}
}
