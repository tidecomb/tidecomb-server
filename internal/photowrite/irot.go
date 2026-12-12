package photowrite

// exiftool sets every irot box in a HEIC to one value, and the boxes need not
// agree: an iPhone photo taken in portrait has one at 270 degrees
// counter-clockwise, shared by the picture, its thumbnail and its auxiliary
// images, and one at 0 on the HDR "tmap" item. Each box is therefore found
// here and turned on its own, by overwriting its one byte of data.

import (
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"os"
)

// irotOffsets is where the data byte of every irot box in the HEIF file r is:
// meta, then iprp, then ipco, which holds the properties items point to.
func irotOffsets(r io.ReaderAt, size int64) ([]int64, error) {
	spans := [][2]int64{{0, size}}
	for _, name := range []string{"meta", "iprp", "ipco", "irot"} {
		var found [][2]int64
		for _, span := range spans {
			err := eachBox(r, span[0], span[1], func(kind string, start, end int64) {
				if kind != name {
					return
				}
				// meta is a full box: version and flags come before its children.
				if kind == "meta" {
					start += 4
				}
				found = append(found, [2]int64{start, end})
			})
			if err != nil {
				return nil, err
			}
		}
		spans = found
	}
	var offsets []int64
	for _, span := range spans {
		if span[1]-span[0] != 1 {
			return nil, errors.New("unexpected size of an irot box")
		}
		offsets = append(offsets, span[0])
	}
	return offsets, nil
}

// eachBox calls fn with the type and data range of each box in [at, end).
func eachBox(r io.ReaderAt, at, end int64, fn func(kind string, start, end int64)) error {
	var h [16]byte
	for at+8 <= end {
		if _, err := r.ReadAt(h[:8], at); err != nil {
			return err
		}
		n, header := int64(binary.BigEndian.Uint32(h[:4])), int64(8)
		switch n {
		case 0: // to the end of the enclosing box
			n = end - at
		case 1: // a 64-bit size follows the type
			if _, err := r.ReadAt(h[8:], at+8); err != nil {
				return err
			}
			n, header = int64(binary.BigEndian.Uint64(h[8:])), 16
		}
		if n < header || n > end-at {
			return fmt.Errorf("bad box size at offset %d", at)
		}
		fn(string(h[4:8]), at+header, at+n)
		at += n
	}
	return nil
}

// turnIrotBoxes turns every irot box of the HEIC at path degrees clockwise.
// The file keeps its size, so nothing else in it moves.
func turnIrotBoxes(path string, degrees int) (err error) {
	f, err := os.OpenFile(path, os.O_RDWR, 0)
	if err != nil {
		return err
	}
	defer func() { err = errors.Join(err, f.Close()) }()
	st, err := f.Stat()
	if err != nil {
		return err
	}
	offsets, err := irotOffsets(f, st.Size())
	if err != nil {
		return err
	}
	if len(offsets) == 0 {
		return errors.New("no irot box found")
	}
	var b [1]byte
	for _, at := range offsets {
		if _, err := f.ReadAt(b[:], at); err != nil {
			return err
		}
		b[0] = byte(turnIrot(int(b[0]&3), degrees))
		if _, err := f.WriteAt(b[:], at); err != nil {
			return err
		}
	}
	return f.Sync()
}

// checkWritable opens path for writing, without changing it.
func checkWritable(path string) error {
	f, err := os.OpenFile(path, os.O_RDWR, 0)
	if err != nil {
		return err
	}
	return f.Close()
}
