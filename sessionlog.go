package main

// Session and ffmpeg logging, so a playback error can be traced afterwards:
// when Plex opened and closed a channel, which feed played, for how long,
// how many bytes went out, and what ffmpeg said (tagged with the channel,
// repeated lines counted instead of printed).

import (
	"bufio"
	"fmt"
	"io"
	"log"
	"net/http"
	"regexp"
	"sort"
	"strings"
	"sync"
	"time"
)

// countWriter is a ResponseWriter that counts the body bytes written and
// remembers whether a write is in progress and since when, so a stalled
// stream can be blamed on the right side.
type countWriter struct {
	http.ResponseWriter
	n int64

	mu      sync.Mutex
	writing bool      // a Write is blocked in Plex's connection
	since   time.Time // when the current write began, or the last one ended
	source  string    // the feed playing now (status page)
}

func (c *countWriter) Write(p []byte) (int, error) {
	c.mu.Lock()
	c.writing, c.since = true, time.Now()
	c.mu.Unlock()
	n, err := c.ResponseWriter.Write(p)
	c.mu.Lock()
	c.n += int64(n)
	c.writing, c.since = false, time.Now()
	c.mu.Unlock()
	return n, err
}

func (c *countWriter) sent() int64 {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.n
}

// state reports whether a write is in progress and for how long the current
// state (writing or waiting for data) has lasted.
func (c *countWriter) state(now time.Time) (bool, time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.writing, now.Sub(c.since)
}

var (
	stallAfter = 10 * time.Second // a pause this long is logged
	stallCheck = 2 * time.Second
)

// watchStalls logs a pause in the stream once it lasts after, and when
// data flows again. A write that does not return means Plex stopped reading;
// no write at all means the source sent nothing.
func watchStalls(tag string, cw *countWriter, after, every time.Duration, done <-chan struct{}) {
	t := time.NewTicker(every)
	defer t.Stop()
	stalled, wasWriting := false, false
	for {
		select {
		case <-done:
			return
		case now := <-t.C:
			writing, d := cw.state(now)
			switch {
			case !stalled && d >= after:
				stalled, wasWriting = true, writing
				if writing {
					log.Printf("%s: Plex stopped reading for %s (omnituner is waiting to send)", tag, d.Round(time.Second))
				} else {
					log.Printf("%s: no data from the source for %s", tag, d.Round(time.Second))
				}
			case stalled && (writing != wasWriting || d < after):
				stalled = false
				log.Printf("%s: stream moving again", tag)
			}
		}
	}
}

// session logs the start of one Plex request for a channel and returns the
// writer to stream into plus a func that logs its end. Pauses in between
// are logged by watchStalls.
func session(tag, client string, w http.ResponseWriter) (*countWriter, func(reason string)) {
	began := time.Now()
	cw := &countWriter{ResponseWriter: w, since: began}
	done := make(chan struct{})
	go watchStalls(tag, cw, stallAfter, stallCheck, done)
	log.Printf("%s: session start (client %s)", tag, client)
	return cw, func(reason string) {
		close(done)
		log.Printf("%s: session end after %s, %s sent (%s)", tag, time.Since(began).Round(time.Second), mb(cw.sent()), reason)
	}
}

func mb(n int64) string { return fmt.Sprintf("%.1f MB", float64(n)/1e6) }

// ffAddrRE matches the per-run decoder address in ffmpeg lines
// ("[h264 @ 0x5a27a53ee380]"), so the same message counts as a repeat.
var ffAddrRE = regexp.MustCompile(` @ 0x[0-9a-f]+\]`)

const ffRepeatWindow = 10 * time.Second

// logFFmpeg prints ffmpeg's stderr tagged with the channel. Each distinct
// message is printed once per window; repeats are counted and summed up at
// the end of the window or when ffmpeg exits.
func logFFmpeg(tag string, r io.Reader) {
	counts := map[string]int{}
	var order []string
	flush := func() {
		for _, msg := range order {
			if n := counts[msg]; n > 1 {
				log.Printf("ffmpeg %s: %s (repeated %d more times)", tag, msg, n-1)
			}
		}
		clear(counts)
		order = order[:0]
	}
	windowEnd := time.Now().Add(ffRepeatWindow)
	s := bufio.NewScanner(r)
	for s.Scan() {
		msg := ffAddrRE.ReplaceAllString(s.Text(), "]")
		if strings.Contains(msg, "Last message repeated") {
			continue
		}
		if time.Now().After(windowEnd) {
			flush()
			windowEnd = time.Now().Add(ffRepeatWindow)
		}
		counts[msg]++
		if counts[msg] == 1 {
			order = append(order, msg)
			log.Printf("ffmpeg %s: %s", tag, msg)
		}
	}
	flush()
}

// setSource records which feed plays now, for the status page.
func (c *countWriter) setSource(s string) {
	c.mu.Lock()
	c.source = s
	c.mu.Unlock()
}

// liveSession is one open Plex request, as the status page shows it.
type liveSession struct {
	Kind    string    `json:"kind"`   // "iptv" or "web"
	ID      string    `json:"id"`     // channel id (IPTV) or number (web)
	Number  string    `json:"number"` // channel number in Plex
	Name    string    `json:"name"`
	Client  string    `json:"client"`
	Started time.Time `json:"started"`
	Source  string    `json:"source"` // subscription name, "live", "offline image" or "VPN down image"
	SentMB  float64   `json:"sent_mb"`
}

var openSessions = struct {
	sync.Mutex
	m map[*countWriter]liveSession
}{m: map[*countWriter]liveSession{}}

// trackSession lists cw on the status page until the returned func is called.
func trackSession(cw *countWriter, s liveSession) func() {
	s.Started = time.Now()
	openSessions.Lock()
	openSessions.m[cw] = s
	openSessions.Unlock()
	return func() {
		openSessions.Lock()
		delete(openSessions.m, cw)
		openSessions.Unlock()
	}
}

// sessionList returns the open sessions, oldest first.
func sessionList() []liveSession {
	openSessions.Lock()
	out := make([]liveSession, 0, len(openSessions.m))
	for cw, s := range openSessions.m {
		cw.mu.Lock()
		s.Source = cw.source
		s.SentMB = float64(cw.n) / 1e6
		cw.mu.Unlock()
		out = append(out, s)
	}
	openSessions.Unlock()
	sort.Slice(out, func(i, j int) bool { return out[i].Started.Before(out[j].Started) })
	return out
}
