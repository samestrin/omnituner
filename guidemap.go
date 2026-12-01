package main

// guide_map gives a channel the shows of another guide channel. Use it when
// the playlist guide has nothing for a channel but another guide does: an
// IPTV local that is the same station as an antenna channel ("102.1" ->
// "10.1"), or a free streaming channel listed in a public XMLTV guide
// (guides). Keys are lineup numbers or channel names; values are guide
// channel ids, looked up first in the merged guide, then in each of guides.
// A mapped channel's own shows are replaced; a source with no shows changes
// nothing.

import (
	"bytes"
	"compress/gzip"
	"fmt"
	"io"
	"log"
	"os"
	"regexp"
	"strings"
	"sync"
	"time"
)

const guideCacheTTL = 3 * time.Hour

var (
	progOpenRE  = regexp.MustCompile(`^<programme\b[^>]*>`)
	progStartRE = regexp.MustCompile(`\bstart="([^"]*)"`)
	progStopRE  = regexp.MustCompile(`\bstop="([^"]*)"`)
)

type guideCache struct {
	mu   sync.Mutex
	body map[string]string
	at   map[string]time.Time
}

var extraGuides = &guideCache{body: map[string]string{}, at: map[string]time.Time{}}

// get returns a guide (URL or file; gzip is unpacked), cached for
// guideCacheTTL. On a failed refresh the old copy is used.
func (c *guideCache) get(src string) (string, error) {
	c.mu.Lock()
	old, at := c.body[src], c.at[src]
	c.mu.Unlock()
	if old != "" && time.Since(at) < guideCacheTTL {
		return old, nil
	}
	s, err := loadGuide(src)
	if err != nil {
		if old != "" {
			return old, nil
		}
		return "", err
	}
	c.mu.Lock()
	c.body[src], c.at[src] = s, time.Now()
	c.mu.Unlock()
	return s, nil
}

func loadGuide(src string) (string, error) {
	var raw []byte
	var err error
	if strings.HasPrefix(src, "http://") || strings.HasPrefix(src, "https://") {
		resp, e := httpClient.Get(src)
		if e != nil {
			return "", e
		}
		defer resp.Body.Close()
		if resp.StatusCode != 200 {
			return "", fmt.Errorf("status %d", resp.StatusCode)
		}
		raw, err = io.ReadAll(io.LimitReader(resp.Body, 64<<20))
	} else {
		raw, err = os.ReadFile(src)
	}
	if err != nil {
		return "", err
	}
	if len(raw) > 2 && raw[0] == 0x1f && raw[1] == 0x8b {
		zr, err := gzip.NewReader(bytes.NewReader(raw))
		if err != nil {
			return "", err
		}
		raw, err = io.ReadAll(io.LimitReader(zr, 128<<20))
		if err != nil {
			return "", err
		}
	}
	return string(raw), nil
}

// guideTargets resolves guide_map keys (number or channel name) to lineup
// numbers. names maps dedupeKey(channel name) to its number.
func guideTargets(gm map[string]string, names map[string]string) map[string]string {
	out := map[string]string{}
	for k, src := range gm {
		num := k
		if !lineupIDRE.MatchString(k) {
			var ok bool
			if num, ok = names[dedupeKey(k)]; !ok {
				log.Printf("guide_map %q: no channel with that name (skipped)", k)
				continue
			}
		}
		out[num] = src
	}
	return out
}

// showsByChannel returns the programme blocks in xml for the wanted guide
// channel ids, keyed by id, in one pass.
func showsByChannel(xml string, want map[string]bool) map[string][]string {
	out := map[string][]string{}
	for _, p := range progBlockRE.FindAllString(xml, -1) {
		if m := progIDRE.FindStringSubmatch(progOpenRE.FindString(p)); m != nil {
			if id := xmlUnescape(m[1]); want[id] {
				out[id] = append(out[id], p)
			}
		}
	}
	return out
}

// retarget sets a programme's channel to num, with the attributes in start,
// stop, channel order (fillGuideGaps reads them in that order).
func retarget(p, num string) (string, bool) {
	open := progOpenRE.FindString(p)
	a, b := progStartRE.FindStringSubmatch(open), progStopRE.FindStringSubmatch(open)
	if a == nil || b == nil {
		return "", false
	}
	return `<programme start="` + a[1] + `" stop="` + b[1] + `" channel="` + num + `">` + p[len(open):], true
}

// applyGuideMap replaces the shows of each mapped channel (number -> guide
// channel id) with the shows of the source channel.
func applyGuideMap(xml []byte, targets map[string]string, guides []string) []byte {
	if len(targets) == 0 {
		return xml
	}
	s := string(xml)
	want := map[string]bool{}
	for _, id := range targets {
		want[id] = true
	}
	found := showsByChannel(s, want)
	for id := range found {
		delete(want, id)
	}
	for _, g := range guides { // only when the merged guide lacks a source
		if len(want) == 0 {
			break
		}
		t, err := extraGuides.get(g)
		if err != nil {
			log.Printf("guide %s: %v (skipped)", g, err)
			continue
		}
		for id, progs := range showsByChannel(t, want) {
			found[id] = progs
			delete(want, id)
		}
	}
	copied := map[string][]string{}
	for num, id := range targets {
		for _, p := range found[id] {
			if q, ok := retarget(p, num); ok {
				copied[num] = append(copied[num], q)
			}
		}
		if len(copied[num]) == 0 {
			log.Printf("guide_map %s: guide channel %q has no shows (left as is)", num, id)
		}
	}
	if len(copied) == 0 {
		return xml
	}
	s = progBlockRE.ReplaceAllStringFunc(s, func(p string) string {
		if m := progIDRE.FindStringSubmatch(progOpenRE.FindString(p)); m != nil && copied[m[1]] != nil {
			return ""
		}
		return p
	})
	var add strings.Builder
	for _, progs := range copied {
		for _, p := range progs {
			add.WriteString("  " + p + "\n")
		}
	}
	return insertXMLTV([]byte(s), "", add.String())
}

// defaultDropTitles are guide titles that only say a channel has no listing.
var defaultDropTitles = []string{`^channel no longer available$`} // compiled case-insensitive

var progTitleRE = regexp.MustCompile(`<title[^>]*>([^<]*)</title>`)

// dropShows removes programmes whose title matches one of res, so the
// channel's own name fills the gap instead of a wrong "not available".
func dropShows(xml []byte, res []*regexp.Regexp) []byte {
	if len(res) == 0 {
		return xml
	}
	return progBlockRE.ReplaceAllFunc(xml, func(p []byte) []byte {
		if m := progTitleRE.FindSubmatch(p); m != nil {
			t := xmlUnescape(string(m[1]))
			for _, re := range res {
				if re.MatchString(t) {
					return nil
				}
			}
		}
		return p
	})
}
