package main

import (
	"bytes"
	"context"
	"encoding/json"
	"encoding/xml"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// Shape copied from a real Rumble channel page: each video's "url" comes
// before its "live" flag.
const rumblePage = `{"url":"https:\/\/rumble.com\/v7eh2s2-alex-jones-live-8-21-26.html","title":"Alex Jones Live","duration":0,"is_short":false,"live":true,"livestream_status":2},` +
	`{"url":"https:\/\/rumble.com\/v7go3hg-alex-jones-live-101026.html","live":false,"livestream_status":0}`

func TestRumbleLiveURL(t *testing.T) {
	if got := rumbleLiveURL(rumblePage); got != "https://rumble.com/v7eh2s2-alex-jones-live-8-21-26.html" {
		t.Errorf("got %q", got)
	}
	offline := strings.ReplaceAll(rumblePage, `"live":true`, `"live":false`)
	if got := rumbleLiveURL(offline); got != "" {
		t.Errorf("offline page gave %q", got)
	}
}

func TestCustomDefaultsAndValidation(t *testing.T) {
	c := &CustomConfig{Channels: []CustomChannel{{Number: "2001.1", Name: "X", Type: "rumble", URL: "https://rumble.com/c/x"}}}
	if err := c.setDefaults(); err != nil {
		t.Fatal(err)
	}
	if c.Port != 8481 || c.TunerCount != 2 || c.DeviceID == "" {
		t.Errorf("defaults not set: %+v", c)
	}
	ok := &CustomConfig{Channels: []CustomChannel{{Number: "1", Type: "kick", URL: "x"}, {Number: "2", Type: "hls", URL: "y"}}}
	if err := ok.setDefaults(); err != nil {
		t.Errorf("kick and hls must be allowed: %v", err)
	}
	bad := &CustomConfig{Channels: []CustomChannel{{Number: "2001.1", Type: "pandora", URL: "x"}}}
	if err := bad.setDefaults(); err == nil {
		t.Error("want error for unknown type")
	}
	var nilCfg *CustomConfig
	if err := nilCfg.setDefaults(); err != nil {
		t.Error("nil custom config must be allowed")
	}
}

func TestCustomDiscoverAndLineup(t *testing.T) {
	cfg := &CustomConfig{Channels: []CustomChannel{{Number: "2001.1", Name: "Alex Jones Live", Type: "rumble", URL: "https://rumble.com/c/x"}}}
	cfg.setDefaults()
	m := newCustomRelay(cfg).mux()

	w := httptest.NewRecorder()
	m.ServeHTTP(w, httptest.NewRequest("GET", "http://10.0.0.1:8481/discover.json", nil))
	var d map[string]any
	json.Unmarshal(w.Body.Bytes(), &d)
	if d["DeviceID"] != "1A2B3C4E" || d["TunerCount"] != float64(2) || d["LineupURL"] != "http://10.0.0.1:8481/lineup.json" {
		t.Errorf("discover = %v", d)
	}

	w = httptest.NewRecorder()
	m.ServeHTTP(w, httptest.NewRequest("GET", "http://10.0.0.1:8481/lineup.json", nil))
	var l []lineupEntry
	json.Unmarshal(w.Body.Bytes(), &l)
	want := lineupEntry{GuideNumber: "2001.1", GuideName: "Alex Jones Live", URL: "http://10.0.0.1:8481/custom/2001.1"}
	if len(l) != 1 || l[0] != want {
		t.Errorf("lineup = %+v", l)
	}

	w = httptest.NewRecorder()
	m.ServeHTTP(w, httptest.NewRequest("GET", "/custom/9999.1", nil))
	if w.Code != 404 {
		t.Errorf("unknown channel code = %d", w.Code)
	}
}

// fakeFFmpeg writes a script that prints SLATE for the offline image
// (its args contain -loop) and LIVE otherwise.
func fakeFFmpeg(t *testing.T) string {
	p := filepath.Join(t.TempDir(), "ffmpeg")
	script := "#!/bin/sh\ncase \"$*\" in *-loop*) printf SLATE ;; *) printf LIVE ;; esac\n"
	if err := os.WriteFile(p, []byte(script), 0755); err != nil {
		t.Fatal(err)
	}
	return p
}

// stopWriter cancels the request once the body has done() true, so tests do
// not depend on how fast the machine starts processes.
type stopWriter struct {
	*httptest.ResponseRecorder
	done   func(string) bool
	cancel func()
}

func (w *stopWriter) Write(b []byte) (int, error) {
	n, err := w.ResponseRecorder.Write(b)
	if w.done(w.Body.String()) {
		w.cancel()
	}
	return n, err
}

func runStream(t *testing.T, resolve func(context.Context, CustomChannel) ([]string, error), done func(string) bool) (string, int) {
	cfg := &CustomConfig{FFmpeg: fakeFFmpeg(t)}
	cfg.setDefaults()
	c := newCustomRelay(cfg)
	calls := 0
	c.resolve = func(ctx context.Context, ch CustomChannel) ([]string, error) {
		calls++
		return resolve(ctx, ch)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	req := httptest.NewRequest("GET", "/custom/2001.1", nil).WithContext(ctx)
	w := &stopWriter{ResponseRecorder: httptest.NewRecorder(), done: done, cancel: cancel}
	c.stream(w, req, CustomChannel{Number: "2001.1", Name: "X", Type: "rumble"})
	if ct := w.Header().Get("Content-Type"); ct != "video/mp2t" {
		t.Errorf("content-type = %q", ct)
	}
	return w.Body.String(), calls
}

func TestStreamOfflinePlaysSlateAndRetries(t *testing.T) {
	body, calls := runStream(t, func(context.Context, CustomChannel) ([]string, error) { return nil, errOffline },
		func(b string) bool { return strings.Count(b, "SLATE") >= 2 })
	if !strings.HasPrefix(body, "SLATE") || strings.Contains(body, "LIVE") {
		t.Errorf("body = %q", body)
	}
	if calls < 2 {
		t.Errorf("lookup ran %d times, want a retry after the offline image", calls)
	}
}

func TestStreamLivePlaysLiveThenRecovers(t *testing.T) {
	body, _ := runStream(t, func(context.Context, CustomChannel) ([]string, error) { return []string{"http://hls/x.m3u8"}, nil },
		func(b string) bool { return strings.Count(b, "LIVE") >= 2 })
	if !strings.HasPrefix(body, "LIVE") {
		t.Errorf("body = %q", body)
	}
	// The fake live run ends at once (a short run), so the offline image plays
	// before the next try, and the stream keeps going.
	if !strings.Contains(body, "SLATE") || strings.Count(body, "LIVE") < 2 {
		t.Errorf("want LIVE, SLATE, LIVE...; body = %q", body)
	}
}

func TestCustomGuide(t *testing.T) {
	now := time.Date(2026, 11, 28, 9, 37, 0, 0, time.UTC)
	cs, ps := customGuide([]CustomChannel{{Number: "2001.1", Name: "Alex & Co"}}, now)
	doc := "<tv>" + cs + ps + "</tv>"
	var tv struct {
		Channels []struct {
			ID    string   `xml:"id,attr"`
			Names []string `xml:"display-name"`
		} `xml:"channel"`
		Progs []struct {
			Start string `xml:"start,attr"`
			Title string `xml:"title"`
		} `xml:"programme"`
	}
	if err := xml.Unmarshal([]byte(doc), &tv); err != nil {
		t.Fatalf("invalid XML: %v", err)
	}
	if len(tv.Channels) != 1 || tv.Channels[0].ID != "2001.1" || tv.Channels[0].Names[0] != "Alex & Co" {
		t.Errorf("channels = %+v", tv.Channels)
	}
	if len(tv.Progs) != 7*24 {
		t.Errorf("programmes = %d, want %d", len(tv.Progs), 7*24)
	}
	if tv.Progs[0].Start != "20261128090000 +0000" || tv.Progs[0].Title != "Alex & Co" {
		t.Errorf("first programme = %+v", tv.Progs[0])
	}
}

func TestParseURLsAndLiveArgs(t *testing.T) {
	one := parseURLs("https://hls/a.m3u8\n")
	two := parseURLs("WARNING: x\nhttps://v.m3u8\nhttps://a.m3u8\nhttps://extra\n")
	if len(one) != 1 || len(two) != 2 || two[0] != "https://v.m3u8" || two[1] != "https://a.m3u8" {
		t.Fatalf("one=%v two=%v", one, two)
	}
	a1 := strings.Join(liveArgs(one), " ")
	a2 := strings.Join(liveArgs(two), " ")
	if !strings.Contains(a1, "-sn -dn -c copy") || strings.Contains(a1, "-map") || strings.Count(a1, "-i ") != 1 {
		t.Errorf("single-stream args: %s", a1)
	}
	if !strings.Contains(a2, "-i https://v.m3u8 -rw_timeout 10000000 -i https://a.m3u8 -map 0:v:0 -map 1:a:0 -c copy") {
		t.Errorf("split-stream args: %s", a2)
	}
}

func TestNumberCustom(t *testing.T) {
	cats := compileCategories([]Category{{Name: "News", Start: 200, End: 239}, {Name: "Weather", Start: 300, End: 349}})
	c := &CustomConfig{Channels: []CustomChannel{
		{Name: "Sky", Category: "News", Type: "youtube", URL: "u"},
		{Name: "Seis 1", Category: "Weather", Type: "youtube", URL: "u"},
		{Name: "PNN", Category: "News", Type: "youtube", URL: "u"},
		{Name: "Seis 2", Category: "Weather", Type: "youtube", URL: "u"},
		{Name: "Fixed", Number: "2999.1", Type: "youtube", URL: "u"},
		{Name: "HGTV NZ", Number: "707.2", Type: "hls", URL: "u"},
	}}
	reserved, err := c.numberCustom(cats)
	if err != nil {
		t.Fatal(err)
	}
	want := []string{"238.1", "348.1", "239.1", "349.1", "2999.1", "707.2"}
	for i, ch := range c.Channels {
		if ch.Number != want[i] {
			t.Errorf("%s = %s, want %s", ch.Name, ch.Number, want[i])
		}
	}
	// 707.2 must not reserve 707: IPTV keeps 707.1.
	if !reserved[238] || !reserved[349] || !reserved[2999] || reserved[707] || len(reserved) != 5 {
		t.Errorf("reserved = %v", reserved)
	}
	bad := &CustomConfig{Channels: []CustomChannel{{Name: "X", Category: "Nope", Type: "youtube", URL: "u"}}}
	if _, err := bad.numberCustom(cats); err == nil {
		t.Error("want error for unknown category")
	}
}

func TestResolveHLSSkipsYtDlp(t *testing.T) {
	cfg := &CustomConfig{YtDlp: "/nonexistent/yt-dlp"}
	cfg.setDefaults()
	urls, err := newCustomRelay(cfg).resolveStream(context.Background(), CustomChannel{Number: "1", Type: "hls", URL: "https://x/master.m3u8"})
	if err != nil || len(urls) != 1 || urls[0] != "https://x/master.m3u8" {
		t.Errorf("hls must pass through untouched: %v %v", urls, err)
	}
}

func TestNumberCustomNextTo(t *testing.T) {
	cats := compileCategories([]Category{{Name: "Crime", Start: 2500, End: 2599}})
	c := &CustomConfig{Channels: []CustomChannel{
		{Name: "Dateline (Xumo)", Category: "Crime", Type: "hls", URL: "u"},
		{Name: "Dateline (YouTube)", NextTo: "Dateline (Xumo)", Type: "youtube", URL: "u"},
		{Name: "Other", Category: "Crime", Type: "hls", URL: "u"},
	}}
	if _, err := c.numberCustom(cats); err != nil {
		t.Fatal(err)
	}
	if c.Channels[0].Number != "2598.1" || c.Channels[1].Number != "2598.2" || c.Channels[2].Number != "2599.1" {
		t.Errorf("numbers: %s %s %s", c.Channels[0].Number, c.Channels[1].Number, c.Channels[2].Number)
	}
	bad := &CustomConfig{Channels: []CustomChannel{{Name: "X", NextTo: "Nope", Type: "hls", URL: "u"}}}
	if _, err := bad.numberCustom(cats); err == nil {
		t.Error("want error for unknown next_to")
	}
}

func TestDefaultOfflineImageIsWritten(t *testing.T) {
	p := defaultOfflineImage()
	data, err := os.ReadFile(p)
	if err != nil || !bytes.HasPrefix(data, []byte{0xff, 0xd8, 0xff}) { // a JPEG
		t.Errorf("default offline image at %s: %v (%d bytes)", p, err, len(data))
	}
}
