package main

import (
	"bytes"
	"encoding/json"
	"math/rand"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
)

// tsClip makes an MPEG-TS clip with ffmpeg: H.264 video at 25 fps with a
// keyframe every 2 s and B-frames (as most TV channels have), and AAC sound.
// Its timestamps start at startSec.
func tsClip(t *testing.T, startSec, durSec float64) []byte {
	t.Helper()
	bin, err := exec.LookPath("ffmpeg")
	if err != nil {
		t.Skip("ffmpeg not installed")
	}
	p := filepath.Join(t.TempDir(), "clip.ts")
	d := strconv.FormatFloat(durSec, 'f', 3, 64)
	cmd := exec.Command(bin, "-hide_banner", "-loglevel", "error",
		"-f", "lavfi", "-i", "testsrc=size=160x120:rate=25:duration="+d,
		"-f", "lavfi", "-i", "sine=frequency=440:sample_rate=48000:duration="+d,
		"-c:v", "libx264", "-preset", "ultrafast", "-g", "50", "-bf", "2",
		"-c:a", "aac", "-b:a", "64k",
		"-output_ts_offset", strconv.FormatFloat(startSec, 'f', 3, 64),
		"-f", "mpegts", p)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("ffmpeg: %v %s", err, out)
	}
	data, err := os.ReadFile(p)
	if err != nil {
		t.Fatal(err)
	}
	return data
}

// clipPart cuts a clip at a packet boundary, by share of its length.
func clipPart(b []byte, from, to float64) []byte {
	n := len(b) / tsPacket
	return b[int(float64(n)*from)*tsPacket : int(float64(n)*to)*tsPacket]
}

type probePacket struct {
	Type string `json:"codec_type"`
	PTS  string `json:"pts_time"`
	DTS  string `json:"dts_time"`
	Key  string `json:"flags"`
}

// probe returns the packets ffprobe reads from b, and its error output.
func probe(t *testing.T, b []byte) ([]probePacket, string) {
	t.Helper()
	bin, err := exec.LookPath("ffprobe")
	if err != nil {
		t.Skip("ffprobe not installed")
	}
	p := filepath.Join(t.TempDir(), "out.ts")
	if err := os.WriteFile(p, b, 0644); err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command(bin, "-v", "error", "-show_entries", "packet=codec_type,pts_time,dts_time,flags", "-of", "json", p)
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	if err != nil {
		t.Fatalf("ffprobe: %v %s", err, stderr.String())
	}
	var res struct {
		Packets []probePacket `json:"packets"`
	}
	if err := json.Unmarshal(out, &res); err != nil {
		t.Fatal(err)
	}
	return res.Packets, stderr.String()
}

func f(s string) float64 { v, _ := strconv.ParseFloat(s, 64); return v }

// checkForward fails when decode time goes back or repeats in a stream, and
// returns the lowest and highest video PTS. Display time (PTS) is not in
// order with B-frames; decode time (DTS) is.
func checkForward(t *testing.T, pk []probePacket) (first, last float64) {
	t.Helper()
	prev := map[string]float64{}
	first = -1
	for i, p := range pk {
		if p.DTS == "" || p.DTS == "N/A" {
			continue
		}
		v := f(p.DTS)
		if p.Type == "video" {
			if pv := f(p.PTS); first < 0 || pv < first {
				first = pv
			}
			if pv := f(p.PTS); pv > last {
				last = pv
			}
		}
		if old, ok := prev[p.Type]; ok && v <= old {
			t.Fatalf("packet %d (%s): time %.3f after %.3f; want only forward", i, p.Type, v, old)
		}
		prev[p.Type] = v
	}
	return first, last
}

func spliceRuns(runs ...struct {
	key  string
	data []byte
}) []byte {
	var out bytes.Buffer
	sp := newSplicer(&out, "t")
	for _, r := range runs {
		sp.newRun(r.key)
		sp.Write(r.data)
	}
	return out.Bytes()
}

type run = struct {
	key  string
	data []byte
}

// The same source reconnects and resends 4 s it already sent: the repeat is
// dropped and the stream goes on as one.
func TestSpliceSameSourceDropsRepeat(t *testing.T) {
	clip := tsClip(t, 100, 16)
	a := clipPart(clip, 0, 0.625) // about 100 to 110 s
	b := clipPart(clip, 0.375, 1) // about 106 to 116 s: 4 s again
	out := spliceRuns(run{"a url", a}, run{"a url", b})
	pk, errs := probe(t, out)
	if errs != "" {
		t.Errorf("ffprobe errors: %s", errs)
	}
	first, last := checkForward(t, pk)
	if d := last - first; d < 15 || d > 16.5 {
		t.Errorf("video spans %.2f s, want about 16 (the repeat removed)", d)
	}
	if n := countVideo(pk); n < 395 || n > 401 {
		t.Errorf("%d video frames, want 400 (16 s at 25 fps): frames were lost or repeated", n)
	}
}

func countVideo(pk []probePacket) int {
	n := 0
	for _, p := range pk {
		if p.Type == "video" {
			n++
		}
	}
	return n
}

// Another source starts its time at 0: time keeps going forward, the gap at
// the join is small, and the new video starts at a keyframe.
func TestSpliceNewSourceContinuesTime(t *testing.T) {
	a := tsClip(t, 5000, 6)
	b := tsClip(t, 1.4, 6)
	out := spliceRuns(run{"a url", a}, run{"b url", b})
	pk, errs := probe(t, out)
	if errs != "" {
		t.Errorf("ffprobe errors: %s", errs)
	}
	checkForward(t, pk)
	if n := countVideo(pk); n != 300 {
		t.Errorf("%d video frames, want 300 (2 x 6 s at 25 fps)", n)
	}
	var vids []probePacket
	for _, p := range pk {
		if p.Type == "video" {
			vids = append(vids, p)
		}
	}
	for i := 1; i < len(vids); i++ {
		if gap := f(vids[i].DTS) - f(vids[i-1].DTS); gap > 0.2 {
			t.Errorf("gap of %.3f s at video packet %d", gap, i)
		}
	}
	pa, _ := probe(t, a)
	join := 0 // the first video frame of run b
	for _, p := range pa {
		if p.Type == "video" {
			join++
		}
	}
	if join >= len(vids) {
		t.Fatalf("no video after the join (%d frames, %d before it)", len(vids), join)
	}
	if !strings.Contains(vids[join].Key, "K") {
		t.Errorf("video after the join starts at a non-keyframe (%q)", vids[join].Key)
	}
}

// Live, offline image, live: both joins go forward.
func TestSpliceThroughSlate(t *testing.T) {
	live := tsClip(t, 300, 4)
	slate := tsClip(t, 1.4, 3)
	out := spliceRuns(run{"a url", live}, run{slateKey, slate}, run{"a url", tsClip(t, 320, 4)})
	pk, errs := probe(t, out)
	if errs != "" {
		t.Errorf("ffprobe errors: %s", errs)
	}
	first, last := checkForward(t, pk)
	if d := last - first; d < 10 || d > 11.5 {
		t.Errorf("video spans %.2f s, want about 11", d)
	}
	if n := countVideo(pk); n < 270 || n > 275 {
		t.Errorf("%d video frames, want 275 (11 s at 25 fps)", n)
	}
}

// The 33-bit clock wraps between two runs of the same source.
func TestSpliceAcrossClockWrap(t *testing.T) {
	wrap := float64(ptsWrap) / 90000
	clip := tsClip(t, wrap-5, 10) // crosses the wrap at 5 s
	a := clipPart(clip, 0, 0.4)
	b := clipPart(clip, 0.3, 1)
	out := spliceRuns(run{"a url", a}, run{"a url", b})
	pk, _ := probe(t, out)
	n := 0
	for _, p := range pk {
		if p.Type == "video" {
			n++
		}
	}
	if n < 240 || n > 260 {
		t.Errorf("%d video frames, want about 250 (10 s at 25 fps, the repeat removed)", n)
	}
}

// Writes cut at random places give the same bytes as one write.
func TestSpliceAnyWriteSizes(t *testing.T) {
	a, b := tsClip(t, 50, 4), tsClip(t, 52, 4)
	want := spliceRuns(run{"a url", a}, run{"a url", b})
	var out bytes.Buffer
	sp := newSplicer(&out, "t")
	rng := rand.New(rand.NewSource(1))
	for _, d := range [][]byte{a, b} {
		sp.newRun("a url")
		for len(d) > 0 {
			n := 1 + rng.Intn(700)
			if n > len(d) {
				n = len(d)
			}
			sp.Write(d[:n])
			d = d[n:]
		}
	}
	if !bytes.Equal(out.Bytes(), want) {
		t.Fatalf("split writes gave %d bytes, one write %d", out.Len(), len(want))
	}
}

// Continuity counters run on across runs.
func TestSpliceContinuityCounters(t *testing.T) {
	out := spliceRuns(run{"a url", tsClip(t, 10, 3)}, run{"b url", tsClip(t, 900, 3)})
	next := map[int]byte{}
	for i := 0; i+tsPacket <= len(out); i += tsPacket {
		pkt := out[i : i+tsPacket]
		pid := int(pkt[1]&0x1f)<<8 | int(pkt[2])
		if pkt[3]&0x10 == 0 {
			continue // no payload: the counter does not move
		}
		cc := pkt[3] & 0xf
		if want, ok := next[pid]; ok && cc != want {
			t.Fatalf("PID %#x: counter %d, want %d", pid, cc, want)
		}
		next[pid] = (cc + 1) & 0xf
	}
}

// With splicing off, ffmpeg's bytes reach Plex as they are.
func TestSessionOutOff(t *testing.T) {
	var buf bytes.Buffer
	w, run := sessionOut(false, &buf, "t")
	if extra := run("a url"); extra != nil {
		t.Errorf("extra ffmpeg options %v with splicing off", extra)
	}
	w.Write([]byte("AB"))
	if buf.String() != "AB" {
		t.Fatalf("got %q", buf.String())
	}
	_, run = sessionOut(true, &buf, "t")
	if extra := run("a url"); len(extra) != 1 || extra[0] != "-copyts" {
		t.Errorf("live run options %v, want -copyts", extra)
	}
	if extra := run(slateKey); extra != nil {
		t.Errorf("slate options %v, want none", extra)
	}
}
