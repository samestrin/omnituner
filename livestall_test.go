package main

import (
	"context"
	"errors"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
	"time"
)

// fastStall shortens the watchdog for one test.
func fastStall(t *testing.T) {
	oldStall, oldStart, oldCheck := liveStall, liveStart, stallCheck
	liveStall, liveStart, stallCheck = 2*time.Second, 2*time.Second, 50*time.Millisecond // wide: a slow machine can take 0.5 s to start a script
	t.Cleanup(func() { liveStall, liveStart, stallCheck = oldStall, oldStart, oldCheck })
}

func scriptFFmpeg(t *testing.T, body string) string {
	p := filepath.Join(t.TempDir(), "ffmpeg")
	if err := os.WriteFile(p, []byte("#!/bin/sh\n"+body+"\n"), 0755); err != nil {
		t.Fatal(err)
	}
	return p
}

// A source that keeps the connection open but sends no video: the watchdog
// stops ffmpeg so the caller can reconnect.
func TestRunLiveStopsSilentFeed(t *testing.T) {
	fastStall(t)
	bin := scriptFFmpeg(t, "printf video; exec sleep 30")
	cw := &countWriter{ResponseWriter: httptest.NewRecorder(), since: time.Now()}
	start := time.Now()
	err := runLive(context.Background(), bin, "t", cw, cw, nil)
	if !errors.Is(err, errNoVideo) {
		t.Fatalf("got %v, want errNoVideo", err)
	}
	if d := time.Since(start); d > 8*time.Second {
		t.Fatalf("took %s; the watchdog did not stop ffmpeg", d)
	}
}

// A feed that sends steadily is left alone.
func TestRunLiveKeepsSteadyFeed(t *testing.T) {
	fastStall(t)
	bin := scriptFFmpeg(t, "for i in 1 2 3 4 5 6 7 8 9 10; do printf v; sleep 0.1; done")
	cw := &countWriter{ResponseWriter: httptest.NewRecorder(), since: time.Now()}
	if err := runLive(context.Background(), bin, "t", cw, cw, nil); err != nil {
		t.Fatalf("steady feed stopped: %v", err)
	}
}

// The silence before this run (a reconnect) does not count against it.
func TestRunLiveCountsOnlyThisRun(t *testing.T) {
	fastStall(t)
	bin := scriptFFmpeg(t, "sleep 0.1; printf v")
	cw := &countWriter{ResponseWriter: httptest.NewRecorder(), since: time.Now().Add(-time.Hour)}
	if err := runLive(context.Background(), bin, "t", cw, cw, nil); err != nil {
		t.Fatalf("new run stopped for an old pause: %v", err)
	}
}

// slowPlex blocks each write, like a Plex client that stopped reading.
type slowPlex struct {
	*httptest.ResponseRecorder
	d time.Duration
}

func (s slowPlex) Write(p []byte) (int, error) { time.Sleep(s.d); return len(p), nil }

// A pause because Plex is not reading is not the source's fault.
func TestRunLiveIgnoresSlowPlex(t *testing.T) {
	fastStall(t)
	bin := scriptFFmpeg(t, "printf v")
	cw := &countWriter{ResponseWriter: slowPlex{httptest.NewRecorder(), 3 * time.Second}, since: time.Now()}
	if err := runLive(context.Background(), bin, "t", cw, cw, nil); err != nil {
		t.Fatalf("stopped while Plex was not reading: %v", err)
	}
}

// A new feed that has sent nothing yet gets liveStart, not liveStall.
func TestRunLiveGivesNewFeedTimeToStart(t *testing.T) {
	fastStall(t)
	liveStart = 4 * time.Second
	bin := scriptFFmpeg(t, "sleep 3; printf v")
	cw := &countWriter{ResponseWriter: httptest.NewRecorder(), since: time.Now()}
	if err := runLive(context.Background(), bin, "t", cw, cw, nil); err != nil {
		t.Fatalf("slow start cut off: %v", err)
	}
}

// After its first video, a feed gets only liveStall.
func TestRunLiveStallAfterStart(t *testing.T) {
	fastStall(t)
	liveStart = 30 * time.Second
	bin := scriptFFmpeg(t, "printf v; exec sleep 30")
	cw := &countWriter{ResponseWriter: httptest.NewRecorder(), since: time.Now()}
	start := time.Now()
	if err := runLive(context.Background(), bin, "t", cw, cw, nil); !errors.Is(err, errNoVideo) {
		t.Fatalf("got %v, want errNoVideo", err)
	}
	if d := time.Since(start); d > 15*time.Second {
		t.Fatalf("took %s; the start grace was used after video began", d)
	}
}
