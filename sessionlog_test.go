package main

import (
	"bytes"
	"log"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync"
	"testing"
	"time"
)

func TestLogFFmpegCountsRepeats(t *testing.T) {
	var buf bytes.Buffer
	log.SetOutput(&buf)
	defer log.SetOutput(os.Stderr)
	in := strings.Repeat("[h264 @ 0x5a27a53ee380] no frame!\n[h264 @ 0x5a27a53ee381] decode_slice_header error\n    Last message repeated 1 times\n", 50)
	logFFmpeg("ch 42", strings.NewReader(in))
	out := buf.String()
	if n := strings.Count(out, "\n"); n != 4 {
		t.Fatalf("want 2 first lines + 2 summaries, got %d lines:\n%s", n, out)
	}
	for _, want := range []string{
		"ffmpeg ch 42: [h264] no frame!\n",
		"ffmpeg ch 42: [h264] no frame! (repeated 49 more times)",
		"ffmpeg ch 42: [h264] decode_slice_header error (repeated 49 more times)",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("missing %q in:\n%s", want, out)
		}
	}
	if strings.Contains(out, "Last message repeated") {
		t.Errorf("ffmpeg's own repeat lines should be dropped:\n%s", out)
	}
}

// blockingWriter blocks every Write until release is closed.
type blockingWriter struct {
	http.ResponseWriter
	release chan struct{}
}

func (b *blockingWriter) Write(p []byte) (int, error) {
	<-b.release
	return len(p), nil
}

func TestWatchStallsBlamesTheRightSide(t *testing.T) {
	oldAfter, oldCheck := stallAfter, stallCheck
	stallAfter, stallCheck = 60*time.Millisecond, 10*time.Millisecond
	defer func() { stallAfter, stallCheck = oldAfter, oldCheck }()
	var buf syncBuffer
	log.SetOutput(&buf)
	defer log.SetOutput(os.Stderr)

	// Source silent: no writes at all.
	cw, end := session("ch 1", "client", httptest.NewRecorder())
	time.Sleep(150 * time.Millisecond)
	cw.Write([]byte("x"))
	time.Sleep(30 * time.Millisecond)
	end("client closed")

	// Plex not reading: a write that does not return.
	bw := &blockingWriter{ResponseWriter: httptest.NewRecorder(), release: make(chan struct{})}
	cw2, end2 := session("ch 2", "client", bw)
	go cw2.Write([]byte("x"))
	time.Sleep(150 * time.Millisecond)
	close(bw.release)
	time.Sleep(30 * time.Millisecond)
	end2("client closed")

	out := buf.String()
	for _, want := range []string{"ch 1: no data from the source for", "ch 1: stream moving again", "ch 2: Plex stopped reading for", "ch 2: stream moving again"} {
		if !strings.Contains(out, want) {
			t.Errorf("missing %q in:\n%s", want, out)
		}
	}
	if strings.Count(out, "ch 1: no data") != 1 || strings.Contains(out, "ch 1: Plex stopped") || strings.Contains(out, "ch 2: no data") {
		t.Errorf("wrong or repeated stall lines:\n%s", out)
	}
}

type syncBuffer struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (s *syncBuffer) Write(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.Write(p)
}

func (s *syncBuffer) String() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.String()
}
