package main

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

const secret = "SECRETKEY123"

// statusRelay is a relay whose every URL holds a secret marker.
func statusRelay(t *testing.T) *Relay {
	t.Helper()
	cfg := Config{
		Subscriptions: []Upstream{
			{Name: "a", M3U: "http://p1/" + secret + "/list.m3u", StreamBase: "http://p1/" + secret, MaxStreams: 2, EPGURL: "http://p1/" + secret + "/epg.xml"},
			{Name: "b", M3U: "http://p2/" + secret + ".m3u", MaxStreams: 1},
		},
		EPGURL:    "http://guide/" + secret,
		Translate: &TranslateConfig{STTURL: "http://stt/" + secret, LLMURL: "http://llm/" + secret, LLMModel: secret, sttKey: secret, llmKey: secret},
		Custom:    &CustomConfig{Channels: []CustomChannel{{Number: "900.1", Name: "Web One", Type: "hls", URL: "http://cdn/" + secret + "/x.m3u8", Category: "News"}}},
	}
	news := &Channel{ID: "7", Name: "News & More", MTA: "201.1", Category: "News", Logo: "https://logo/x.png",
		Sources: []Source{{Sub: "a", ID: "7", URL: "http://p1/" + secret + "/7"}, {Sub: "b", ID: "77", URL: "http://p2/" + secret + "/77"}}}
	solo := &Channel{ID: "8", Name: "Solo", MTA: "101.1", Category: "Locals",
		Sources: []Source{{Sub: "b", ID: "8", URL: "http://p2/" + secret + "/8"}}}
	r := &Relay{cfg: cfg, health: newHealth(), slots: newSlots(cfg.Subscriptions...), chans: map[string]*Channel{"7": news, "8": solo}}
	u, _ := parseProxy("http://user:" + secret + "@proxy:8888")
	setProxy(u)
	t.Cleanup(func() { setProxy(nil) })
	return r
}

func getStatus(t *testing.T, r *Relay) (statusData, string) {
	t.Helper()
	rec := httptest.NewRecorder()
	r.statusJSON(rec, httptest.NewRequest("GET", "/status.json", nil))
	body := rec.Body.String()
	var d statusData
	if err := json.Unmarshal([]byte(body), &d); err != nil {
		t.Fatalf("bad JSON: %v\n%s", err, body)
	}
	return d, body
}

func TestStatusNoSecrets(t *testing.T) {
	r := statusRelay(t)
	_, body := getStatus(t, r)
	rec := httptest.NewRecorder()
	statusPage(rec, httptest.NewRequest("GET", "/", nil))
	for name, s := range map[string]string{"/status.json": body, "/": rec.Body.String()} {
		if strings.Contains(s, secret) {
			t.Errorf("%s shows a secret", name)
		}
		for _, bad := range []string{"m3u\"", "stream_base", "epg_url", "proxy:8888"} {
			if strings.Contains(s, bad) {
				t.Errorf("%s contains %q", name, bad)
			}
		}
	}
}

func TestStatusContent(t *testing.T) {
	r := statusRelay(t)
	r.health.mark("b", false, 1)
	r.slots.take("a")
	d, _ := getStatus(t, r)

	if len(d.Subscriptions) != 2 || d.Subscriptions[0].Name != "a" || d.Subscriptions[0].InUse != 1 || d.Subscriptions[0].Max != 2 {
		t.Errorf("subscriptions: %+v", d.Subscriptions)
	}
	if !d.Subscriptions[1].Down || d.Subscriptions[1].Fails != 1 {
		t.Errorf("b should be down with 1 failure: %+v", d.Subscriptions[1])
	}
	if len(d.Channels) != 2 || d.Channels[0].Number != "101.1" {
		t.Fatalf("channels in number order: %+v", d.Channels)
	}
	news := d.Channels[1]
	if len(news.Sources) != 2 || news.Sources[0].Down || !news.Sources[1].Down {
		t.Errorf("sources with health: %+v", news.Sources)
	}
	if news.Guide != "none" {
		t.Errorf("guide before it is built: %q", news.Guide)
	}
	if !d.Proxy || d.GuideBuilt != nil || d.LineupRefresh != nil {
		t.Errorf("meta: proxy %v guide %v lineup %v", d.Proxy, d.GuideBuilt, d.LineupRefresh)
	}
	if len(d.Web) != 1 || d.Web[0].Type != "hls" || d.Web[0].Playing {
		t.Errorf("web channels: %+v", d.Web)
	}
	if d.Sessions == nil || len(d.Sessions) != 0 {
		t.Errorf("sessions: %+v", d.Sessions)
	}
}

func TestStatusSessions(t *testing.T) {
	r := statusRelay(t)
	cw, end := session("t", "10.0.0.9:1", httptest.NewRecorder())
	untrack := trackSession(cw, liveSession{Kind: "web", ID: "900.1", Number: "900.1", Name: "Web One", Client: "10.0.0.9:1"})
	cw.setSource("live")
	cw.Write(make([]byte, 2_000_000))
	d, _ := getStatus(t, r)
	if len(d.Sessions) != 1 || d.Sessions[0].Source != "live" || d.Sessions[0].SentMB != 2 {
		t.Fatalf("sessions: %+v", d.Sessions)
	}
	if !d.Web[0].Playing {
		t.Error("web channel not marked playing")
	}
	untrack()
	end("client closed")
	if d, _ := getStatus(t, r); len(d.Sessions) != 0 {
		t.Errorf("session left after its end: %+v", d.Sessions)
	}
}

// A real Plex request: the session appears while the stream runs, shows its
// source, and is gone after the client leaves.
func TestStatusSessionDuringStream(t *testing.T) {
	// Enough bytes to fill the server's write buffer, so Plex gets headers.
	r := remuxRelay(scriptFFmpeg(t, "head -c 200000 /dev/zero; exec sleep 30"), 1, 1)
	r.chans["7"].MTA = "7.1"
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) { r.streamChannel(w, req, "7") }))
	defer srv.Close()
	resp, err := http.Get(srv.URL)
	if err != nil {
		t.Fatal(err)
	}
	buf := make([]byte, 1)
	io.ReadFull(resp.Body, buf)
	var s []liveSession
	waitFor(func() bool { s = sessionList(); return len(s) == 1 && s[0].Source == "a" })
	if len(s) != 1 || s[0].Source != "a" || s[0].Number != "7.1" {
		t.Fatalf("while playing: %+v", s)
	}
	resp.Body.Close()
	if !waitFor(func() bool { return len(sessionList()) == 0 }) {
		t.Fatalf("session still listed after the client left: %+v", sessionList())
	}
}

func TestSummarizeGuide(t *testing.T) {
	now := time.Date(2026, 12, 1, 20, 30, 0, 0, time.UTC)
	ts := func(h int) string { return now.Truncate(time.Hour).Add(time.Duration(h) * time.Hour).Format(xmltvTime) }
	prog := func(ch, a, b, title string) string {
		return `<programme start="` + a + `" stop="` + b + `" channel="` + ch + `">` + "\n    <title>" + title + "</title>\n  </programme>"
	}
	xml := "<tv>\n" +
		"  <channel id=\"201.1\">\n    <display-name>News &amp; More</display-name>\n    <display-name>201.1</display-name>\n  </channel>\n" +
		"  <channel id=\"101.1\">\n    <display-name>Solo</display-name>\n  </channel>\n" +
		"  <channel id=\"espn.us\">\n    <display-name>ESPN</display-name>\n  </channel>\n" +
		"  " + prog("201.1", ts(-1), ts(0), "Old Show") + "\n" +
		"  " + prog("201.1", ts(0), ts(1), "Evening &amp; News") + "\n" +
		"  " + prog("201.1", ts(1), ts(2), "Late Show") + "\n" +
		"  " + prog("201.1", ts(30), ts(31), "Far Ahead") + "\n" +
		"  " + prog("101.1", ts(0), ts(1), "Solo") + "\n" +
		"  " + prog("espn.us", ts(0), ts(1), "Not In Lineup") + "\n</tv>"
	g := summarizeGuide([]byte(xml), now)
	if n := len(g.Shows["201.1"]); n != 2 {
		t.Errorf("201.1: %d shows, want 2 (now and next, not past or past a day)", n)
	}
	if g.Filler["201.1"] || !g.Filler["101.1"] {
		t.Errorf("filler: %v", g.Filler)
	}
	if _, ok := g.Shows["espn.us"]; ok {
		t.Error("a guide channel outside the lineup was kept")
	}

	r := statusRelay(t)
	r.epgCache.guide = g
	d := r.statusData(now)
	news, solo := d.Channels[1], d.Channels[0]
	if news.Guide != "shows" || news.Now != "Evening & News" || len(news.Next) != 1 || news.Next[0].Title != "Late Show" {
		t.Errorf("news guide: %+v", news)
	}
	if solo.Guide != "filler" {
		t.Errorf("solo guide %q, want filler", solo.Guide)
	}
	if d.GuideBuilt == nil {
		t.Error("guide time missing")
	}
}

func TestSlotsUsage(t *testing.T) {
	s := newSlots(Upstream{Name: "a", MaxStreams: 2}, Upstream{Name: "b", MaxStreams: 1})
	s.take("a")
	s.take("a")
	s.take("b")
	s.give("b")
	u := s.usage()
	if u["a"] != [2]int{2, 2} || u["b"] != [2]int{0, 1} {
		t.Fatalf("usage %v", u)
	}
}

func TestStatusPage(t *testing.T) {
	rec := httptest.NewRecorder()
	statusPage(rec, httptest.NewRequest("GET", "/", nil))
	if ct := rec.Header().Get("Content-Type"); !strings.HasPrefix(ct, "text/html") {
		t.Errorf("content type %q", ct)
	}
	if rec.Header().Get("Content-Security-Policy") == "" {
		t.Error("no Content-Security-Policy")
	}
	page := rec.Body.String()
	for _, bad := range []string{"innerHTML", "outerHTML", "insertAdjacentHTML", "document.write", "eval(", "new Function", "<script src", "<link"} {
		if strings.Contains(page, bad) {
			t.Errorf("page contains %q: provider text must only be set with textContent, and the page loads nothing from outside", bad)
		}
	}
	rec = httptest.NewRecorder()
	statusPage(rec, httptest.NewRequest("GET", "/nope", nil))
	if rec.Code != http.StatusNotFound {
		t.Errorf("/nope: %d, want 404", rec.Code)
	}
}
