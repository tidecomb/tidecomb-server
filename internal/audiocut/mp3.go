package audiocut

import (
	"bufio"
	"bytes"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"math"
	"os"

	"github.com/tidecomb/tidecomb-server/internal/fsattr"
)

// This file cuts MPEG audio layer III (mp3) itself, frame by frame, instead of
// asking ffmpeg to. Measured (TC-0249 stage 3, ffmpeg 9.1, synthetic tones):
// an ffmpeg "-c copy" cut of an mp3 decodes the first ~1700 samples wrong (an
// error as large as the signal), because layer III frames borrow bytes from the
// frames before them (the bit reservoir) and a copy that begins mid-stream has
// none, and a negative "-itsoffset" does not help the way it does for AAC: the
// mp3 muxer has no edit list to hide the warm-up in. The only place an mp3 can
// say "skip this many samples" is the encoder-delay field of the Xing/Info
// frame's LAME tag, so the cut has to begin a few frames early and write that
// field, which needs the byte-level control below. Doing it here also keeps the
// source's ID3v2 tag verbatim (cover art, POPM rating and every frame ffmpeg
// would have remapped or dropped).

// decoderDelay is the 528+1 samples every mp3 decoder (ffmpeg's included) adds
// to the encoder delay written in the LAME tag.
const decoderDelay = 529

// polyphase is the memory of the synthesis filterbank: a decoder started from
// nothing is still slightly off for this many samples after the half frame of
// overlap-add it lacks (measured: 0.12 of full scale in the 576 samples after a
// warm-up that ended on time).
const polyphase = 512

// reservoir is the most a frame reads back into earlier frames' data.
const reservoir = 511

// maxDelayField is the largest value the LAME tag's 12-bit delay field holds.
const maxDelayField = 4095

var (
	mp3Bitrates1  = [15]int{0, 32, 40, 48, 56, 64, 80, 96, 112, 128, 160, 192, 224, 256, 320}
	mp3Bitrates2  = [15]int{0, 8, 16, 24, 32, 40, 48, 56, 64, 80, 96, 112, 128, 144, 160}
	mp3SampleRate = [3][3]int{{11025, 12000, 8000}, {0, 0, 0}, {22050, 24000, 16000}} // by version bits 0, 1, 2 (MPEG-1 is in parseMP3Head)
)

// mp3Head is one parsed layer III frame header.
type mp3Head struct {
	size       int  // bytes, header included
	spf        int  // samples per frame: 1152 (MPEG-1) or 576 (MPEG-2, 2.5)
	sampleRate int  // Hz
	protected  bool // a 16-bit CRC follows the header
	mono       bool
	mpeg1      bool
	bitrateIdx int
	srIdx      int
}

func parseMP3Head(h []byte) (mp3Head, bool) {
	if len(h) < 4 || h[0] != 0xFF || h[1]&0xE0 != 0xE0 {
		return mp3Head{}, false
	}
	version := int(h[1]>>3) & 3 // 0 MPEG-2.5, 1 reserved, 2 MPEG-2, 3 MPEG-1
	layer := int(h[1]>>1) & 3   // 1 is layer III
	if version == 1 || layer != 1 {
		return mp3Head{}, false
	}
	brIdx, srIdx := int(h[2]>>4), int(h[2]>>2)&3
	if brIdx == 0 || brIdx == 15 || srIdx == 3 {
		return mp3Head{}, false
	}
	m := mp3Head{protected: h[1]&1 == 0, mono: h[3]>>6 == 3, mpeg1: version == 3, bitrateIdx: brIdx, srIdx: srIdx}
	pad := int(h[2]>>1) & 1
	if m.mpeg1 {
		m.sampleRate = [3]int{44100, 48000, 32000}[srIdx]
		m.spf = 1152
		m.size = 144*mp3Bitrates1[brIdx]*1000/m.sampleRate + pad
	} else {
		m.sampleRate = mp3SampleRate[version][srIdx]
		m.spf = 576
		m.size = 72*mp3Bitrates2[brIdx]*1000/m.sampleRate + pad
	}
	return m, true
}

// sideInfo is the length of the side-information block that follows the header
// (and its optional CRC).
func (m mp3Head) sideInfo() int {
	switch {
	case m.mpeg1 && m.mono:
		return 17
	case m.mpeg1:
		return 32
	case m.mono:
		return 9
	}
	return 17
}

// dataStart is where the frame's side information begins.
func (m mp3Head) dataStart() int {
	if m.protected {
		return 6
	}
	return 4
}

// sizeAt is the frame size for bitrate index idx at this header's sample rate,
// without padding.
func (m mp3Head) sizeAt(idx int) int {
	if m.mpeg1 {
		return 144 * mp3Bitrates1[idx] * 1000 / m.sampleRate
	}
	return 72 * mp3Bitrates2[idx] * 1000 / m.sampleRate
}

type mp3Frame struct {
	off  int64
	size int
	data int // bytes of header, CRC and side information: the main data starts here
}

// mp3Stream is what a scan of one file finds.
type mp3Stream struct {
	id3     int64 // bytes of ID3v2 tag(s) at the start
	v1      bool  // a 128-byte ID3v1 tag ends the file
	frames  []mp3Frame
	first   mp3Head // header of the first audio frame
	rawHead [4]byte
	skip    int    // samples the player discards at the start: the source's own gapless skip
	version string // the encoder string of the source's LAME tag, "" if none
	vbr     bool   // the source's tag was "Xing" (or it has varying bitrates)
}

var errNoMP3 = errors.New("audiocut: no MPEG audio layer III frames found")

// scanMP3 walks the file's frames. Junk between frames is skipped, the way a
// player resyncs; a frame cut short by the end of the file is dropped.
func scanMP3(path string) (*mp3Stream, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	st, err := f.Stat()
	if err != nil {
		return nil, err
	}
	end := st.Size()

	m := &mp3Stream{}
	// ID3v2 tags (there can be more than one), found by their header.
	var hdr [10]byte
	for m.id3+10 <= end {
		if _, err := f.ReadAt(hdr[:], m.id3); err != nil || string(hdr[:3]) != "ID3" {
			break
		}
		n := int64(10 + synchsafe(hdr[6:10]))
		if hdr[5]&0x10 != 0 { // footer
			n += 10
		}
		if m.id3+n > end {
			break
		}
		m.id3 += n
	}
	if end-m.id3 >= 128 {
		var tag [3]byte
		if _, err := f.ReadAt(tag[:], end-128); err == nil && string(tag[:]) == "TAG" {
			m.v1 = true
			end -= 128
		}
	}

	if _, err := f.Seek(m.id3, io.SeekStart); err != nil {
		return nil, err
	}
	br := bufio.NewReaderSize(f, 1<<16)
	pos := m.id3
	var distinctBitrates = map[int]bool{}
	for pos < end {
		b, _ := br.Peek(10)
		h, ok := parseMP3Head(b)
		if ok && (pos+int64(h.size) > end) {
			break // truncated last frame
		}
		if ok {
			// A sync pattern inside junk is not a frame unless a frame follows it
			// (or it is the last one).
			if pos+int64(h.size) < end {
				if nb, err := br.Peek(h.size + 4); err == nil {
					if _, ok2 := parseMP3Head(nb[h.size:]); !ok2 {
						ok = false
					}
				}
			}
		}
		if !ok {
			if _, err := br.Discard(1); err != nil {
				break
			}
			pos++
			continue
		}
		fr := mp3Frame{off: pos, size: h.size, data: h.dataStart() + h.sideInfo()}
		if len(m.frames) == 0 && len(b) >= 4 {
			if m.readInfoFrame(br, h) {
				if _, err := br.Discard(h.size); err != nil {
					break
				}
				pos += int64(h.size)
				continue
			}
			m.first = h
			copy(m.rawHead[:], b[:4])
		}
		distinctBitrates[h.bitrateIdx] = true
		m.frames = append(m.frames, fr)
		if _, err := br.Discard(h.size); err != nil {
			break
		}
		pos += int64(h.size)
	}
	if len(m.frames) == 0 {
		return nil, errNoMP3
	}
	if len(distinctBitrates) > 1 {
		m.vbr = true
	}
	return m, nil
}

// readInfoFrame looks at the first frame (br is positioned on it) for a
// Xing/Info header. It records the source's gapless skip and encoder string, and
// reports whether the frame is a header rather than audio, in which case it is
// not counted.
func (m *mp3Stream) readInfoFrame(br *bufio.Reader, h mp3Head) bool {
	b, _ := br.Peek(h.size)
	at := h.dataStart() + h.sideInfo()
	if len(b) < at+8 {
		return false
	}
	tag := string(b[at : at+4])
	if tag != "Xing" && tag != "Info" {
		return false
	}
	m.vbr = tag == "Xing"
	flags := binary.BigEndian.Uint32(b[at+4:])
	p := at + 8
	frames := uint32(0)
	if flags&1 != 0 {
		if len(b) >= p+4 {
			frames = binary.BigEndian.Uint32(b[p:])
		}
		p += 4
	}
	if flags&2 != 0 {
		p += 4
	}
	if flags&4 != 0 {
		p += 100
	}
	if flags&8 != 0 {
		p += 4
	}
	if len(b) >= p+24 && frames > 0 {
		v := string(bytes.TrimRight(b[p:p+9], "\x00"))
		if len(v) >= 4 {
			switch v[:4] {
			case "LAME", "Lavf", "Lavc":
				m.version = v
				d := int(b[p+21])<<16 | int(b[p+22])<<8 | int(b[p+23])
				m.skip = d>>12 + decoderDelay
			}
		}
	}
	return true
}

func synchsafe(b []byte) int {
	return int(b[0]&0x7F)<<21 | int(b[1]&0x7F)<<14 | int(b[2]&0x7F)<<7 | int(b[3]&0x7F)
}

// samples is how many decoded samples the whole audio holds before the skip.
func (m *mp3Stream) samples() int { return len(m.frames) * m.first.spf }

// mp3Plan is the frames to copy and the gapless fields to write.
type mp3Plan struct {
	first, last    int  // frame indexes, inclusive
	prime          bool // a silent frame carrying the reservoir goes first
	delay, padding int  // the LAME tag's 12-bit fields
}

// plan picks the frames for r. The start is made exact like this. A frame
// reads up to 511 bytes back into the frames before it, so a copy cannot just
// begin at the frame holding the start. Instead it begins one or two frames
// earlier, at e, behind a silent priming frame whose payload is the 511 bytes
// that preceded e in the source: every frame from e on then decodes as it does
// in the source, except e's first granule and the filterbank's memory, which the
// delay field skips along with the priming frame. (A plain copy was measured wrong
// for ~1700 samples; reading the reservoir's depth per frame and starting early
// enough fails on low-bitrate and bursty VBR files, where the warm-up outlasts
// the 12-bit field.)
func (m *mp3Stream) plan(r Range) (mp3Plan, error) {
	sr, spf := m.first.sampleRate, m.first.spf
	sStart := int(math.Round(r.Start*float64(sr))) + m.skip
	sEnd := int(math.Round(r.End*float64(sr))) + m.skip
	total := m.samples()
	if sStart >= total {
		return mp3Plan{}, fmt.Errorf("audiocut: the start is past the end of the audio")
	}
	if sEnd > total {
		sEnd = total
	}
	if sEnd <= sStart {
		return mp3Plan{}, fmt.Errorf("audiocut: nothing between the marks")
	}
	fS := sStart / spf
	p := mp3Plan{last: (sEnd - 1) / spf}
	// Where in the copy's decoded output the audio the start asks for begins.
	var sk int
	if fS == 0 {
		// Nothing before it to lean on, and a decoder starts from nothing here too.
		p.first, sk = 0, sStart
	} else {
		need := spf + spf/2 + polyphase + decoderDelay
		p.prime = true
		p.first = fS - 1
		for p.first > 0 && sStart-spf*p.first+spf < need {
			p.first--
		}
		sk = sStart - spf*p.first + spf
	}
	if sk > decoderDelay {
		p.delay = sk - decoderDelay
	}
	if p.delay > maxDelayField {
		p.delay = maxDelayField
	}
	// The padding field counts the decoder's own delay too (LAME's convention,
	// and what makes ffprobe's duration right): the audible length is the frames'
	// samples less delay and padding.
	n := p.last - p.first + 1
	if p.prime {
		n++
	}
	end := sEnd - spf*p.first
	if p.prime {
		end += spf
	}
	p.padding = n*spf - end + decoderDelay
	if p.padding < 0 {
		p.padding = 0
	}
	if p.padding > maxDelayField {
		p.padding = maxDelayField
	}
	return p, nil
}

// primingFrame is the silent frame: side information of zeros (no data in any
// granule, so it decodes to silence) and a payload ending in the last bytes the
// source held before frame e, which is what e and the frames after it read back
// into.
func (m *mp3Stream) primingFrame(in io.ReaderAt, e int) ([]byte, error) {
	h := m.first
	side := h.sideInfo()
	idx := 14
	for i := 1; i < 15; i++ {
		if h.sizeAt(i) >= 4+side+reservoir {
			idx = i
			break
		}
	}
	size := h.sizeAt(idx)
	buf := make([]byte, size)
	copy(buf, m.rawHead[:])
	buf[1] |= 1
	buf[2] = byte(idx<<4) | m.rawHead[2]&0x0D
	// The reservoir: payloads of the frames before e, last bytes last.
	need := reservoir
	if room := size - 4 - side; need > room {
		need = room
	}
	pos := size
	for i := e - 1; i >= 0 && need > 0; i-- {
		f := m.frames[i]
		n := f.size - f.data
		if n <= 0 {
			continue
		}
		take := n
		if take > need {
			take = need
		}
		if _, err := in.ReadAt(buf[pos-take:pos], f.off+int64(f.size-take)); err != nil {
			return nil, err
		}
		pos -= take
		need -= take
	}
	return buf, nil
}

// infoFrame builds the Xing/Info frame that opens the cut: the frame count, the
// byte count, a seek table and the LAME tag with the gapless delay and padding.
func (m *mp3Stream) infoFrame(p mp3Plan, prime []byte) []byte {
	h := m.first
	at := h.dataStart() + h.sideInfo()
	need := at + 4 + 4 + 4 + 4 + 100 + 4 + 36
	idx := 0
	for i := 1; i < 15; i++ {
		if h.sizeAt(i) >= need {
			idx = i
			break
		}
	}
	if idx == 0 {
		idx = 14
	}
	size := h.sizeAt(idx)
	buf := make([]byte, size)
	copy(buf, m.rawHead[:])
	buf[1] |= 1 // no CRC
	buf[2] = byte(idx<<4) | m.rawHead[2]&0x0D
	// A CRC-less header: side info starts at 4. The header's mode bits (mono or
	// not) are the source's, so the layout matches.
	at = 4 + h.sideInfo()
	tag := "Info"
	if m.vbr {
		tag = "Xing"
	}
	copy(buf[at:], tag)
	binary.BigEndian.PutUint32(buf[at+4:], 0x0F)
	nFrames := p.last - p.first + 1
	var audio int64
	sizes := make([]int, 0, nFrames+1)
	if prime != nil {
		sizes = append(sizes, len(prime))
	}
	for i := p.first; i <= p.last; i++ {
		sizes = append(sizes, m.frames[i].size)
	}
	nFrames = len(sizes)
	for _, n := range sizes {
		audio += int64(n)
	}
	total := audio + int64(size)
	binary.BigEndian.PutUint32(buf[at+8:], uint32(nFrames))
	binary.BigEndian.PutUint32(buf[at+12:], uint32(total))
	// Seek table: for each percent of the duration, where (as 1/256 of the file)
	// the frame at that moment starts.
	toc := buf[at+16 : at+116]
	cum := make([]int64, nFrames+1)
	cum[0] = int64(size)
	for i, n := range sizes {
		cum[i+1] = cum[i] + int64(n)
	}
	for i := range toc {
		v := int(256 * cum[i*nFrames/100] / total)
		if v > 255 {
			v = 255
		}
		toc[i] = byte(v)
	}
	// Quality (4 bytes) stays zero; the LAME tag follows.
	l := buf[at+120:]
	ver := m.version
	if ver == "" {
		ver = "Lavf"
	}
	copy(l[:9], ver)
	d := p.delay<<12 | p.padding
	l[21], l[22], l[23] = byte(d>>16), byte(d>>8), byte(d)
	binary.BigEndian.PutUint32(l[28:], uint32(total))
	return buf
}

// dropTLEN removes the length frame from an ID3v2.3/2.4 tag, since the cut
// makes it wrong and a player that trusts it shows the old duration. The tag
// keeps its size (the gap becomes padding), and one this cannot walk safely
// (unsynchronised, extended header, v2.2) is returned unchanged.
func dropTLEN(tag []byte) []byte {
	if len(tag) < 10 || string(tag[:3]) != "ID3" || (tag[3] != 3 && tag[3] != 4) || tag[5]&0xC0 != 0 {
		return tag
	}
	body := tag[10:]
	if len(body) > synchsafe(tag[6:10]) {
		body = body[:synchsafe(tag[6:10])]
	}
	var kept []byte
	removed := false
	for off := 0; off+10 <= len(body); {
		if body[off] == 0 {
			break
		}
		var n int
		if tag[3] == 4 {
			n = synchsafe(body[off+4 : off+8])
		} else {
			n = int(binary.BigEndian.Uint32(body[off+4:]))
		}
		if off+10+n > len(body) {
			return tag
		}
		if string(body[off:off+4]) == "TLEN" {
			removed = true
		} else {
			kept = append(kept, body[off:off+10+n]...)
		}
		off += 10 + n
	}
	if !removed {
		return tag
	}
	out := make([]byte, len(tag))
	copy(out, tag[:10])
	copy(out[10:], kept)
	return out
}

// writeMP3 cuts src to dst as described in the file comment.
func writeMP3(src, dst string, r Range) error {
	m, err := scanMP3(src)
	if err != nil {
		return err
	}
	p, err := m.plan(r)
	if err != nil {
		return err
	}
	restore, _ := fsattr.PreserveTo(src, dst)

	in, err := os.Open(src)
	if err != nil {
		return err
	}
	defer in.Close()
	out, err := os.OpenFile(dst, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, 0o600)
	if err != nil {
		return err
	}
	w := bufio.NewWriterSize(out, 1<<20)
	fail := func(err error) error {
		out.Close()
		os.Remove(dst)
		return err
	}
	if m.id3 > 0 {
		tag := make([]byte, m.id3)
		if _, err := in.ReadAt(tag, 0); err != nil {
			return fail(err)
		}
		if _, err := w.Write(dropTLEN(tag)); err != nil {
			return fail(err)
		}
	}
	var prime []byte
	if p.prime {
		if prime, err = m.primingFrame(in, p.first); err != nil {
			return fail(err)
		}
	}
	if _, err := w.Write(m.infoFrame(p, prime)); err != nil {
		return fail(err)
	}
	if prime != nil {
		if _, err := w.Write(prime); err != nil {
			return fail(err)
		}
	}
	// Frames, as the fewest contiguous runs.
	for i := p.first; i <= p.last; {
		j := i
		for j < p.last && m.frames[j+1].off == m.frames[j].off+int64(m.frames[j].size) {
			j++
		}
		n := m.frames[j].off + int64(m.frames[j].size) - m.frames[i].off
		if _, err := io.Copy(w, io.NewSectionReader(in, m.frames[i].off, n)); err != nil {
			return fail(err)
		}
		i = j + 1
	}
	if m.v1 {
		var tag [128]byte
		st, _ := in.Stat()
		if _, err := in.ReadAt(tag[:], st.Size()-128); err != nil {
			return fail(err)
		}
		if _, err := w.Write(tag[:]); err != nil {
			return fail(err)
		}
	}
	if err := w.Flush(); err != nil {
		return fail(err)
	}
	if err := out.Close(); err != nil {
		os.Remove(dst)
		return err
	}
	if restore != nil {
		restore()
	}
	return nil
}
