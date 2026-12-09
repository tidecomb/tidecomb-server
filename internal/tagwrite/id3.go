package tagwrite

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
)

// An MP3 with only an ID3v1 tag (the 128 bytes at the end of the file) loses
// sight of it on the first kid3 write. kid3 puts the edit in a new ID3v2 tag
// holding nothing else, and ffprobe, which the scanner reads, ignores ID3v1
// as soon as ID3v2 has one text value: setting a genre or a catalog id made
// the title, year and track number vanish from the record (and from players
// that prefer ID3v2). So a write to such a file first copies ID3v1 into
// ID3v2. ID3v1 itself is left as it was.

// carryID3v1 is the kid3 command that copies tag 1 into tag 2, keeping the
// frames tag 2 already has that tag 1 has no field for (picture, TXXX).
const carryID3v1 = "syncto 2"

// id3v1Fields are the frames ID3v1 can hold, as kid3's JSON names them.
var id3v1Fields = map[string]bool{
	"Title": true, "Artist": true, "Album": true, "Comment": true,
	"Date": true, "Track Number": true, "Genre": true,
}

// NeedsID3v1Carry reports whether path is an MP3 whose descriptive tags are
// in ID3v1 only: its ID3v2 tag is absent or has none of the fields ID3v1
// holds (a picture, a rating or a catalog id may be there). A file with any
// of them in ID3v2 answers false, so nothing there is ever overwritten by
// ID3v1's 30-character values.
func NeedsID3v1Carry(path string) (bool, error) {
	if !strings.EqualFold(filepath.Ext(path), ".mp3") || !hasID3v1(path) {
		return false, nil
	}
	var stdout, stderr bytes.Buffer
	cmd := exec.Command("kid3-cli", "-c", `{"method":"get","params":["all"]}`, path)
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		return false, fmt.Errorf("kid3-cli read failed: %w %s", err, stripBenignWarnings(stderr.String()))
	}
	var out struct {
		Result struct {
			TaggedFile struct {
				Tag2 struct {
					Frames []struct {
						Name  string `json:"name"`
						Value any    `json:"value"`
					} `json:"frames"`
				} `json:"tag2"`
			} `json:"taggedFile"`
		} `json:"result"`
	}
	if err := json.Unmarshal(stdout.Bytes(), &out); err != nil {
		return false, fmt.Errorf("kid3-cli read failed: %w", err)
	}
	for _, f := range out.Result.TaggedFile.Tag2.Frames {
		if id3v1Fields[f.Name] && f.Value != "" {
			return false, nil
		}
	}
	return true, nil
}

// hasID3v1 reports whether the file ends in an ID3v1 tag. An unreadable file
// answers false; the write that follows reports why.
func hasID3v1(path string) bool {
	f, err := os.Open(path)
	if err != nil {
		return false
	}
	defer f.Close()
	if _, err := f.Seek(-128, io.SeekEnd); err != nil {
		return false
	}
	var magic [3]byte
	_, err = io.ReadFull(f, magic[:])
	return err == nil && string(magic[:]) == "TAG"
}

// CarryID3v1 copies an MP3's ID3v1 tag into ID3v2 and changes nothing else,
// through a copy and rename. Every write here does this on its own; a caller
// calls it first when it compares the record before and after its writes,
// because ffprobe reads ID3v1's Latin-1 text as invalid UTF-8 and the carry
// corrects it.
func CarryID3v1(path string) (Route, error) {
	return RouteCopy, writeViaCopyStep(path, func(tmp string) error {
		return runKid3(tmp, []string{"save"}) // runKid3 adds the carry
	})
}
