package scan

import (
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"hash"
	"io"
	"os"
)

// csigSample is how many bytes are read from the head (and, for larger
// files, the tail) of a file to form its content signature. A bounded
// sample keeps the read cheap on multi-gigabyte media — this never
// checksums the whole file.
const csigSample = 64 << 10 // 64 KiB

// ContentSignature returns a bounded content fingerprint for the file at
// abs: sha256 over the file size plus its first csigSample bytes and,
// when the file is larger than csigSample, its last csigSample bytes
// (the whole file is hashed when it is smaller). It never reads more
// than ~128 KiB regardless of file size.
//
// The signature lets a rescan recognize a file that moved to a new path
// (identical bytes, so identical signature) and preserve its record id,
// rather than treating the move as an unrelated delete + add. The exact
// file size is folded in so differently sized files can never collide.
func ContentSignature(abs string) (string, error) {
	f, err := os.Open(abs)
	if err != nil {
		return "", err
	}
	defer f.Close()

	info, err := f.Stat()
	if err != nil {
		return "", err
	}
	size := info.Size()

	h := sha256.New()
	var sizeBuf [8]byte
	binary.LittleEndian.PutUint64(sizeBuf[:], uint64(size))
	h.Write(sizeBuf[:])

	buf := make([]byte, csigSample)
	// Head region (or the whole file when it is smaller than the sample).
	if err := hashRegion(h, f, 0, buf); err != nil {
		return "", err
	}
	// Tail region — only when it does not overlap the head.
	if size > csigSample {
		if err := hashRegion(h, f, size-csigSample, buf); err != nil {
			return "", err
		}
	}

	return hex.EncodeToString(h.Sum(nil)[:16]), nil
}

// hashRegion reads up to len(buf) bytes at off and folds them into h. A
// short read at end-of-file (io.EOF) is expected, not an error.
func hashRegion(h hash.Hash, f *os.File, off int64, buf []byte) error {
	n, err := f.ReadAt(buf, off)
	if n > 0 {
		h.Write(buf[:n])
	}
	if err != nil && !errors.Is(err, io.EOF) {
		return err
	}
	return nil
}
