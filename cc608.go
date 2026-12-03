package main

// CEA-608 captions ("closed captions") carried in H.264 video. Each picture
// can carry a few 608 byte pairs in an SEI message (ATSC A/53, "GA94").
// Plex and TVs read them and show them as the channel's captions.
//
// A caption is sent "pop-on": it is written into a hidden page, then
// shown all at once. That takes two parts:
//
//   - load: clear the hidden page, then write its 1 or 2 rows;
//   - show: write the last row (if any) and swap the pages.
//
// Each part fits in one SEI message (at most 31 pairs). The load goes on a
// picture well before the show, so pictures sent out of display order
// (B-frames) cannot swap them.

import "strings"

const (
	ccCols    = 32 // characters per caption row
	ccRows    = 2  // rows per caption
	ccMaxPair = 31 // byte pairs in one SEI message (cc_count is 5 bits)
)

// 608 control codes, channel 1 (before parity).
var (
	ccRCL    = [2]byte{0x14, 0x20} // resume caption loading (pop-on)
	ccENM    = [2]byte{0x14, 0x2e} // erase the hidden page
	ccEDM    = [2]byte{0x14, 0x2c} // erase the shown page
	ccEOC    = [2]byte{0x14, 0x2f} // swap pages: show the loaded caption
	ccRow14  = [2]byte{0x14, 0x40} // start of row 14, white
	ccRow15  = [2]byte{0x14, 0x60} // start of row 15, white
	ccNullPr = [2]byte{0x80, 0x80}
)

// odd sets the parity bit so b has an odd number of 1 bits, as 608 needs.
func odd(b byte) byte {
	b &= 0x7f
	n := 0
	for x := b; x != 0; x >>= 1 {
		n += int(x & 1)
	}
	if n%2 == 0 {
		b |= 0x80
	}
	return b
}

func ccPair(p [2]byte) [2]byte { return [2]byte{odd(p[0]), odd(p[1])} }

// ccText returns the byte pairs for one row of text (two characters per pair).
func ccText(s string) [][2]byte {
	var out [][2]byte
	for i := 0; i < len(s); i += 2 {
		p := [2]byte{s[i], 0}
		if i+1 < len(s) {
			p[1] = s[i+1]
		}
		out = append(out, ccPair(p))
	}
	return out
}

// ccTwice returns a control code twice, as TVs expect (the second copy is
// ignored when the first arrived).
func ccTwice(c [2]byte) [][2]byte { p := ccPair(c); return [][2]byte{p, p} }

// ccLoad is the load part of a caption: clear the hidden page and write the
// first row (and the second, when there is only one in total).
func ccLoad(rows []string) [][2]byte {
	out := append(ccTwice(ccRCL), ccTwice(ccENM)...)
	row := ccRow15
	if len(rows) > 1 {
		row = ccRow14
	}
	out = append(out, ccTwice(row)...)
	return append(out, ccText(rows[0])...)
}

// ccShow is the show part: the second row (if any), then the page swap.
func ccShow(rows []string) [][2]byte {
	var out [][2]byte
	if len(rows) > 1 {
		out = append(ccTwice(ccRow15), ccText(rows[1])...)
	}
	return append(out, ccTwice(ccEOC)...)
}

// ccClear erases the shown caption.
func ccClear() [][2]byte { return ccTwice(ccEDM) }

// ccSafe turns text into characters 608 shows as themselves: letters lose
// their accents, curly quotes become straight, and the few ASCII
// characters 608 uses for other letters ("*", "\", "^", "_", "`", "{",
// "|", "}", "~") are left out.
func ccSafe(s string) string {
	s = strings.NewReplacer("’", "'", "‘", "'", "“", `"`, "”", `"`, "—", "-", "–", "-", "…", "...", "«", `"`, "»", `"`, "œ", "oe", "Œ", "OE", "æ", "ae", "ß", "ss").Replace(s)
	var b strings.Builder
	for _, r := range s {
		if p, ok := unaccent[r]; ok {
			r = p
		}
		switch {
		case r == '\n' || r == '\t':
			b.WriteByte(' ')
		case r < 0x20 || r > 0x7e || strings.ContainsRune("*\\^_`{|}~", r):
		default:
			b.WriteRune(r)
		}
	}
	return strings.Join(strings.Fields(b.String()), " ")
}

// unaccent maps accented letters to their plain forms.
var unaccent = func() map[rune]rune {
	from := []rune("àâäáãåçéèêëíìîïñóòôöõúùûüýÿÀÂÄÁÃÅÇÉÈÊËÍÌÎÏÑÓÒÔÖÕÚÙÛÜÝ")
	to := []rune("aaaaaaceeeeiiiinooooouuuuyyAAAAAACEEEEIIIINOOOOOUUUUY")
	m := map[rune]rune{}
	for i, r := range from {
		m[r] = to[i]
	}
	return m
}()

// ccWrap splits text into rows of at most ccCols characters, breaking at
// spaces (a word longer than a row is cut).
func ccWrap(s string) []string {
	var rows []string
	cur := ""
	for _, w := range strings.Fields(s) {
		for len(w) > ccCols {
			if cur != "" {
				rows, cur = append(rows, cur), ""
			}
			rows, w = append(rows, w[:ccCols]), w[ccCols:]
		}
		switch {
		case cur == "":
			cur = w
		case len(cur)+1+len(w) <= ccCols:
			cur += " " + w
		default:
			rows, cur = append(rows, cur), w
		}
	}
	if cur != "" {
		rows = append(rows, cur)
	}
	return rows
}

// ccSEI builds an H.264 SEI NAL unit (with its 4-byte start code) carrying
// up to ccMaxPair field-1 byte pairs.
func ccSEI(pairs [][2]byte) []byte {
	if len(pairs) > ccMaxPair {
		pairs = pairs[:ccMaxPair]
	}
	cc := []byte{0xb5, 0x00, 0x31, 'G', 'A', '9', '4', 0x03, 0x40 | byte(len(pairs)), 0xff}
	for _, p := range pairs {
		cc = append(cc, 0xfc, p[0], p[1]) // field 1, valid, 608
	}
	cc = append(cc, 0xff)
	payload := append([]byte{4, byte(len(cc))}, cc...) // type 4: registered user data
	payload = append(payload, 0x80)                    // end of the SEI
	return append([]byte{0, 0, 0, 1, 0x06}, emulationPrevent(payload)...)
}

// emulationPrevent inserts 0x03 where the data would look like a start code.
func emulationPrevent(b []byte) []byte {
	out := make([]byte, 0, len(b)+4)
	zeros := 0
	for _, x := range b {
		if zeros >= 2 && x <= 3 {
			out = append(out, 3)
			zeros = 0
		}
		out = append(out, x)
		if x == 0 {
			zeros++
		} else {
			zeros = 0
		}
	}
	return out
}

// insertSEI puts sei before the first picture slice of an H.264 access
// unit (Annex B). It reports false when the unit has no slice.
func insertSEI(au, sei []byte) ([]byte, bool) {
	for i := 0; i+3 < len(au); i++ {
		if au[i] != 0 || au[i+1] != 0 || au[i+2] != 1 {
			continue
		}
		if t := au[i+3] & 0x1f; t == 1 || t == 5 {
			at := i
			if at > 0 && au[at-1] == 0 {
				at-- // 4-byte start code
			}
			out := make([]byte, 0, len(au)+len(sei))
			out = append(append(append(out, au[:at]...), sei...), au[at:]...)
			return out, true
		}
	}
	return au, false
}

// stripCC removes the caption data (ATSC A/53 "GA94" cc_data) already in
// an H.264 access unit, so the source's own captions do not mix with the
// translation. Other SEI messages stay. It reports whether au changed.
func stripCC(au []byte) ([]byte, bool) {
	type nal struct{ start, end int } // start: first byte after the start code
	var nals []nal
	for i := 0; i+2 < len(au); i++ {
		if au[i] == 0 && au[i+1] == 0 && au[i+2] == 1 {
			if n := len(nals); n > 0 {
				end := i
				for end > nals[n-1].start && au[end-1] == 0 {
					end-- // zeros before a start code belong to it
				}
				nals[n-1].end = end
			}
			nals = append(nals, nal{start: i + 3})
			i += 2
		}
	}
	if len(nals) == 0 {
		return au, false
	}
	nals[len(nals)-1].end = len(au)
	var out []byte
	changed, copied := false, 0
	for _, n := range nals {
		if n.start >= n.end || au[n.start]&0x1f != 6 {
			continue
		}
		kept, dropped := seiWithoutCC(unescape(au[n.start+1 : n.end]))
		if !dropped {
			continue
		}
		changed = true
		from := n.start - 3
		if from > 0 && au[from-1] == 0 {
			from--
		}
		out = append(out, au[copied:from]...)
		if kept != nil {
			out = append(out, 0, 0, 0, 1, au[n.start])
			out = append(out, emulationPrevent(kept)...)
		}
		copied = n.end
	}
	if !changed {
		return au, false
	}
	return append(out, au[copied:]...), true
}

// seiWithoutCC returns the SEI payload (no NAL header, no emulation bytes)
// without its caption messages, and whether any were dropped. kept is nil
// when no message is left.
func seiWithoutCC(b []byte) (kept []byte, dropped bool) {
	var msgs []byte
	i := 0
	for i < len(b) && !(b[i] == 0x80 && i == len(b)-1) {
		start := i
		typ, size := 0, 0
		for i < len(b) && b[i] == 0xff {
			typ += 255
			i++
		}
		if i >= len(b) {
			return nil, false
		}
		typ += int(b[i])
		i++
		for i < len(b) && b[i] == 0xff {
			size += 255
			i++
		}
		if i >= len(b) {
			return nil, false
		}
		size += int(b[i])
		i++
		if i+size > len(b) {
			return nil, false // not parsable: leave the NAL as it is
		}
		p := b[i : i+size]
		i += size
		if typ == 4 && len(p) >= 8 && p[0] == 0xb5 && p[1] == 0 && p[2] == 0x31 && string(p[3:7]) == "GA94" && p[7] == 3 {
			dropped = true
			continue
		}
		msgs = append(msgs, b[start:i]...)
	}
	if !dropped || len(msgs) == 0 {
		return nil, dropped
	}
	return append(msgs, 0x80), true
}

// unescape removes emulation prevention bytes (00 00 03 -> 00 00).
func unescape(b []byte) []byte {
	out := make([]byte, 0, len(b))
	zeros := 0
	for _, x := range b {
		if zeros >= 2 && x == 3 {
			zeros = 0
			continue
		}
		out = append(out, x)
		if x == 0 {
			zeros++
		} else {
			zeros = 0
		}
	}
	return out
}
