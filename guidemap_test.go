package main

import (
	"bytes"
	"compress/gzip"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"
)

const mergedGuide = `<?xml version="1.0"?>
<tv>
  <channel id="10.1"><display-name>KGTV-DT</display-name></channel>
  <channel id="102.1"><display-name>abc 10 San Diego</display-name></channel>
  <channel id="2587.1"><display-name>Forensic Files</display-name></channel>
  <programme start="20261129030000 +0000" stop="20261129040000 +0000" channel="10.1">
    <title>World News Tonight</title>
  </programme>
  <programme start="20261129030000 +0000" stop="20261129040000 +0000" channel="2587.1">
    <title>Forensic Files</title>
  </programme>
</tv>
`

// A public guide that writes channel before start and stop.
const publicGuide = `<?xml version="1.0"?>
<tv>
  <channel id="pluto-ff"><display-name>Forensic Files</display-name></channel>
  <programme channel="pluto-ff" start="20261129030000 +0000" stop="20261129033000 +0000">
    <title>Forensic Files</title>
    <sub-title>Bad Blood</sub-title>
  </programme>
  <programme channel="other" start="20261129030000 +0000" stop="20261129033000 +0000">
    <title>Other</title>
  </programme>
</tv>
`

func countShows(xml, num string) int {
	return strings.Count(xml, `channel="`+num+`">`)
}

func TestGuideMapCopiesMergedChannel(t *testing.T) {
	out := string(applyGuideMap([]byte(mergedGuide), map[string]string{"102.1": "10.1"}, nil))
	if countShows(out, "102.1") != 1 || !strings.Contains(out, `channel="102.1">
    <title>World News Tonight</title>`) {
		t.Fatalf("102.1 did not get the 10.1 show:\n%s", out)
	}
	if countShows(out, "10.1") != 1 {
		t.Fatal("source channel lost its show")
	}
}

func TestGuideMapReplacesShowsFromExtraGuide(t *testing.T) {
	dir := t.TempDir()
	var gz bytes.Buffer
	zw := gzip.NewWriter(&gz)
	zw.Write([]byte(publicGuide))
	zw.Close()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.Write(gz.Bytes()) }))
	defer srv.Close()
	missing := filepath.Join(dir, "missing.xml")
	out := string(applyGuideMap([]byte(mergedGuide), map[string]string{"2587.1": "pluto-ff"}, []string{missing, srv.URL + "/g.xml.gz"}))
	if countShows(out, "2587.1") != 1 || !strings.Contains(out, "Bad Blood") {
		t.Fatalf("2587.1 shows not replaced:\n%s", out)
	}
	// Attributes rewritten to start, stop, channel order so fillGuideGaps sees the show.
	if !strings.Contains(out, `<programme start="20261129030000 +0000" stop="20261129033000 +0000" channel="2587.1">`) {
		t.Fatalf("attribute order not normalized:\n%s", out)
	}
	if strings.Contains(out, "Other") || strings.Contains(out, "pluto-ff") {
		t.Fatal("unmapped shows from the extra guide leaked in")
	}
	filled := string(fillGuideGaps([]byte(out), time.Date(2026, 11, 29, 3, 10, 0, 0, time.UTC)))
	if strings.Contains(filled, `start="20261129030000 +0000" stop="20261129040000 +0000" channel="2587.1"`) {
		t.Fatal("gap fill overlapped the copied show")
	}
}

func TestGuideMapUnknownSourceLeavesChannel(t *testing.T) {
	out := string(applyGuideMap([]byte(mergedGuide), map[string]string{"2587.1": "nope"}, nil))
	if out != mergedGuide {
		t.Fatal("guide changed for a source with no shows")
	}
}

func TestGuideTargetsByNumberAndName(t *testing.T) {
	names := map[string]string{dedupeKey("Forensic Files"): "2587.1"}
	got := guideTargets(map[string]string{"102.1": "10.1", "Forensic Files": "pluto-ff", "No Such": "x"}, names)
	if len(got) != 2 || got["102.1"] != "10.1" || got["2587.1"] != "pluto-ff" {
		t.Fatalf("targets = %v", got)
	}
}

func TestLoadGuideFile(t *testing.T) {
	p := filepath.Join(t.TempDir(), "g.xml")
	os.WriteFile(p, []byte(publicGuide), 0644)
	s, err := loadGuide(p)
	if err != nil || s != publicGuide {
		t.Fatalf("loadGuide = %v", err)
	}
}

func TestDropShows(t *testing.T) {
	in := `<tv>
  <programme start="20261129030000 +0000" stop="20261129040000 +0000" channel="1621.1">
    <title>Channel No Longer Available</title>
  </programme>
  <programme start="20261129040000 +0000" stop="20261129050000 +0000" channel="1621.1">
    <title>Aerial America</title>
  </programme>
</tv>`
	cfg := &Config{}
	for _, p := range defaultDropTitles {
		cfg.dropRE = append(cfg.dropRE, regexp.MustCompile("(?i)"+p))
	}
	out := string(dropShows([]byte(in), cfg.dropRE))
	if strings.Contains(out, "No Longer") || !strings.Contains(out, "Aerial America") {
		t.Fatalf("dropShows:\n%s", out)
	}
}
