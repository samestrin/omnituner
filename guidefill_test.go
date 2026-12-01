package main

import (
	"encoding/xml"
	"strings"
	"testing"
	"time"
)

func TestFillGuideGaps(t *testing.T) {
	now := time.Date(2026, 11, 29, 1, 10, 0, 0, time.UTC)
	in := `<tv>
  <channel id="700.1"><display-name>9Life &amp; More</display-name><display-name>700.1</display-name></channel>
  <channel id="260.1"><display-name>FOX News</display-name></channel>
  <channel id="unmatched.us"><display-name>Not in lineup</display-name></channel>
  <programme start="20261128183000 +0000" stop="20261128193000 +0000" channel="700.1"><title>Old show</title></programme>
  <programme start="20261129003000 +0000" stop="20261129023000 +0000" channel="260.1"><title>Now on FOX</title></programme>
</tv>`
	out := string(fillGuideGaps([]byte(in), now))
	var tv struct {
		Progs []struct {
			Start   string `xml:"start,attr"`
			Stop    string `xml:"stop,attr"`
			Channel string `xml:"channel,attr"`
			Title   string `xml:"title"`
		} `xml:"programme"`
	}
	if err := xml.Unmarshal([]byte(out), &tv); err != nil {
		t.Fatalf("invalid XML: %v", err)
	}
	airing := map[string]string{}
	for _, p := range tv.Progs {
		a, _ := parseXMLTVTime(p.Start)
		b, _ := parseXMLTVTime(p.Stop)
		if !now.Before(a) && now.Before(b) {
			if prev, dup := airing[p.Channel]; dup {
				t.Errorf("%s has two shows now: %q and %q", p.Channel, prev, p.Title)
			}
			airing[p.Channel] = p.Title
		}
	}
	if airing["700.1"] != "9Life & More" {
		t.Errorf("700.1 now = %q, want a filler block named after the channel", airing["700.1"])
	}
	if strings.Contains(out, `channel="unmatched.us"`) {
		t.Error("channels outside the lineup must not get filler")
	}
	if airing["260.1"] != "Now on FOX" {
		t.Errorf("real show must stay: 260.1 now = %q", airing["260.1"])
	}
	if !strings.Contains(out, `stop="20261129003000 +0000" channel="260.1"`) {
		t.Errorf("gap before the real FOX show must be filled up to its start:\n%s", out)
	}
	last := tv.Progs[len(tv.Progs)-1]
	if e, _ := parseXMLTVTime(last.Stop); e.Before(now.Add(6 * 24 * time.Hour)) {
		t.Errorf("filler must reach about 7 days ahead, last stop %s", last.Stop)
	}
}

func TestFillGuideGapsLeavesFullGuideAlone(t *testing.T) {
	now := time.Date(2026, 11, 29, 1, 0, 0, 0, time.UTC)
	start := now.Add(-3 * time.Hour)
	var b strings.Builder
	b.WriteString(`<tv><channel id="1.1"><display-name>X</display-name></channel>`)
	for t0 := start; t0.Before(now.Add(8 * 24 * time.Hour)); t0 = t0.Add(time.Hour) {
		b.WriteString(`<programme start="` + t0.Format(xmltvTime) + `" stop="` + t0.Add(time.Hour).Format(xmltvTime) + `" channel="1.1"><title>Real</title></programme>`)
	}
	b.WriteString(`</tv>`)
	if out := string(fillGuideGaps([]byte(b.String()), now)); out != b.String() {
		t.Error("a channel with a full guide must not get filler")
	}
}
