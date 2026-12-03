package main

// The start picture of a translated channel is made in the source's picture
// size and frame rate. Plex converts the stream for most apps, and a change
// of size or rate in the middle makes it restart its converter, which shows
// as a pause of several seconds when the feed begins.

import (
	"fmt"
	"sort"
)

// videoFormat is a picture size and frame rate (as ffmpeg writes it).
type videoFormat struct {
	width, height int
	rate          string
}

var defaultFormat = videoFormat{1920, 1080, "30"}

func (f videoFormat) String() string { return fmt.Sprintf("%dx%d@%s", f.width, f.height, f.rate) }

// rateFromPTS finds the frame rate from picture times (90 kHz). The times
// come in decode order, so they are sorted first.
func rateFromPTS(pts []int64) (string, bool) {
	if len(pts) < 6 {
		return "", false
	}
	s := append([]int64(nil), pts...)
	sort.Slice(s, func(a, b int) bool { return s[a] < s[b] })
	var d []int64
	for i := 1; i < len(s); i++ {
		if x := s[i] - s[i-1]; x > 0 && x < 90000 {
			d = append(d, x)
		}
	}
	if len(d) < 4 {
		return "", false
	}
	sort.Slice(d, func(a, b int) bool { return d[a] < d[b] })
	step := d[len(d)/2]
	for _, r := range []struct {
		step int64
		rate string
	}{{3754, "24000/1001"}, {3750, "24"}, {3600, "25"}, {3003, "30000/1001"}, {3000, "30"}, {1800, "50"}, {1502, "60000/1001"}, {1501, "60000/1001"}, {1500, "60"}} {
		if step >= r.step-1 && step <= r.step+1 {
			return r.rate, true
		}
	}
	return "", false
}

// findSPS returns the size from the first H.264 SPS in an Annex B payload.
func findSPS(es []byte) (w, h int, ok bool) {
	for i := 0; i+3 < len(es); i++ {
		if es[i] == 0 && es[i+1] == 0 && es[i+2] == 1 && es[i+3]&0x1f == 7 {
			end := len(es)
			for j := i + 4; j+2 < len(es); j++ {
				if es[j] == 0 && es[j+1] == 0 && (es[j+2] == 1 || es[j+2] == 0) {
					end = j
					break
				}
			}
			return parseSPS(unescape(es[i+4 : end]))
		}
	}
	return 0, 0, false
}

type bitReader struct {
	b   []byte
	pos int
	bad bool
}

func (r *bitReader) bit() uint {
	if r.pos >= len(r.b)*8 {
		r.bad = true
		return 0
	}
	v := r.b[r.pos/8] >> (7 - uint(r.pos%8)) & 1
	r.pos++
	return uint(v)
}

func (r *bitReader) bits(n int) uint {
	var v uint
	for i := 0; i < n; i++ {
		v = v<<1 | r.bit()
	}
	return v
}

func (r *bitReader) ue() uint {
	z := 0
	for r.bit() == 0 {
		if z++; z > 31 || r.bad {
			r.bad = true
			return 0
		}
	}
	return 1<<z - 1 + r.bits(z)
}

func (r *bitReader) se() int {
	v := r.ue()
	if v&1 == 1 {
		return int(v+1) / 2
	}
	return -int(v / 2)
}

// parseSPS reads the picture size from an SPS (without its NAL header byte
// and emulation bytes), as in H.264 section 7.3.2.1.1.
func parseSPS(b []byte) (w, h int, ok bool) {
	r := &bitReader{b: b}
	profile := r.bits(8)
	r.bits(16) // constraint flags, level
	r.ue()     // sps id
	chroma := uint(1)
	switch profile {
	case 100, 110, 122, 244, 44, 83, 86, 118, 128, 138, 139, 134, 135:
		if chroma = r.ue(); chroma == 3 {
			r.bit()
		}
		r.ue() // bit depth luma
		r.ue() // bit depth chroma
		r.bit()
		if r.bit() == 1 { // scaling matrices
			n := 8
			if chroma == 3 {
				n = 12
			}
			for i := 0; i < n; i++ {
				if r.bit() == 1 {
					size := 16
					if i >= 6 {
						size = 64
					}
					last, next := 8, 8
					for j := 0; j < size && next != 0; j++ {
						next = (last + r.se() + 256) % 256
						if next != 0 {
							last = next
						}
					}
				}
			}
		}
	}
	r.ue() // log2 max frame num
	switch r.ue() {
	case 0:
		r.ue()
	case 1:
		r.bit()
		r.se()
		r.se()
		for n := r.ue(); n > 0 && !r.bad; n-- {
			r.se()
		}
	}
	r.ue()  // max ref frames
	r.bit() // gaps allowed
	wmb, hmap := int(r.ue())+1, int(r.ue())+1
	frameOnly := int(r.bit())
	if frameOnly == 0 {
		r.bit()
	}
	r.bit() // direct 8x8
	w, h = wmb*16, (2-frameOnly)*hmap*16
	if r.bit() == 1 { // cropping
		cx, cy := 1, 2-frameOnly
		if chroma == 1 || chroma == 2 {
			cx = 2
		}
		if chroma == 1 {
			cy *= 2
		}
		l, rt, t, bt := int(r.ue()), int(r.ue()), int(r.ue()), int(r.ue())
		w -= cx * (l + rt)
		h -= cy * (t + bt)
	}
	if r.bad || w <= 0 || h <= 0 || w > 8192 || h > 8192 {
		return 0, 0, false
	}
	return w, h, true
}

// pesPayload joins the payloads of a PES's TS packets and drops the PES
// header, giving the elementary stream bytes.
func pesPayload(pkts []byte) []byte {
	var pes []byte
	for i := 0; i+tsPacket <= len(pkts); i += tsPacket {
		if off := payloadAt(pkts[i : i+tsPacket]); off > 0 {
			pes = append(pes, pkts[i+off:i+tsPacket]...)
		}
	}
	if len(pes) < 9 || pes[0] != 0 || pes[1] != 0 || pes[2] != 1 || 9+int(pes[8]) > len(pes) {
		return nil
	}
	return pes[9+int(pes[8]):]
}

// learnFormat notes the size and picture time of a video PES. t.mu is held.
func (t *translator) learnFormat(pkts []byte, pts int64) {
	if t.fmtW == 0 {
		if w, h, ok := findSPS(pesPayload(pkts)); ok {
			t.fmtW, t.fmtH = w, h
		}
	}
	if pts != unsetTS && len(t.fmtPTS) < 16 {
		t.fmtPTS = append(t.fmtPTS, pts)
	}
}

// videoFormat returns the source's size and frame rate, once known.
func (t *translator) videoFormat() (videoFormat, bool) {
	t.mu.Lock()
	defer t.mu.Unlock()
	rate, ok := rateFromPTS(t.fmtPTS)
	if t.fmtW == 0 || !ok {
		return videoFormat{}, false
	}
	return videoFormat{t.fmtW, t.fmtH, rate}, true
}
