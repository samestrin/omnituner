package main

import (
	"context"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"
)

// liveServer streams forever (until the client leaves) and counts open streams.
func liveServer(t *testing.T, open *int32) *httptest.Server {
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		atomic.AddInt32(open, 1)
		defer atomic.AddInt32(open, -1)
		w.WriteHeader(200)
		for req.Context().Err() == nil {
			w.Write([]byte("x"))
			w.(http.Flusher).Flush()
			time.Sleep(10 * time.Millisecond)
		}
	}))
	t.Cleanup(s.Close)
	return s
}

func slotRelay(a, b string) *Relay {
	cfg := Config{Subscriptions: []Upstream{{Name: "a", StreamBase: a, MaxStreams: 1}, {Name: "b", StreamBase: b, MaxStreams: 1}}}
	off := false
	cfg.Remux = &off // these tests cover the direct pipe; remux_test.go covers ffmpeg
	ch := &Channel{ID: "7", Sources: []Source{{Sub: "a", ID: "7", URL: a + "/7"}, {Sub: "b", ID: "7", URL: b + "/7"}}}
	return &Relay{cfg: cfg, health: newHealth(), slots: newSlots(cfg.Subscriptions...), chans: map[string]*Channel{"7": ch}}
}

// watch starts a viewer and returns its recorder and a stop func.
func watch(r *Relay) (*httptest.ResponseRecorder, func()) {
	ctx, cancel := context.WithCancel(context.Background())
	w := httptest.NewRecorder()
	done := make(chan struct{})
	go func() {
		r.streamChannel(w, httptest.NewRequest("GET", "/ch/7", nil).WithContext(ctx), "7")
		close(done)
	}()
	time.Sleep(150 * time.Millisecond)
	return w, func() { cancel(); <-done }
}

// waitFor polls cond for up to 10 s, so a slow machine does not fail a test
// that only waits for a stream to open or close.
func waitFor(cond func() bool) bool {
	for end := time.Now().Add(10 * time.Second); time.Now().Before(end); time.Sleep(10 * time.Millisecond) {
		if cond() {
			return true
		}
	}
	return false
}

func TestStreamsSpreadAcrossSubscriptions(t *testing.T) {
	var openA, openB int32
	r := slotRelay(liveServer(t, &openA).URL, liveServer(t, &openB).URL)

	_, stop1 := watch(r)
	_, stop2 := watch(r)
	if !waitFor(func() bool { return atomic.LoadInt32(&openA) == 1 && atomic.LoadInt32(&openB) == 1 }) {
		t.Fatalf("want 1 stream on each, got a=%d b=%d", openA, openB)
	}
	w3, stop3 := watch(r)
	stop3()
	if w3.Code != http.StatusServiceUnavailable {
		t.Errorf("3rd viewer: code %d, want 503", w3.Code)
	}

	// When viewer 1 leaves, its slot frees up for the next viewer.
	stop1()
	waitFor(func() bool { return atomic.LoadInt32(&openA) == 0 })
	_, stop4 := watch(r)
	if !waitFor(func() bool { return atomic.LoadInt32(&openA) == 1 }) {
		t.Errorf("freed slot on a not reused")
	}
	stop2()
	stop4()
	if r.slots.inUse("a") != 0 || r.slots.inUse("b") != 0 {
		t.Errorf("slots leaked: a=%d b=%d", r.slots.inUse("a"), r.slots.inUse("b"))
	}
}

func TestDownSubscriptionIsTriedLast(t *testing.T) {
	var openA, openB int32
	r := slotRelay(liveServer(t, &openA).URL, liveServer(t, &openB).URL)
	r.health.mark("a", false, 1) // a is down
	_, stop := watch(r)
	defer stop()
	if atomic.LoadInt32(&openB) != 1 || atomic.LoadInt32(&openA) != 0 {
		t.Errorf("want the stream on b, got a=%d b=%d", openA, openB)
	}
}

func TestFailedConnectFallsBackAndFreesSlot(t *testing.T) {
	var openB int32
	dead := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(502) }))
	defer dead.Close()
	r := slotRelay(dead.URL, liveServer(t, &openB).URL)
	_, stop := watch(r)
	defer stop()
	if atomic.LoadInt32(&openB) != 1 || r.slots.inUse("a") != 0 {
		t.Errorf("want fallback to b with a's slot freed: b=%d a-slots=%d", openB, r.slots.inUse("a"))
	}
}

func TestProbeSkippedWhileStreaming(t *testing.T) {
	var openA, openB int32
	r := slotRelay(liveServer(t, &openA).URL, liveServer(t, &openB).URL)
	r.cfg.ProbeCount = 1
	_, stop := watch(r)
	defer stop()
	r.probe("a")
	if atomic.LoadInt32(&openA) != 1 {
		t.Errorf("probe opened an extra connection on a busy subscription: a=%d", openA)
	}
}
