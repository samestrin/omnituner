package main

import (
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"
)

// fakeUpstreamFFmpeg prints which upstream it was given ("A" or "B") or SLATE,
// then sleeps per a marker file, so a test can make an upstream "fail fast" or
// "run long".
func fakeUpstreamFFmpeg(t *testing.T, aRuns, bRuns string) string {
	dir := t.TempDir()
	p := filepath.Join(dir, "ffmpeg")
	script := "#!/bin/sh\ncase \"$*\" in\n" +
		"*-loop*) printf SLATE; sleep 0.05 ;;\n" +
		"*http://a/*) printf A; sleep " + aRuns + " ;;\n" +
		"*http://b/*) printf B; sleep " + bRuns + " ;;\n" +
		"esac\n"
	if err := os.WriteFile(p, []byte(script), 0755); err != nil {
		t.Fatal(err)
	}
	return p
}

func remuxRelay(ffmpeg string, maxA, maxB int) *Relay {
	on := true
	cfg := Config{
		Subscriptions: []Upstream{{Name: "a", MaxStreams: maxA}, {Name: "b", MaxStreams: maxB}},
		Remux:         &on, FFmpeg: ffmpeg, OfflineImage: "x.png",
	}
	ch := &Channel{ID: "7", Sources: []Source{{Sub: "a", ID: "7", URL: "http://a/7"}, {Sub: "b", ID: "7", URL: "http://b/7"}}}
	return &Relay{cfg: cfg, health: newHealth(), slots: newSlots(cfg.Subscriptions...), chans: map[string]*Channel{"7": ch}}
}

func runRemux(t *testing.T, r *Relay, done func(string) bool) *stopWriter {
	t.Helper()
	oldShort, oldSlate := shortRun, slateRetry
	shortRun, slateRetry = 1500*time.Millisecond, 50*time.Millisecond // wide: a slow machine can take 0.5 s to start a script
	t.Cleanup(func() { shortRun, slateRetry = oldShort, oldSlate })
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	w := &stopWriter{ResponseRecorder: httptest.NewRecorder(), done: done, cancel: cancel}
	r.streamChannel(w, httptest.NewRequest("GET", "/ch/7", nil).WithContext(ctx), "7")
	return w
}

func TestRemuxReconnectsSameSessionAfterDrop(t *testing.T) {
	// A runs "long" (past shortRun) then drops: the relay reconnects to A in
	// the same response.
	r := remuxRelay(fakeUpstreamFFmpeg(t, "1.8", "1.8"), 1, 1)
	w := runRemux(t, r, func(b string) bool { return strings.Count(b, "A") >= 3 })
	if w.Code != 200 || w.Header().Get("Content-Type") != "video/mp2t" {
		t.Errorf("code %d type %q", w.Code, w.Header().Get("Content-Type"))
	}
	if !strings.HasPrefix(w.Body.String(), "AAA") {
		t.Errorf("want repeated A in one session, got %q", w.Body.String())
	}
}

func TestRemuxFailsOverToOtherSubscription(t *testing.T) {
	// A fails fast every time; B runs: the session moves to B.
	// After each drop the relay tries A again first (it is preferred), so
	// the pattern is A (fails) B (runs), repeated. On a busy machine a fast
	// failure can take longer than shortRun and count as a run, which
	// reconnects to A once more first, so more than one A may lead.
	r := remuxRelay(fakeUpstreamFFmpeg(t, "0", "1.8"), 1, 1)
	w := runRemux(t, r, func(b string) bool { return strings.Count(b, "B") >= 2 })
	if got := w.Body.String(); !regexp.MustCompile(`^A+B`).MatchString(got) || strings.Contains(got, "SLATE") {
		t.Errorf("want A then B with no offline image, got %q", got)
	}
}

func TestRemuxOfflineImageWhenBothFail(t *testing.T) {
	r := remuxRelay(fakeUpstreamFFmpeg(t, "0", "0"), 1, 1)
	w := runRemux(t, r, func(b string) bool { return strings.Count(b, "SLATE") >= 2 })
	b := w.Body.String()
	// A slow machine can make a fast failure count as a run, which retries
	// that source once more, so extra A and B may come before the image.
	if !regexp.MustCompile(`^[AB]*ABSLATE`).MatchString(b) || !strings.Contains(b, "SLATEAB") {
		t.Errorf("want A, B, offline image, then retry; got %q", b)
	}
	if r.slots.inUse("a") != 0 || r.slots.inUse("b") != 0 {
		t.Errorf("slots leaked")
	}
}

func TestRemuxRefusesWhenAllBusy(t *testing.T) {
	r := remuxRelay(fakeUpstreamFFmpeg(t, "1.8", "1.8"), 0, 0)
	w := runRemux(t, r, func(string) bool { return true })
	if w.Code != http.StatusServiceUnavailable {
		t.Errorf("code %d, want 503", w.Code)
	}
}

// A source that runs long but sends nothing counts as failed: the next
// source is tried, instead of the same silent one again.
func TestRemuxSilentRunTriesNextSource(t *testing.T) {
	fastStall(t)
	liveStart = 2 * time.Second
	dir := t.TempDir()
	p := filepath.Join(dir, "ffmpeg")
	script := "#!/bin/sh\ncase \"$*\" in\n*-loop*) printf SLATE; sleep 0.05 ;;\n*http://a/*) exec sleep 30 ;;\n*http://b/*) printf B; sleep 1.8 ;;\nesac\n"
	if err := os.WriteFile(p, []byte(script), 0755); err != nil {
		t.Fatal(err)
	}
	r := remuxRelay(p, 1, 1)
	w := runRemux(t, r, func(b string) bool { return strings.Contains(b, "B") })
	if got := w.Body.String(); !strings.HasPrefix(got, "B") {
		t.Errorf("got %q, want B after A sent nothing", got)
	}
}
