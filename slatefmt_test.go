package main

import (
	"bytes"
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"
)

// sizedClip makes an H.264 + AAC test stream of the given size and rate.
func sizedClip(t *testing.T, size, rate string, dur float64) []byte {
	t.Helper()
	bin, err := exec.LookPath("ffmpeg")
	if err != nil {
		t.Skip("ffmpeg not installed")
	}
	p := filepath.Join(t.TempDir(), "clip.ts")
	d := strconv.FormatFloat(dur, 'f', 3, 64)
	cmd := exec.Command(bin, "-hide_banner", "-loglevel", "error",
		"-f", "lavfi", "-i", "testsrc=size="+size+":rate="+rate+":duration="+d,
		"-f", "lavfi", "-i", "sine=frequency=440:sample_rate=48000:duration="+d,
		"-c:v", "libx264", "-preset", "ultrafast", "-g", "60", "-bf", "2",
		"-c:a", "aac", "-b:a", "64k", "-f", "mpegts", p)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("ffmpeg: %v %s", err, out)
	}
	b, err := os.ReadFile(p)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

// The translator learns the source's picture size and frame rate from the
// stream itself (the SPS and the picture times).
func TestVideoFormatFromStream(t *testing.T) {
	for _, c := range []struct{ size, rate, want string }{
		{"1280x720", "30000/1001", "1280x720@30000/1001"},
		{"1920x1080", "25", "1920x1080@25"}, // 1080 is coded as 1088 and cropped
		{"720x480", "60000/1001", "720x480@60000/1001"},
	} {
		clip := sizedClip(t, c.size, c.rate, 2)
		cfg := &TranslateConfig{STTURL: "http://x", LLMURL: "http://x", LLMModel: "m", Channels: []TranslateChannel{{Channel: "X", From: "fr"}}}
		if err := cfg.check(); err != nil {
			t.Fatal(err)
		}
		tr := newTranslator(context.Background(), cfg, "fr", "ffmpeg", &bytes.Buffer{}, "test")
		tr.Write(clip) //nolint:errcheck
		f, ok := tr.videoFormat()
		if got := f.String(); !ok || got != c.want {
			t.Errorf("%s at %s: got %q (%v), want %q", c.size, c.rate, got, ok, c.want)
		}
		tr.close()
	}
}

// The start picture has the source's size and frame rate, so Plex does not
// have to restart its converter when the feed begins.
func TestStartPictureMatchesSource(t *testing.T) {
	bin, err := exec.LookPath("ffmpeg")
	if err != nil {
		t.Skip("ffmpeg not installed")
	}
	var ts bytes.Buffer
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	f := videoFormat{width: 1280, height: 720, rate: "30000/1001"}
	if err := runFFmpeg(ctx, bin, "test", &ts, slateArgsFor(translatingImage(), 2*time.Second, f)); err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command("ffprobe", "-v", "error", "-select_streams", "v", "-show_entries", "stream=width,height,r_frame_rate", "-of", "csv=p=0", "-")
	cmd.Stdin = &ts
	out, err := cmd.Output()
	if err != nil {
		t.Fatal(err)
	}
	if got := strings.Fields(string(out)); len(got) == 0 || got[0] != "1280,720,30000/1001" || got[len(got)-1] != got[0] {
		t.Errorf("start picture: %s, want 1280,720,30000/1001", got)
	}
}
