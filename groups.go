package main

import (
	_ "embed"
	"encoding/json"
	"regexp"
	"sort"
	"strconv"
	"strings"
)

// Category is a block of channel numbers for one type of channel. A channel
// joins the first category whose Keywords match its name; if none match, the
// first category whose Groups contains its m3u group-title; else the
// "Entertainment" category.
type Category struct {
	Name     string   `json:"name"`
	Start    int      `json:"start"` // first major number in the block
	End      int      `json:"end"`   // last major number in the block
	Keywords []string `json:"keywords"`
	Groups   []string `json:"groups"`

	re *regexp.Regexp
}

const defaultCategory = "Entertainment"

// Default rules ship in rules.default.json, embedded in the binary.
// config.json can replace "categories" and "same_network".
//
//go:embed rules.default.json
var defaultRulesJSON []byte

type rules struct {
	Categories   []Category        `json:"categories"`
	SameNetwork  map[string]string `json:"same_network"`
	DisplayStrip []string          `json:"display_strip"`
}

var defaultRules = func() rules {
	var r rules
	if err := json.Unmarshal(defaultRulesJSON, &r); err != nil {
		panic("rules.default.json: " + err.Error())
	}
	return r
}()

var defaultCategories = defaultRules.Categories

func compileCategories(cats []Category) []Category {
	out := make([]Category, len(cats))
	copy(out, cats)
	for i := range out {
		if len(out[i].Keywords) == 0 {
			continue
		}
		q := make([]string, len(out[i].Keywords))
		for j, k := range out[i].Keywords {
			q[j] = regexp.QuoteMeta(strings.ToUpper(k))
		}
		// Word boundaries so "NBC" does not match "CNBC"; a trailing number is
		// allowed so "ABC13" and "ESPN2" still match.
		out[i].re = regexp.MustCompile(`(^|[^A-Z0-9])(` + strings.Join(q, "|") + `)[0-9]*([^A-Z0-9]|$)`)
	}
	return out
}

// classify returns the category name for a channel.
func classify(c Channel, cats []Category) string {
	name := strings.ToUpper(c.Name)
	for _, cat := range cats {
		if cat.re != nil && cat.re.MatchString(name) {
			return cat.Name
		}
	}
	for _, cat := range cats {
		for _, g := range cat.Groups {
			if g == c.Group {
				return cat.Name
			}
		}
	}
	return defaultCategory
}

var (
	namePrefixRE = regexp.MustCompile(`^(\(?USA?\)?\s*[:\-]?\s*((F?HD|UHD)\s*:)?\s*)`)
	parenRE      = regexp.MustCompile(`\([^)]*\)`)
	nameJunkRE   = regexp.MustCompile(`\b(HD|FHD|UHD|SD|4K|1080|EAST|WEST|CHANNEL|NETWORK|TV|THE)\b`)
	trailOneRE   = regexp.MustCompile(`\s1$`)
	nonAlnumRE   = regexp.MustCompile(`[^A-Z0-9]+`)
)

// sameNetwork maps keys of renamed or alternate network names to one key
// (config "same_network", default from rules.default.json).
var sameNetwork = defaultRules.SameNetwork

// dedupeKey normalizes a channel name so feeds of the same network compare
// equal: "USA  FOX NEWS", "US: FOX News", "US: FOX NEWS HD" -> "FOXNEWS";
// "ESPN2" and "ESPN 2 HD" -> "ESPN2"; "ION East (A)" and "iON TV" -> "ION".
// East and West feeds count as one; renamed networks map via sameNetwork.
func dedupeKey(name string) string {
	s := strings.ToUpper(strings.TrimSpace(name))
	s = strings.ReplaceAll(s, "&AMP;", "&")
	s = strings.ReplaceAll(s, "&", " AND ")
	s = namePrefixRE.ReplaceAllString(s, "")
	s = parenRE.ReplaceAllString(s, " ")
	s = nameJunkRE.ReplaceAllString(s, " ")
	s = trailOneRE.ReplaceAllString(strings.TrimSpace(s), "")
	k := nonAlnumRE.ReplaceAllString(s, "")
	if v, ok := sameNetwork[k]; ok {
		return v
	}
	return k
}

// dedupe keeps one channel per dedupeKey, preferring one with a tvg-id (it
// gets guide data), then the higher-priority subscription, then the lowest
// stream id. Input order is not changed.
// The other feeds of the same network are not lost: their sources are added
// to the kept channel as backups, after its own. Feeds from another time
// zone ("WEST" against "EAST") go last, since they show a different program.
func dedupe(chans []Channel) []Channel {
	best := map[string]int{}
	for i, c := range chans {
		k := dedupeKey(c.Name)
		j, ok := best[k]
		if !ok || better(c, chans[j]) {
			best[k] = i
		}
	}
	backups := map[int][]Source{}
	shifted := map[int][]Source{}
	// Backups follow subscription priority, then input order.
	idx := make([]int, len(chans))
	for i := range idx {
		idx[i] = i
	}
	sort.SliceStable(idx, func(a, b int) bool { return chans[idx[a]].subRank < chans[idx[b]].subRank })
	for _, i := range idx {
		c := chans[i]
		w := best[dedupeKey(c.Name)]
		if w == i {
			continue
		}
		if timeZoneOf(c.Name) != timeZoneOf(chans[w].Name) {
			shifted[w] = append(shifted[w], c.Sources...)
		} else {
			backups[w] = append(backups[w], c.Sources...)
		}
	}
	var out []Channel
	for i, c := range chans {
		if best[dedupeKey(c.Name)] != i {
			continue
		}
		c.Sources = append(append(append([]Source{}, c.Sources...), backups[i]...), shifted[i]...)
		out = append(out, c)
	}
	return out
}

var timeZoneRE = regexp.MustCompile(`\b(EAST|WEST|PACIFIC|MOUNTAIN|CENTRAL)\b`)

// timeZoneOf returns the time-zone word in a channel name ("" for none,
// which counts as the main, usually Eastern, feed).
func timeZoneOf(name string) string {
	z := timeZoneRE.FindString(strings.ToUpper(name))
	if z == "EAST" {
		return ""
	}
	return z
}

func better(a, b Channel) bool {
	if (a.TvgID != "") != (b.TvgID != "") {
		return a.TvgID != ""
	}
	if a.subRank != b.subRank { // the higher-priority subscription is primary
		return a.subRank < b.subRank
	}
	na, _ := strconv.Atoi(a.ID)
	nb, _ := strconv.Atoi(b.ID)
	return na < nb
}

// assignNumbers gives each channel a stable "major.1" number inside its
// category block, never one in reserved. Existing assignments in nums (id -> number) are kept when
// they still sit inside the channel's block; new channels get the next free
// number, in name order. Channels whose block is full are left out.
// Returns the numbered channels and the names that did not fit.
func assignNumbers(chans []Channel, cats []Category, nums map[string]string, reserved map[int]bool) ([]Channel, []string) {
	block := map[string]Category{}
	for _, c := range cats {
		block[c.Name] = c
	}
	used := map[int]bool{}
	for maj := range reserved { // web channel numbers
		used[maj] = true
	}
	var pending []int
	for i := range chans {
		cat := block[chans[i].Category]
		if n, ok := nums[chans[i].ID]; ok {
			maj, err := strconv.Atoi(strings.SplitN(n, ".", 2)[0])
			if err == nil && maj >= cat.Start && maj <= cat.End && !used[maj] {
				used[maj] = true
				chans[i].MTA = n
				continue
			}
		}
		pending = append(pending, i)
	}
	sort.SliceStable(pending, func(a, b int) bool {
		return strings.ToUpper(chans[pending[a]].Name) < strings.ToUpper(chans[pending[b]].Name)
	})
	var full []string
	for _, i := range pending {
		cat := block[chans[i].Category]
		maj := cat.Start
		for maj <= cat.End && used[maj] {
			maj++
		}
		if maj > cat.End {
			full = append(full, chans[i].Name)
			continue
		}
		used[maj] = true
		chans[i].MTA = strconv.Itoa(maj) + ".1"
	}
	var out []Channel
	for _, c := range chans {
		if c.MTA != "" {
			nums[c.ID] = c.MTA
			out = append(out, c)
		}
	}
	return out, full
}

// countryRE matches a country tag in front of a channel name ("CA: HGTV HD").
var countryRE = regexp.MustCompile(`^(?i)(CA|UK|GB|AU|NZ|IE)\s*:\s*`)

// placeVariants numbers country versions of a channel right after it:
// "CA: HGTV HD" gets 707.N when "US HGTV" is 707.1, using the first minor
// number not taken (web channels may already use some, e.g. 707.2). It also
// takes the main channel's category. Channels whose main channel is not in
// the lineup are returned in rest, to be numbered normally.
func placeVariants(chans []Channel, numbered []Channel, taken map[string]bool) (placed, rest []Channel) {
	main := map[string]Channel{}
	for _, c := range numbered {
		if !countryRE.MatchString(c.Name) {
			main[dedupeKey(c.Name)] = c
		}
	}
	for _, c := range chans {
		m := countryRE.FindStringSubmatch(c.Name)
		if m == nil {
			rest = append(rest, c)
			continue
		}
		base, ok := main[dedupeKey(c.Name[len(m[0]):])]
		if !ok {
			rest = append(rest, c)
			continue
		}
		maj := strings.SplitN(base.MTA, ".", 2)[0]
		for n := 2; ; n++ {
			num := maj + "." + strconv.Itoa(n)
			if !taken[num] {
				taken[num] = true
				c.MTA, c.Category = num, base.Category
				break
			}
		}
		placed = append(placed, c)
	}
	return placed, rest
}
