package main

import (
	"bytes"
	"context"
	"os/exec"
	"strings"
	"testing"
	"time"
)

// The slate is animated (the loader ring turns), so its pictures differ.
func TestSlateIsAnimated(t *testing.T) {
	bin, err := exec.LookPath("ffmpeg")
	if err != nil {
		t.Skip("ffmpeg not installed")
	}
	var ts bytes.Buffer
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	if err := runFFmpeg(ctx, bin, "test", &ts, slateArgs(defaultOfflineImage(), 2*time.Second)); err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command(bin, "-hide_banner", "-loglevel", "error", "-f", "mpegts", "-i", "pipe:0", "-map", "0:v", "-f", "framemd5", "pipe:1")
	cmd.Stdin = &ts
	out, err := cmd.Output()
	if err != nil {
		t.Fatal(err)
	}
	seen := map[string]bool{}
	frames := 0
	for _, l := range strings.Split(string(out), "\n") {
		if f := strings.Split(l, ","); len(f) == 6 && !strings.HasPrefix(l, "#") {
			seen[strings.TrimSpace(f[5])] = true
			frames++
		}
	}
	if frames < 50 || len(seen) < frames/2 {
		t.Errorf("%d frames, %d different: the slate does not move", frames, len(seen))
	}
}
