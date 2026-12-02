package main

// The splicer joins the ffmpeg runs of one Plex session into one continuous
// MPEG-TS stream. Without it, every reconnect starts a new ffmpeg whose
// output restarts its timestamps and packet counters, and an IPTV server
// usually resends the last seconds Plex already played. Plex then shows a
// loop, choppy video and an echo. The splicer:
//
//   - keeps time moving forward: PTS, DTS and PCR of each run are shifted to
//     continue right after the last frame already sent;
//   - drops repeated video and audio when the same source sends again what
//     it sent before the reconnect (ffmpeg runs with -copyts, so the source
//     timestamps are kept and the overlap can be found);
//   - starts a new source (another subscription, or the offline image) at a
//     keyframe, so the picture starts clean;
//   - keeps continuity counters continuous per PID.

import (
	"fmt"
	"io"
	"log"
	"sync/atomic"
)

const (
	tsPacket   = 188
	tsSync     = 0x47
	ptsWrap    = int64(1) << 33
	frameTicks = 3003       // one frame at 29.97 fps, in 90 kHz ticks
	resetGap   = 60 * 90000 // a same-source jump larger than this is a new timeline
	noKeyWait  = 3 * 90000  // start without a keyframe after this much video
	noVideoAt  = 5 * 90000  // start audio-only after this much audio with no video
	unsetTS    = int64(-1)
	maxBuffer  = 64 * tsPacket
	pidNull    = 0x1fff
	slateKey   = "slate" // newRun key for the offline and VPN images
)

// ptsDiff returns a-b on the 33-bit clock, in [-2^32, 2^32).
func ptsDiff(a, b int64) int64 {
	d := (a - b) % ptsWrap
	if d < 0 {
		d += ptsWrap
	}
	if d >= ptsWrap/2 {
		d -= ptsWrap
	}
	return d
}

func ptsAdd(a, d int64) int64 {
	v := (a + d) % ptsWrap
	if v < 0 {
		v += ptsWrap
	}
	return v
}

type splicer struct {
	w   io.Writer
	tag string

	buf []byte

	cc        map[int]byte  // next continuity counter per PID
	lastSrc   map[int]int64 // last source DTS sent per PID, for the current key
	lastOutP  map[int]int64 // last output DTS sent per PID
	step      map[int]int64 // DTS distance between the last two PES sent per PID (one PES may hold several audio frames)
	lastOut   int64         // highest output PTS sent
	lastOutD  int64         // highest output DTS sent
	sentAny   bool
	prevKey   string
	prevOff   int64
	prevValid bool

	// per run
	key      string
	same     bool
	offset   int64
	started  bool
	esPID    map[int]bool // PIDs seen carrying PES in this run
	joined   map[int]bool // PIDs whose first PES of this run was sent
	dropping map[int]bool // the current PES on this PID is dropped
	firstV   int64        // first video PTS seen in this run, to time the waits
	firstA   int64
	dropped  int64 // ticks of repeated video dropped
	logged   bool

	videoOut atomic.Bool // this run has sent its first media (read by runLive's watchdog)
}

func newSplicer(w io.Writer, tag string) *splicer {
	return &splicer{w: w, tag: tag, cc: map[int]byte{}, lastSrc: map[int]int64{}, lastOutP: map[int]int64{}, step: map[int]int64{}, lastOut: unsetTS, lastOutD: unsetTS}
}

// newRun starts a new ffmpeg run from the source named key.
func (s *splicer) newRun(key string) {
	s.buf = s.buf[:0]
	s.same = s.prevValid && key == s.prevKey
	if !s.same {
		clear(s.lastSrc)
	}
	s.key = key
	s.started = false
	s.esPID = map[int]bool{}
	s.joined = map[int]bool{}
	s.dropping = map[int]bool{}
	s.firstV, s.firstA = unsetTS, unsetTS
	s.dropped = 0
	s.logged = false
	s.videoOut.Store(false)
}

func (s *splicer) Write(p []byte) (int, error) {
	s.buf = append(s.buf, p...)
	var out []byte
	for len(s.buf) >= tsPacket {
		if s.buf[0] != tsSync { // resync
			i := 1
			for i < len(s.buf) && s.buf[i] != tsSync {
				i++
			}
			s.buf = s.buf[i:]
			continue
		}
		pkt := make([]byte, tsPacket)
		copy(pkt, s.buf[:tsPacket])
		s.buf = s.buf[tsPacket:]
		if s.handle(pkt) {
			out = append(out, pkt...)
		}
	}
	if len(s.buf) > maxBuffer {
		s.buf = s.buf[:0]
	}
	if len(out) > 0 {
		if _, err := s.w.Write(out); err != nil {
			return 0, err
		}
	}
	return len(p), nil
}

// pes is what the splicer needs from a PES header.
type pes struct {
	video, audio bool
	pts, dts     int64
	key          bool // random access indicator on the packet
}

// handle decides whether pkt is sent and rewrites it in place.
func (s *splicer) handle(pkt []byte) bool {
	pid := int(pkt[1]&0x1f)<<8 | int(pkt[2])
	if pid == pidNull {
		return false
	}
	pusi := pkt[1]&0x40 != 0
	afc := pkt[3] >> 4 & 3
	hasAF, hasPayload := afc&2 != 0, afc&1 != 0
	payload := 4
	afLen := 0
	if hasAF {
		afLen = int(pkt[4])
		payload = 5 + afLen
	}
	if payload > tsPacket {
		return false
	}

	isPES := false
	var h pes
	if pusi && hasPayload && payload+9 <= tsPacket && pkt[payload] == 0 && pkt[payload+1] == 0 && pkt[payload+2] == 1 {
		isPES = true
		s.esPID[pid] = true
		sid := pkt[payload+3]
		h.video = sid >= 0xe0 && sid <= 0xef
		h.audio = sid >= 0xc0 && sid <= 0xdf || sid == 0xbd
		h.pts, h.dts = unsetTS, unsetTS
		flags := pkt[payload+7] >> 6
		if flags&2 != 0 && payload+14 <= tsPacket {
			h.pts = readTS(pkt[payload+9:])
			h.dts = h.pts
			if flags&1 != 0 && payload+19 <= tsPacket {
				h.dts = readTS(pkt[payload+14:])
			}
		}
		h.key = hasAF && afLen > 0 && pkt[5]&0x40 != 0
	}

	switch {
	case isPES:
		keep := s.decide(pid, h)
		// Decode time (DTS) only moves forward in a stream. Display time (PTS)
		// does not: B-frames are shown before the frame decoded ahead of them.
		if keep && h.dts != unsetTS {
			if last, ok := s.lastOutP[pid]; ok {
				min := int64(1)
				if !s.joined[pid] && s.step[pid] > min {
					min = s.step[pid] // at a join, the last PES still plays for one step
				}
				if ptsDiff(ptsAdd(h.dts, s.offset), last) < min {
					keep = false
				}
			}
		}
		s.dropping[pid] = !keep
		if !keep {
			return false
		}
		if h.pts != unsetTS {
			s.lastSrc[pid] = h.dts
			out := ptsAdd(h.pts, s.offset)
			outD := ptsAdd(h.dts, s.offset)
			if last, ok := s.lastOutP[pid]; ok && s.joined[pid] {
				s.step[pid] = ptsDiff(outD, last)
			}
			s.lastOutP[pid] = outD
			s.joined[pid] = true
			writeTS(pkt[payload+9:], out, pkt[payload+9]>>4)
			if s.lastOut == unsetTS || ptsDiff(out, s.lastOut) > 0 {
				s.lastOut = out
			}
			od := out
			if pkt[payload+7]>>6&1 != 0 {
				od = ptsAdd(h.dts, s.offset)
				writeTS(pkt[payload+14:], od, pkt[payload+14]>>4)
			}
			if s.lastOutD == unsetTS || ptsDiff(od, s.lastOutD) > 0 {
				s.lastOutD = od
			}
		}
	case s.esPID[pid]: // continuation of a PES
		if s.dropping[pid] || !s.started {
			return false
		}
	case hasPayload: // tables (PAT, PMT, SDT): always sent
	default: // adaptation field only (PCR)
		if !s.started {
			return false
		}
	}

	if hasAF && afLen >= 7 && pkt[5]&0x10 != 0 { // PCR
		if !s.started {
			return false
		}
		base := int64(pkt[6])<<25 | int64(pkt[7])<<17 | int64(pkt[8])<<9 | int64(pkt[9])<<1 | int64(pkt[10]>>7)
		base = ptsAdd(base, s.offset)
		pkt[6], pkt[7], pkt[8], pkt[9] = byte(base>>25), byte(base>>17), byte(base>>9), byte(base>>1)
		pkt[10] = pkt[10]&0x7f | byte(base&1)<<7
	}

	cc, ok := s.cc[pid]
	if hasPayload {
		pkt[3] = pkt[3]&0xf0 | cc
		s.cc[pid] = (cc + 1) & 0xf
	} else if ok {
		pkt[3] = pkt[3]&0xf0 | (cc-1)&0xf
	}
	s.sentAny = true
	return true
}

// decide reports whether a PES is sent, and starts the run's timeline at the
// first PES that is.
func (s *splicer) decide(pid int, h pes) bool {
	if h.pts == unsetTS {
		return s.started
	}
	if h.video && s.firstV == unsetTS {
		s.firstV = h.dts
	}
	if h.audio && s.firstA == unsetTS {
		s.firstA = h.dts
	}
	if s.started {
		if s.same {
			return s.afterLast(pid, h.dts)
		}
		return true
	}

	if s.same {
		last, ok := s.lastSrc[pid]
		d := int64(0)
		if ok {
			d = ptsDiff(h.dts, last)
		}
		switch {
		case ok && (d < -resetGap || d > resetGap):
			s.same = false // the source started a new timeline
			clear(s.lastSrc)
		case ok && d <= 0:
			if h.video {
				s.dropped = -d
			}
			return false // already sent before the reconnect
		case !ok && !h.video:
			return false // wait for video to decide
		default:
			s.start(h, s.prevOff, "joined the same feed")
			return true
		}
	}

	// A new source: start at a video keyframe.
	switch {
	case h.video && (h.key || ptsDiff(h.dts, s.firstV) >= noKeyWait):
		s.start(h, s.newOffset(pid, h), "new feed, started at a keyframe")
		return true
	case h.audio && s.firstV == unsetTS && ptsDiff(h.dts, s.firstA) >= noVideoAt:
		s.start(h, s.newOffset(pid, h), "new feed with no video, started with sound")
		return true
	}
	return false
}

func (s *splicer) afterLast(pid int, dts int64) bool {
	last, ok := s.lastSrc[pid]
	return !ok || ptsDiff(dts, last) > 0
}

// newOffset maps h (on pid) to one frame after the last output frame.
func (s *splicer) newOffset(pid int, h pes) int64 {
	if !s.sentAny || s.lastOut == unsetTS {
		return 0 // the first run keeps its own timestamps
	}
	frame := int64(frameTicks)
	if st := s.step[pid]; st > 0 && st < 90000 {
		frame = st // this stream's own frame length
	}
	off := ptsDiff(ptsAdd(s.lastOut, frame), h.pts)
	if s.lastOutD != unsetTS && h.dts != unsetTS {
		if o := ptsDiff(ptsAdd(s.lastOutD, frame), h.dts); o > off {
			off = o
		}
	}
	return off
}

func (s *splicer) start(h pes, offset int64, how string) {
	s.started, s.offset = true, offset
	s.videoOut.Store(true)
	s.prevKey, s.prevOff, s.prevValid = s.key, offset, true
	if s.lastOut != unsetTS && !s.logged { // not for the first run of a session
		msg := how
		if s.dropped > 0 {
			msg = fmt.Sprintf("%s, dropped %.1fs of repeated video", how, float64(s.dropped)/90000)
		}
		log.Printf("%s: %s", s.tag, msg)
	}
	s.logged = true
}

// readTS reads a 33-bit PTS or DTS from its 5-byte PES encoding.
func readTS(b []byte) int64 {
	return int64(b[0]>>1&7)<<30 | int64(b[1])<<22 | int64(b[2]>>1)<<15 | int64(b[3])<<7 | int64(b[4]>>1)
}

// writeTS writes v in the 5-byte PES encoding, keeping the 4-bit prefix.
func writeTS(b []byte, v int64, prefix byte) {
	b[0] = prefix<<4 | byte(v>>29)&0xe | 1
	b[1] = byte(v >> 22)
	b[2] = byte(v>>14)&0xfe | 1
	b[3] = byte(v >> 7)
	b[4] = byte(v<<1) | 1
}

// sessionOut returns where a session's ffmpeg runs write: a splicer when
// splicing is on, else w itself. run is called before each ffmpeg run with
// the source key, and returns the extra ffmpeg options it needs.
func sessionOut(on bool, w io.Writer, tag string) (io.Writer, func(key string) []string) {
	if !on {
		return w, func(string) []string { return nil }
	}
	sp := newSplicer(w, tag)
	return sp, func(key string) []string {
		sp.newRun(key)
		if key == slateKey {
			return nil
		}
		return []string{"-copyts"} // keep source timestamps, so repeats can be found
	}
}
