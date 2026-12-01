package main

import (
	"encoding/json"
	"net/http/httptest"
	"regexp"
	"strings"
	"testing"
)

func testRelay() *Relay {
	r := &Relay{
		cfg:    Config{TunerCount: 3, DeviceID: "ABCD1234"},
		health: newHealth(),
		chans: map[string]*Channel{
			"200163534": {ID: "200163534", Name: "US: FOX News", TvgID: "foxnews.us", MTA: "101.1"},
			"200163533": {ID: "200163533", Name: "US: CNN", TvgID: "8249", MTA: "102.1"},
			"400124878": {ID: "400124878", Name: "US: FOX NEWS HD", TvgID: "", MTA: "103.1"},
			"500000001": {ID: "500000001", Name: "UFC PPV Prelims", TvgID: "", MTA: "104.1"},
			"500000002": {ID: "500000002", Name: "ESPN dup", TvgID: "foxnews.us", MTA: "110.1"},
		},
	}
	return r
}

func TestParseM3UReadsTvgID(t *testing.T) {
	body := `#EXTM3U
#EXTINF:-1 tvg-id="foxnews.us" tvg-name="US: FOX News" group-title="US News",US: FOX News
https://streams.example.com/x/y/200163534
#EXTINF:-1 tvg-id="" tvg-name="US: FOX NEWS HD",US: FOX NEWS HD
https://streams.example.com/x/y/400124878
`
	got := parseM3U(body)
	if len(got) != 2 {
		t.Fatalf("want 2 channels, got %d", len(got))
	}
	if got[0].TvgID != "foxnews.us" || got[0].ID != "200163534" || got[0].Name != "US: FOX News" {
		t.Errorf("bad first channel: %+v", got[0])
	}
	if got[1].TvgID != "" || got[1].ID != "400124878" {
		t.Errorf("bad second channel: %+v", got[1])
	}
}

func TestRewriteEPG(t *testing.T) {
	xml := `<tv>
  <channel id="foxnews.us">
    <display-name>US: FOX News</display-name>
  </channel>
  <channel id="8249">
    <display-name>US: CNN</display-name>
  </channel>
  <channel id="UFC PPV Prelims">
    <display-name>UFC PPV Prelims</display-name>
  </channel>
  <channel id="US: UFC PPV PRELIMS HD">
    <display-name>other feed name</display-name>
  </channel>
  <channel id="US: CNN HD">
    <display-name>cleaned-name match</display-name>
  </channel>
  <channel id="unknown.us">
    <display-name>Nope</display-name>
  </channel>
  <programme start="x" stop="y" channel="foxnews.us"><title>A</title></programme>
  <programme start="x" stop="y" channel="8249"><title>B</title></programme>
  <programme start="x" stop="y" channel="UFC PPV Prelims"><title>C</title></programme>
  <programme start="x" stop="y" channel="unknown.us"><title>D</title></programme>
</tv>`
	out := string(testRelay().rewriteEPG(xml))
	for _, want := range []string{
		"<channel id=\"101.1\">\n    <display-name>US: FOX News</display-name>\n    <display-name>101.1</display-name>\n  </channel>", // tvg-id match; lowest MTA wins over 110.1; name stays first
		"<channel id=\"102.1\">\n    <display-name>US: CNN</display-name>\n    <display-name>102.1</display-name>",                    // numeric tvg-id
		"<channel id=\"104.1\">\n    <display-name>UFC PPV Prelims</display-name>\n    <display-name>104.1</display-name>",            // name fallback
		`<channel id="unknown.us">`, // unmatched left alone
		`channel="101.1"><title>A`,
		`channel="102.1"><title>B`,
		`channel="104.1"><title>C`,
		`channel="unknown.us"><title>D`,
	} {
		if !strings.Contains(out, want) {
			t.Errorf("missing %q in:\n%s", want, out)
		}
	}
	// Cleaned-name fallback: "US: CNN HD" -> CNN would be 102.1, but 102.1 is
	// already claimed by the exact "8249" match, so it stays unmapped. The
	// same goes for the UFC feed (104.1 taken by the exact name match).
	if strings.Count(out, `<channel id="102.1">`) != 1 || strings.Count(out, `<channel id="104.1">`) != 1 {
		t.Errorf("a number was used by two guide channels:\n%s", out)
	}
	if !strings.Contains(out, `<channel id="US: CNN HD">`) {
		t.Errorf("fallback must not steal a claimed number")
	}
	// 110.1 shares a tvg-id with 101.1: it gets no shows, only a stub entry
	// so Plex still shows its name.
	if strings.Contains(out, `channel="110.1"`) || !strings.Contains(out, `<channel id="110.1">`) {
		t.Errorf("110.1 must be a stub without programmes:\n%s", out)
	}
}

func TestDiscover(t *testing.T) {
	req := httptest.NewRequest("GET", "http://203.0.113.5:8480/discover.json", nil)
	w := httptest.NewRecorder()
	testRelay().discover(w, req)
	var got map[string]any
	if err := json.Unmarshal(w.Body.Bytes(), &got); err != nil {
		t.Fatal(err)
	}
	if got["DeviceID"] != "ABCD1234" || got["TunerCount"] != float64(3) {
		t.Errorf("bad device fields: %v", got)
	}
	if got["BaseURL"] != "http://203.0.113.5:8480" || got["LineupURL"] != "http://203.0.113.5:8480/lineup.json" {
		t.Errorf("bad urls: %v", got)
	}
}

func TestLineup(t *testing.T) {
	req := httptest.NewRequest("GET", "http://203.0.113.5:8480/lineup.json", nil)
	w := httptest.NewRecorder()
	testRelay().lineup(w, req)
	var got []lineupEntry
	if err := json.Unmarshal(w.Body.Bytes(), &got); err != nil {
		t.Fatal(err)
	}
	if len(got) != 5 {
		t.Fatalf("want 5 entries, got %d", len(got))
	}
	want := lineupEntry{GuideNumber: "101.1", GuideName: "US: FOX News", URL: "http://203.0.113.5:8480/ch/200163534"}
	if got[0] != want {
		t.Errorf("first entry = %+v, want %+v", got[0], want)
	}
	if got[4].GuideNumber != "110.1" {
		t.Errorf("not sorted by MTA: last = %+v", got[4])
	}
}

func TestLineupStatus(t *testing.T) {
	w := httptest.NewRecorder()
	testRelay().lineupStatus(w, httptest.NewRequest("GET", "/lineup_status.json", nil))
	if !strings.Contains(w.Body.String(), `"ScanInProgress":0`) {
		t.Errorf("bad status: %s", w.Body.String())
	}
}

func TestMergeOTA(t *testing.T) {
	base := []byte(`<tv>
  <channel id="304.1"><display-name>US: FOX News</display-name></channel>
  <programme start="a" stop="b" channel="304.1"><title>IPTV</title></programme>
</tv>`)
	extra := `<tv>
  <channel id="I100093.json.schedulesdirect.org">
    <display-name>KFMB-DT3</display-name>
    <display-name>8_3</display-name>
  </channel>
  <channel id="I999.json.schedulesdirect.org">
    <display-name>NO-NUMBER</display-name>
  </channel>
  <programme start="c" stop="d" channel="I100093.json.schedulesdirect.org">
    <title>OTA show</title>
  </programme>
  <programme start="e" stop="f" channel="I999.json.schedulesdirect.org"><title>dropped</title></programme>
</tv>`
	out := string(mergeOTA(base, extra, nil))
	for _, want := range []string{
		`<channel id="8.3">`,
		`<display-name>KFMB-DT3</display-name>`,
		`<display-name>8.3</display-name>`,
		`channel="8.3">`,
		`<title>OTA show</title>`,
		`<title>IPTV</title>`,
	} {
		if !strings.Contains(out, want) {
			t.Errorf("missing %q in:\n%s", want, out)
		}
	}
	for _, bad := range []string{"schedulesdirect.org", "NO-NUMBER", "dropped"} {
		if strings.Contains(out, bad) {
			t.Errorf("unexpected %q in output", bad)
		}
	}
	if strings.Index(out, `<channel id="8.3">`) > strings.Index(out, "<programme") {
		t.Errorf("OTA channel must come before the first programme")
	}
	if !strings.HasSuffix(strings.TrimSpace(out), "</tv>") {
		t.Errorf("output must end with </tv>")
	}
}

func TestRewriteEPGCleanedNameFallback(t *testing.T) {
	r := &Relay{chans: map[string]*Channel{
		"1": {ID: "1", Name: "USA  NESN PLUS HD", MTA: "385.1"},
	}}
	xml := `<tv>
  <channel id="US: NESN PLUS">
    <display-name>US: NESN PLUS</display-name>
  </channel>
  <programme start="a" stop="b" channel="US: NESN PLUS"><title>X</title></programme>
</tv>`
	out := string(r.rewriteEPG(xml))
	if !strings.Contains(out, `<channel id="385.1">`) || !strings.Contains(out, `channel="385.1"><title>X`) {
		t.Errorf("cleaned-name match failed:\n%s", out)
	}
}

func TestMergeOTAPrefersFullPowerAndUsesCallSignLogos(t *testing.T) {
	base := []byte("<tv>\n</tv>")
	extra := `<tv>
  <channel id="I113566.json.schedulesdirect.org">
    <display-name>KZSD-LD</display-name>
    <display-name>10_1</display-name>
  </channel>
  <channel id="I20377.json.schedulesdirect.org">
    <display-name>KGTV-DT</display-name>
    <display-name>10_1</display-name>
    <icon src="https://logos.json.schedulesdirect.org/stationLogos/s28708_dark_360w_270h.png?v=abc" width="360" height="270" />
  </channel>
  <programme start="a" stop="b" channel="I113566.json.schedulesdirect.org"><title>low power show</title></programme>
  <programme start="c" stop="d" channel="I20377.json.schedulesdirect.org"><title>ABC show</title></programme>
</tv>`
	logos := map[string]string{"KGTVDT": "https://provider-static.plex.tv/d/abc.png"}
	out := string(mergeOTA(base, extra, logos))
	if strings.Count(out, `<channel id="10.1">`) != 1 {
		t.Fatalf("want exactly one 10.1:\n%s", out)
	}
	if !strings.Contains(out, "KGTV-DT") || strings.Contains(out, "KZSD-LD") {
		t.Errorf("full-power KGTV must win 10.1:\n%s", out)
	}
	if !strings.Contains(out, "ABC show") || strings.Contains(out, "low power show") {
		t.Errorf("programmes must follow the chosen station:\n%s", out)
	}
	if !strings.Contains(out, `<icon src="https://provider-static.plex.tv/d/abc.png" />`) || strings.Contains(out, "schedulesdirect.org") {
		t.Errorf("Schedules Direct logo not replaced by the call-sign logo:\n%s", out)
	}
}

func TestRewriteEPGDoubleEscapedNames(t *testing.T) {
	r := &Relay{chans: map[string]*Channel{
		"1": {ID: "1", Name: "USA  HEROS & ICONS", MTA: "817.1"},
		"2": {ID: "2", Name: "US KTVK 3TV Arizona's Family", MTA: "708.1"},
	}}
	xml := `<tv>
  <channel id="USA  HEROS &amp;amp; ICONS">
    <display-name>USA  HEROS &amp;amp; ICONS</display-name>
  </channel>
  <channel id="US KTVK 3TV Arizona&amp;#039;s Family">
    <display-name>x</display-name>
  </channel>
  <programme start="a" stop="b" channel="USA  HEROS &amp;amp; ICONS"><title>H</title></programme>
</tv>`
	out := string(r.rewriteEPG(xml))
	for _, want := range []string{`<channel id="817.1">`, `<channel id="708.1">`, `channel="817.1"><title>H`} {
		if !strings.Contains(out, want) {
			t.Errorf("missing %q in:\n%s", want, out)
		}
	}
}

func TestDisplayNameStrip(t *testing.T) {
	cfg := &Config{stripRE: []*regexp.Regexp{regexp.MustCompile(`(?i)^\(PLUTO USA\)\s*`)}}
	if got := cfg.displayName("(PLUTO USA) Pluto TV Anime"); got != "Pluto TV Anime" {
		t.Errorf("got %q", got)
	}
	if got := cfg.displayName("(PLUTO USA) "); got != "(PLUTO USA) " {
		t.Errorf("a name that would become empty must stay, got %q", got)
	}
}

func TestRewriteEPGCleansDisplayNames(t *testing.T) {
	r := &Relay{
		cfg:   Config{stripRE: []*regexp.Regexp{regexp.MustCompile(`(?i)^\(PLUTO USA\)\s*`)}},
		chans: map[string]*Channel{"1": {ID: "1", Name: "(PLUTO USA) Pluto TV Anime", MTA: "1551.1"}},
	}
	out := string(r.rewriteEPG("<tv>\n  <channel id=\"(PLUTO USA) Pluto TV Anime\">\n    <display-name>(PLUTO USA) Pluto TV Anime</display-name>\n  </channel>\n</tv>"))
	if !strings.Contains(out, "<display-name>Pluto TV Anime</display-name>") || strings.Contains(out, "<display-name>(PLUTO") {
		t.Errorf("display name not cleaned:\n%s", out)
	}
}
