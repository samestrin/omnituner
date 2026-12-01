package main

// Plex ends a live TV session when the current show in the guide ends. When
// a channel has no show listed for "now", Plex ends the session after five
// minutes ("This live TV session has ended"). fillGuideGaps makes sure every
// channel always has a show: gaps are filled with one-hour blocks named after
// the channel.

import (
	"fmt"
	"regexp"
	"sort"
	"strings"
	"time"
)

var (
	guideBehind = 2 * time.Hour      // filled window starts this far back
	guideAhead  = 7 * 24 * time.Hour // and reaches this far ahead
	minGap      = 5 * time.Minute    // shorter gaps are left alone
)

var lineupIDRE = regexp.MustCompile(`^\d+\.\d+$`)

var progTimesRE = regexp.MustCompile(`<programme start="([^"]+)" stop="([^"]+)" channel="([^"]+)"`)

func parseXMLTVTime(s string) (time.Time, bool) {
	for _, layout := range []string{"20060102150405 -0700", "20060102150405"} {
		if t, err := time.Parse(layout, strings.TrimSpace(s)); err == nil {
			return t, true
		}
	}
	return time.Time{}, false
}

type span struct{ from, to time.Time }

// fillGuideGaps adds filler programmes for every channel in the guide, for
// any gap of at least minGap between now-guideBehind and now+guideAhead.
func fillGuideGaps(xml []byte, now time.Time) []byte {
	s := string(xml)
	names := map[string]string{}
	var ids []string
	for _, m := range chanTagRE.FindAllStringSubmatch(s, -1) {
		if _, dup := names[m[1]]; dup || !lineupIDRE.MatchString(m[1]) {
			continue // only lineup channels (numbered); the provider guide also lists channels you do not carry
		}
		name := m[1]
		if d := displayNameRE.FindStringSubmatch(m[2]); d != nil {
			name = xmlUnescape(d[1])
		}
		names[m[1]] = name
		ids = append(ids, m[1])
	}
	busy := map[string][]span{}
	for _, m := range progTimesRE.FindAllStringSubmatch(s, -1) {
		a, ok1 := parseXMLTVTime(m[1])
		b, ok2 := parseXMLTVTime(m[2])
		if ok1 && ok2 && b.After(a) {
			busy[m[3]] = append(busy[m[3]], span{a, b})
		}
	}
	from := now.UTC().Add(-guideBehind).Truncate(time.Hour)
	to := now.UTC().Add(guideAhead)
	var out strings.Builder
	for _, id := range ids {
		spans := busy[id]
		sort.Slice(spans, func(i, j int) bool { return spans[i].from.Before(spans[j].from) })
		cur := from
		for _, sp := range append(spans, span{to, to}) {
			if sp.from.After(cur) && sp.from.Sub(cur) >= minGap {
				writeFiller(&out, id, names[id], cur, minTime(sp.from, to))
			}
			if sp.to.After(cur) {
				cur = sp.to
			}
			if !cur.Before(to) {
				break
			}
		}
	}
	if out.Len() == 0 {
		return xml
	}
	return insertXMLTV(xml, "", out.String())
}

// writeFiller fills [a, b) with blocks that end on the hour, at most an hour long.
func writeFiller(out *strings.Builder, id, name string, a, b time.Time) {
	title := xmlEscape(name)
	for a.Before(b) {
		end := a.Truncate(time.Hour).Add(time.Hour)
		if end.After(b) {
			end = b
		}
		fmt.Fprintf(out, "  <programme start=\"%s\" stop=\"%s\" channel=\"%s\">\n    <title>%s</title>\n  </programme>\n",
			a.Format(xmltvTime), end.Format(xmltvTime), id, title)
		a = end
	}
}

func minTime(a, b time.Time) time.Time {
	if a.Before(b) {
		return a
	}
	return b
}
