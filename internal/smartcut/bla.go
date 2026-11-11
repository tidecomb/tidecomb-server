package smartcut

import (
	"errors"
	"fmt"
	"os"
)

// HEVC NAL unit types this file cares about (H.265 table 7-1).
const (
	nalBLAWLP  = 16 // broken link access, may have leading pictures
	nalIDRNLP  = 20
	nalCRA     = 21
	nalMaxIRAP = 23
	tsPacket   = 188
)

// markBrokenLink turns the first picture of an MPEG-TS HEVC segment from a
// CRA keyframe into a BLA one, in place.
//
// Why: the copied middle's first keyframe follows a re-encoded head, so to
// a decoder it is a CRA in the middle of a stream. That keyframe may not
// change the stream's parameter sets (SPS/PPS) or begin new picture-order
// numbering, but a source encoded by anything other than our own x265 has
// different ones. ffmpeg then discards the keyframe and everything that
// references it ("Skipping invalid undecodable NALU: 21" on real iPhone
// footage). BLA — "broken link access" — is the HEVC type made for exactly
// this: a spliced-in keyframe that starts a new coded sequence. It only
// changes 6 bits in each of that picture's slice headers; nothing that
// depends on the keyframe changes. Its leading pictures, which a BLA
// requires the decoder to discard, are already gone (middleFilter).
//
// An IDR first picture already starts a new sequence and is left alone.
// Only the first picture's slices are touched: in an ffmpeg-muxed TS that
// is the first video PES packet, one access unit.
func markBrokenLink(path string) error {
	f, err := os.OpenFile(path, os.O_RDWR, 0)
	if err != nil {
		return err
	}
	defer f.Close()

	// Gather the first video PES packet's payload, remembering where in the
	// file each byte lives: a NAL header can straddle two TS packets.
	var payload []byte
	var offsets []int64
	var pid = -1
	buf := make([]byte, tsPacket)
	for pos := int64(0); ; pos += tsPacket {
		if _, err := f.ReadAt(buf, pos); err != nil {
			break
		}
		if buf[0] != 0x47 {
			return fmt.Errorf("smartcut: %s: not an MPEG-TS packet at byte %d", path, pos)
		}
		pusi := buf[1]&0x40 != 0
		p := int(buf[1]&0x1f)<<8 | int(buf[2])
		afc := buf[3] >> 4 & 3
		start := 4
		if afc&2 != 0 {
			start += 1 + int(buf[4])
		}
		if afc&1 == 0 || start >= tsPacket {
			continue
		}
		data := buf[start:]
		if pid < 0 {
			// The first PES packet carrying a video stream id (0xE0-0xEF).
			if !pusi || len(data) < 9 || data[0] != 0 || data[1] != 0 || data[2] != 1 || data[3]&0xf0 != 0xe0 {
				continue
			}
			pid = p
		} else if p != pid {
			continue
		} else if pusi {
			break // the second access unit begins
		}
		for i := range data {
			payload = append(payload, data[i])
			offsets = append(offsets, pos+int64(start+i))
		}
	}
	if pid < 0 || len(payload) < 9 {
		return fmt.Errorf("smartcut: %s: no video PES packet found", path)
	}
	es := 9 + int(payload[8]) // skip the PES header

	patched := 0
	for i := es; i+3 < len(payload); i++ {
		if payload[i] != 0 || payload[i+1] != 0 || payload[i+2] != 1 {
			continue
		}
		h := i + 3
		typ := int(payload[h]>>1) & 0x3f
		switch {
		case typ == nalCRA:
			b := payload[h]&0x81 | nalBLAWLP<<1
			if _, err := f.WriteAt([]byte{b}, offsets[h]); err != nil {
				return err
			}
			patched++
		case typ <= nalIDRNLP && typ >= nalBLAWLP, typ < nalBLAWLP && patched == 0:
			// Already a sequence start (BLA/IDR), or not a keyframe at all.
			if typ < nalBLAWLP {
				return fmt.Errorf("smartcut: %s: copied middle does not start on a keyframe (NAL type %d)", path, typ)
			}
			return nil
		}
		i = h
	}
	if patched == 0 {
		return errors.New("smartcut: copied middle's first picture has no keyframe slice")
	}
	return nil
}
