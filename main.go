// omnituner: a virtual HDHomeRun tuner that combines IPTV playlists, web live
// streams and an antenna guide into one fault-tolerant channel lineup.
//
// Endpoints:
//
//	GET /discover.json       - HDHomeRun device info (add <host>:<port> in Plex)
//	GET /lineup_status.json  - HDHomeRun scan status
//	GET /lineup.json         - HDHomeRun lineup: GuideNumber (MTA) -> /ch/<id>
//	GET /ch/<id>   - stream channel <id>, transparent byte pipe with A->B failover
//	(custom port) /discover.json, /lineup.json, /custom/<number> - web streams, see custom.go
//	GET /epg.xml   - XMLTV feed with <channel id> rewritten to MTA major.minor
//	GET /channels  - JSON: channel list + upstream health (debug)
//	GET /healthz   - JSON: upstream health state
package main

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"net/http"
	"os"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
)

// Upstream is one IPTV subscription.
type Upstream struct {
	Name       string `json:"name"`
	M3U        string `json:"m3u"`
	StreamBase string `json:"stream_base,omitempty"` // optional: stream URL = stream_base + "/" + channel id; default: the URL in the playlist
	MaxStreams int    `json:"max_streams"`           // connections the subscription allows at once; default 2
	EPGURL     string `json:"epg_url,omitempty"`     // optional guide for this subscription, merged after the global epg_url
}

// Source is one way to play a channel: a subscription and its stream.
type Source struct {
	Sub string `json:"sub"`
	ID  string `json:"id"`
	URL string `json:"-"` // holds account keys; never shown by /channels
}

type Config struct {
	Subscriptions []Upstream `json:"subscriptions"` // in priority order
	A             Upstream   `json:"a"`             // legacy: same as subscriptions[0]
	B             Upstream   `json:"b"`             // legacy: same as subscriptions[1]
	EPGURL        string     `json:"epg_url"`
	Port          int        `json:"port"`
	ProbeEvery    string     `json:"probe_every"`
	ProbeCount    int        `json:"probe_count"` // consecutive probe failures before marking down
	TunerCount    int        `json:"tuner_count"` // max concurrent streams Plex will open
	DeviceID      string     `json:"device_id"`   // HDHomeRun device id; keep stable so Plex keeps the DVR
	ExtraXMLTV    string     `json:"extra_xmltv"` // optional local XMLTV file (e.g. Schedules Direct OTA) merged into /epg.xml
	OTALogos      string     `json:"ota_logos"`   // optional JSON file: call sign -> logo URL Plex can fetch

	Categories        []Category          `json:"categories"`         // channel number blocks by type; default defaultCategories
	ExcludeCategories []string            `json:"exclude_categories"` // categories left out of the lineup; default ["PPV / Events"]
	Dedupe            *bool               `json:"dedupe"`             // keep one feed per network name; default true
	ExcludeChannels   []string            `json:"exclude_channels"`   // regexes (case-insensitive) on channel names to leave out
	CategoryOnly      map[string][]string `json:"category_only"`      // category -> regexes; channels of that category must match one
	SameNetwork       map[string]string   `json:"same_network"`       // dedupe aliases; replaces the default list when set
	DisplayStrip      []string            `json:"display_strip"`      // regexes removed from names shown in Plex; replaces the default list when set
	LogoOverrides     map[string]string   `json:"logo_overrides"`     // channel name -> logo URL ("" = no logo); wins over every other source
	PlexLogos         string              `json:"plex_logos"`         // optional JSON list of {title, call_sign, thumb} from Plex's own guide
	Remux             *bool               `json:"remux"`              // IPTV through ffmpeg -> MPEG-TS so drops reconnect in-session; default true
	Splice            *bool               `json:"splice"`             // join reconnects into one continuous stream (no repeats, time only forward); default true
	FFmpeg            string              `json:"ffmpeg"`             // default "ffmpeg"
	OfflineImage      string              `json:"offline_image"`      // shown while no subscription works; default: built into the binary
	DarkLogoURL       *string             `json:"dark_logo_url"`      // wraps dark logos; {url} = escaped logo URL; "" turns it off
	TextLogoURL       *string             `json:"text_logo_url"`      // text tile for channels with no logo; {text} = escaped name; "" turns it off
	Guides            []string            `json:"guides"`             // extra XMLTV guides (URL or file, gzip ok), used only through guide_map
	GuideMap          map[string]string   `json:"guide_map"`          // channel number or name -> guide channel id whose shows it gets
	DropTitles        []string            `json:"drop_titles"`        // regexes on show titles to remove from the guide; replaces the default list when set
	Plex              *PlexConfig         `json:"plex"`               // optional: for plex-sync and auto_sync
	Translate         *TranslateConfig    `json:"translate"`          // optional live translated captions (translate.go)
	Custom            *CustomConfig       `json:"custom"`             // optional second tuner for web streams (Rumble, YouTube)
	ShowImages        *bool               `json:"show_images"`        // show images from TMDB when TMDB_READ_TOKEN or TMDB_API_KEY is set; default true
	Proxy             string              `json:"proxy"`
	ProxyCheckURL     string              `json:"proxy_check_url"` // fetched through the proxy when every source fails, to tell "VPN down" from "channel offline"; default defaultProxyCheckURL              // optional HTTP proxy for all internet traffic, e.g. gluetun http://host:8888 for a VPN; "" = direct

	excludeRE []*regexp.Regexp
	stripRE   []*regexp.Regexp
	dropRE    []*regexp.Regexp
	onlyRE    map[string][]*regexp.Regexp
	reserved  map[int]bool // majors used by web channels
}

type Channel struct {
	ID       string   `json:"id"`
	Name     string   `json:"name"`
	TvgID    string   `json:"tvg_id,omitempty"`
	Logo     string   `json:"logo,omitempty"`  // m3u tvg-logo
	Group    string   `json:"group,omitempty"` // m3u group-title
	Category string   `json:"category,omitempty"`
	MTA      string   `json:"mta"`
	Sources  []Source `json:"sources,omitempty"` // primary first, then backups
	Sub      string   `json:"-"`                 // subscription this playlist entry came from
	subRank  int      // position of Sub in config (0 = highest priority)
	URL      string   `json:"-"` // stream URL from the playlist
	From     string   `json:"-"` // translated copy: the language the channel speaks
	TrOf     string   `json:"-"` // translated copy: the number of the channel it copies
}

const (
	mtaMapPath        = "channel-map.json" // id -> number; replaced mta-map.json when channels were grouped by type
	connTimeout       = 10 * time.Second
	probeTimeout      = 15 * time.Second
	probeEveryDefault = 60 * time.Second
	epgCacheTTL       = 30 * time.Minute
)

var (
	httpClient = &http.Client{Timeout: 0} // no global timeout; we pipe live streams
)

type health struct {
	mu        sync.RWMutex
	down      map[string]bool
	fails     map[string]int
	lastProbe map[string]time.Time
}

func newHealth() *health {
	return &health{down: map[string]bool{}, fails: map[string]int{}, lastProbe: map[string]time.Time{}}
}

func (h *health) mark(name string, ok bool, threshold int) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if ok {
		h.fails[name] = 0
		h.down[name] = false
	} else {
		h.fails[name]++
		if h.fails[name] >= threshold {
			h.down[name] = true
			log.Printf("[%s] marked DOWN after %d consecutive probe failures", name, h.fails[name])
		}
	}
	h.lastProbe[name] = time.Now()
}

func (h *health) isDown(name string) bool {
	h.mu.RLock()
	defer h.mu.RUnlock()
	return h.down[name]
}

func (h *health) snapshot() map[string]any {
	h.mu.RLock()
	defer h.mu.RUnlock()
	out := map[string]any{}
	for name := range h.down {
		out[name] = map[string]any{
			"down":       h.down[name],
			"fails":      h.fails[name],
			"last_probe": h.lastProbe[name].Format(time.RFC3339),
		}
	}
	return out
}

type Relay struct {
	cfg         Config
	chans       map[string]*Channel // id -> channel
	chLock      sync.RWMutex
	health      *health
	slots       *slots
	probeURL    map[string]string // one stream per subscription for health checks; guarded by health.mu
	autoSync    autoSyncer
	lastLineup  string            // channel ids and numbers of the last refresh, to spot changes
	mtas        map[string]string // id -> major.minor (persisted)
	logos       *logoFixer
	showImages  *showImager // nil = off
	lineupAt    time.Time   // last lineup refresh; guarded by chLock
	textLogoURL string
	epgCache
}

type epgCache struct {
	mu    sync.Mutex
	bytes []byte
	at    time.Time
	guide guideSummary // for the status page
}

func loadConfig(path string) (*Relay, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	var cfg Config
	if err := json.Unmarshal(data, &cfg); err != nil {
		return nil, err
	}
	if cfg.Port == 0 {
		cfg.Port = 8480
	}
	proxy, err := parseProxy(cfg.Proxy)
	if err != nil {
		return nil, err
	}
	setProxy(proxy)
	if err := setProxyCheck(cfg.ProxyCheckURL); err != nil {
		return nil, err
	}
	probeEvery := probeEveryDefault
	if cfg.ProbeEvery != "" {
		probeEvery, err = time.ParseDuration(cfg.ProbeEvery)
		if err != nil {
			return nil, fmt.Errorf("bad probe_every: %w", err)
		}
	}
	cfg.ProbeEvery = probeEvery.String()
	if cfg.ProbeCount == 0 {
		cfg.ProbeCount = 3
	}
	if len(cfg.Subscriptions) == 0 { // legacy a / b
		for _, u := range []Upstream{cfg.A, cfg.B} {
			if u.M3U != "" {
				cfg.Subscriptions = append(cfg.Subscriptions, u)
			}
		}
	}
	if len(cfg.Subscriptions) == 0 {
		return nil, fmt.Errorf("config needs at least one subscription (subscriptions, or a / b)")
	}
	seenSub := map[string]bool{}
	tunersSet := cfg.TunerCount != 0
	for i := range cfg.Subscriptions {
		u := &cfg.Subscriptions[i]
		if u.Name == "" {
			u.Name = fmt.Sprintf("sub%d", i+1)
		}
		if seenSub[u.Name] {
			return nil, fmt.Errorf("subscription name %q used twice", u.Name)
		}
		seenSub[u.Name] = true
		if u.M3U == "" {
			return nil, fmt.Errorf("subscription %q needs m3u", u.Name)
		}
		if u.MaxStreams == 0 {
			u.MaxStreams = 2
		}
		if !tunersSet {
			cfg.TunerCount += u.MaxStreams
		}
	}
	if cfg.DeviceID == "" {
		cfg.DeviceID = "1A2B3C4D"
	}
	if len(cfg.Categories) == 0 {
		cfg.Categories = defaultCategories
	}
	if cfg.SameNetwork != nil {
		sameNetwork = cfg.SameNetwork
	}
	cfg.Categories = compileCategories(cfg.Categories)
	if cfg.ExcludeCategories == nil {
		cfg.ExcludeCategories = []string{"PPV / Events"}
	}
	for _, pat := range cfg.ExcludeChannels {
		re, err := regexp.Compile("(?i)" + pat)
		if err != nil {
			return nil, fmt.Errorf("bad exclude_channels pattern %q: %w", pat, err)
		}
		cfg.excludeRE = append(cfg.excludeRE, re)
	}
	if cfg.DisplayStrip == nil {
		cfg.DisplayStrip = defaultRules.DisplayStrip
	}
	for _, pat := range cfg.DisplayStrip {
		re, err := regexp.Compile("(?i)" + pat)
		if err != nil {
			return nil, fmt.Errorf("bad display_strip pattern %q: %w", pat, err)
		}
		cfg.stripRE = append(cfg.stripRE, re)
	}
	if cfg.DropTitles == nil {
		cfg.DropTitles = defaultDropTitles
	}
	for _, pat := range cfg.DropTitles {
		re, err := regexp.Compile("(?i)" + pat)
		if err != nil {
			return nil, fmt.Errorf("bad drop_titles pattern %q: %w", pat, err)
		}
		cfg.dropRE = append(cfg.dropRE, re)
	}
	cfg.onlyRE = map[string][]*regexp.Regexp{}
	for cat, pats := range cfg.CategoryOnly {
		for _, pat := range pats {
			re, err := regexp.Compile("(?i)" + pat)
			if err != nil {
				return nil, fmt.Errorf("bad category_only pattern %q: %w", pat, err)
			}
			cfg.onlyRE[cat] = append(cfg.onlyRE[cat], re)
		}
	}
	if cfg.Remux == nil {
		on := true
		cfg.Remux = &on
	}
	if cfg.Splice == nil {
		on := true
		cfg.Splice = &on
	}
	if cfg.FFmpeg == "" {
		cfg.FFmpeg = "ffmpeg"
	}
	if cfg.OfflineImage == "" {
		cfg.OfflineImage = defaultOfflineImage()
	}
	if cfg.Dedupe == nil {
		on := true
		cfg.Dedupe = &on
	}
	if err := cfg.Custom.setDefaults(); err != nil {
		return nil, err
	}
	if cfg.Custom != nil {
		cfg.Custom.splice = *cfg.Splice
	}
	if cfg.Translate != nil {
		if err := cfg.Translate.check(); err != nil {
			return nil, err
		}
	}
	reserved, err := cfg.Custom.numberCustom(cfg.Categories)
	if err != nil {
		return nil, err
	}
	cfg.reserved = reserved
	r := &Relay{
		cfg:    cfg,
		chans:  map[string]*Channel{},
		health: newHealth(),
		slots:  newSlots(cfg.Subscriptions...),
		mtas:   map[string]string{},
	}
	darkURL := defaultDarkLogoURL
	if cfg.DarkLogoURL != nil {
		darkURL = *cfg.DarkLogoURL
	}
	r.logos = newLogoFixer(cfg.PlexLogos, darkURL)
	for name, u := range cfg.LogoOverrides {
		r.logos.override[dedupeKey(name)] = u
	}
	r.textLogoURL = defaultTextLogoURL
	if cfg.TextLogoURL != nil {
		r.textLogoURL = *cfg.TextLogoURL
	}
	if cfg.Custom != nil { // web channels without a logo get a text tile too
		for i := range cfg.Custom.Channels {
			if ch := &cfg.Custom.Channels[i]; ch.Logo == "" {
				ch.Logo = textLogo(r.textLogoURL, ch.Name)
			}
		}
	}
	r.logos.onNewChecks = func() { // rebuild the guide with the new results
		r.epgCache.mu.Lock()
		r.epgCache.at = time.Time{}
		r.epgCache.mu.Unlock()
	}
	if cfg.ShowImages == nil || *cfg.ShowImages {
		r.showImages = newShowImager(showImagesPath)
		if r.showImages != nil {
			r.showImages.onNew = r.logos.onNewChecks
		}
	}
	return r, r.loadMTAMap()
}

// loadMTAMap loads the persisted MTA assignments so channel numbers are stable
// across restarts.
func (r *Relay) loadMTAMap() error {
	data, err := os.ReadFile(mtaMapPath)
	if err != nil {
		return nil // first run: map built on first m3u load
	}
	if err := json.Unmarshal(data, &r.mtas); err != nil {
		return fmt.Errorf("bad %s: %w", mtaMapPath, err)
	}
	return nil
}

func (r *Relay) persistMTAMap() {
	r.chLock.RLock()
	data, _ := json.MarshalIndent(r.mtas, "", "  ")
	r.chLock.RUnlock()
	_ = os.WriteFile(mtaMapPath, data, 0644)
}

var (
	m3uInf   = regexp.MustCompile(`^#EXTINF:.*,(.*)$`)
	m3uTvgID = regexp.MustCompile(`tvg-id="([^"]*)"`)
	m3uGroup = regexp.MustCompile(`group-title="([^"]*)"`)
	m3uLogo  = regexp.MustCompile(`tvg-logo="([^"]*)"`)
)

func parseM3U(body string) []Channel {
	lines := strings.Split(body, "\n")
	var out []Channel
	for i, l := range lines {
		l = strings.TrimSpace(l)
		m := m3uInf.FindStringSubmatch(l)
		if m == nil || i+1 >= len(lines) {
			continue
		}
		next := strings.TrimSpace(lines[i+1])
		if !strings.HasPrefix(next, "http") {
			continue
		}
		id := strings.TrimSuffix(next[strings.LastIndex(next, "/")+1:], "\r")
		if id == "" {
			continue
		}
		c := Channel{ID: id, Name: m[1], URL: strings.TrimSuffix(next, "\r")}
		if t := m3uTvgID.FindStringSubmatch(l); t != nil {
			c.TvgID = t[1]
		}
		if lg := m3uLogo.FindStringSubmatch(l); lg != nil {
			c.Logo = xmlUnescape(lg[1])
		}
		if g := m3uGroup.FindStringSubmatch(l); g != nil {
			c.Group = strings.ReplaceAll(g[1], "&amp;", "&")
		}
		out = append(out, c)
	}
	return out
}

// excludedName reports whether an exclude_channels pattern matches the name
// (spaces collapsed, so "USA  NBC SPORTS" matches "NBC SPORTS").
func (cfg *Config) excludedName(name string) bool {
	n := strings.Join(strings.Fields(name), " ")
	for _, re := range cfg.excludeRE {
		if re.MatchString(n) {
			return true
		}
	}
	return false
}

// displayName is the channel name shown in Plex: the playlist name with
// display_strip patterns removed. Matching always uses the full name.
func (cfg *Config) displayName(name string) string {
	out := name
	for _, re := range cfg.stripRE {
		out = re.ReplaceAllString(out, "")
	}
	if out = strings.TrimSpace(out); out == "" {
		return name
	}
	return out
}

var displayNameRE = regexp.MustCompile(`<display-name>([^<]*)</display-name>`)

// cleanDisplayNames applies display_strip to the guide's display names;
// Plex takes a channel's title from the first one.
func (r *Relay) cleanDisplayNames(body string) string {
	if len(r.cfg.stripRE) == 0 {
		return body
	}
	return displayNameRE.ReplaceAllStringFunc(body, func(s string) string {
		n := xmlUnescape(displayNameRE.FindStringSubmatch(s)[1])
		return "<display-name>" + xmlEscape(r.cfg.displayName(n)) + "</display-name>"
	})
}

// allowedIn reports whether a channel may stay in its category: always, unless
// category_only lists patterns for that category and none match.
func (cfg *Config) allowedIn(cat, name string) bool {
	pats, ok := cfg.onlyRE[cat]
	if !ok {
		return true
	}
	n := strings.Join(strings.Fields(name), " ")
	for _, re := range pats {
		if re.MatchString(n) {
			return true
		}
	}
	return false
}

// refreshM3U fetches the primary m3u, merges in any B-only channels, and
// assigns stable MTAs to any new channel ids.
func (r *Relay) refreshM3U() error {
	// Every subscription's playlist, in priority order. Entries with the same
	// stream id (same provider) become one channel with one source per
	// subscription; the first subscription that has it is the primary.
	byID := map[string]*Channel{}
	var order []string
	got := 0
	probeURL := map[string]string{}
	for rank, sub := range r.cfg.Subscriptions {
		chans, err := fetchM3U(sub.M3U)
		if err != nil {
			log.Printf("playlist %s: %v", sub.Name, err)
			continue
		}
		got++
		for _, c := range chans {
			src := Source{Sub: sub.Name, ID: c.ID, URL: c.URL}
			if sub.StreamBase != "" {
				src.URL = sub.StreamBase + "/" + c.ID
			}
			if probeURL[sub.Name] == "" {
				probeURL[sub.Name] = src.URL
			}
			if have, ok := byID[c.ID]; ok {
				have.Sources = append(have.Sources, src)
				continue
			}
			c.Sub, c.subRank, c.Sources = sub.Name, rank, []Source{src}
			cc := c
			byID[c.ID] = &cc
			order = append(order, c.ID)
		}
	}
	if got == 0 {
		return fmt.Errorf("no playlist could be read")
	}
	r.health.mu.Lock()
	r.probeURL = probeURL
	r.health.mu.Unlock()
	all := make([]Channel, 0, len(order))
	for _, id := range order {
		all = append(all, *byID[id])
	}
	sort.Slice(all, func(i, j int) bool {
		ni, _ := strconv.Atoi(all[i].ID)
		nj, _ := strconv.Atoi(all[j].ID)
		if ni != nj {
			return ni < nj
		}
		return all[i].ID < all[j].ID
	})
	total := len(all)
	// Filter first, then merge repeats among what is left, so a wanted feed
	// ("FOX (KSWB San Diego)") is never dropped in favor of an unwanted one
	// with the same network name.
	excluded := map[string]bool{}
	for _, name := range r.cfg.ExcludeCategories {
		excluded[name] = true
	}
	var kept []Channel
	for _, c := range all {
		c.Category = classify(c, r.cfg.Categories)
		if excluded[c.Category] || r.cfg.excludedName(c.Name) || !r.cfg.allowedIn(c.Category, c.Name) {
			continue
		}
		kept = append(kept, c)
	}
	filtered := len(kept)
	if *r.cfg.Dedupe {
		kept = dedupe(kept)
	}
	perCat := map[string]int{}
	for _, c := range kept {
		perCat[c.Category]++
	}
	r.chLock.Lock()
	// Country versions ("CA: HGTV") go right after their main channel as
	// major.2, .3 ...; the rest get normal block numbers.
	var mains, variants []Channel
	for _, c := range kept {
		if countryRE.MatchString(c.Name) {
			variants = append(variants, c)
		} else {
			mains = append(mains, c)
		}
	}
	numbered, full := assignNumbers(mains, r.cfg.Categories, r.mtas, r.cfg.reserved)
	taken := map[string]bool{}
	for _, c := range numbered {
		taken[c.MTA] = true
	}
	if r.cfg.Custom != nil {
		for _, ch := range r.cfg.Custom.Channels {
			taken[ch.Number] = true
		}
	}
	placed, rest := placeVariants(variants, numbered, taken)
	// The second round must not reuse the majors the first round gave out.
	usedMaj := map[int]bool{}
	for maj := range r.cfg.reserved {
		usedMaj[maj] = true
	}
	for _, c := range numbered {
		if maj, err := strconv.Atoi(strings.SplitN(c.MTA, ".", 2)[0]); err == nil {
			usedMaj[maj] = true
		}
	}
	restNum, restFull := assignNumbers(rest, r.cfg.Categories, r.mtas, usedMaj)
	full = append(full, restFull...)
	numbered = append(append(numbered, placed...), restNum...)
	if r.cfg.Translate != nil {
		used := map[string]bool{}
		for _, c := range numbered {
			used[c.MTA] = true
		}
		for n := range taken {
			used[n] = true
		}
		numbered = append(numbered, translatedCopies(numbered, r.cfg.Translate, used)...)
	}
	r.chans = map[string]*Channel{}
	for i := range numbered {
		r.chans[numbered[i].ID] = &numbered[i]
	}
	sig := lineupSignature(numbered)
	changed := sig != r.lastLineup
	r.lastLineup = sig
	r.lineupAt = time.Now()
	r.chLock.Unlock()
	r.persistMTAMap()
	if changed {
		r.epgCache.mu.Lock() // the guide must match the new lineup now, not in 30 minutes
		r.epgCache.at = time.Time{}
		r.epgCache.mu.Unlock()
		r.requestPlexSync()
	}
	log.Printf("lineup refreshed: %d in playlist, %d after rules, %d after dedupe, %d in lineup %v", total, filtered, len(kept), len(numbered), perCat)
	if len(full) > 0 {
		log.Printf("category block full, left out %d channels: %v", len(full), full)
	}
	return nil
}

// lineupSignature identifies a lineup by its channel ids and numbers.
func lineupSignature(chans []Channel) string {
	parts := make([]string, 0, len(chans))
	for _, c := range chans {
		parts = append(parts, c.ID+"="+c.MTA)
	}
	sort.Strings(parts)
	return strings.Join(parts, ",")
}

func fetchM3U(u string) ([]Channel, error) {
	resp, err := httpClient.Get(u)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != 200 {
		return nil, fmt.Errorf("m3u %s: status %d", u, resp.StatusCode)
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, 20<<20))
	if err != nil {
		return nil, err
	}
	return parseM3U(string(body)), nil
}

// slots counts open streams per upstream, so no subscription is asked for
// more connections than it allows (max_streams).
type slots struct {
	mu   sync.Mutex
	open map[string]int
	max  map[string]int
}

func newSlots(ups ...Upstream) *slots {
	s := &slots{open: map[string]int{}, max: map[string]int{}}
	for _, u := range ups {
		s.max[u.Name] = u.MaxStreams
	}
	return s
}

// take reserves a connection on name; false when it is full.
func (s *slots) take(name string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.open[name] >= s.max[name] {
		return false
	}
	s.open[name]++
	return true
}

func (s *slots) give(name string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.open[name] > 0 {
		s.open[name]--
	}
}

// usage returns, per subscription, the connections in use and the limit.
func (s *slots) usage() map[string][2]int {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := map[string][2]int{}
	for name, max := range s.max {
		out[name] = [2]int{s.open[name], max}
	}
	return out
}

func (s *slots) inUse(name string) int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.open[name]
}

// sourceOrder lists a channel's sources to try: those on healthy
// subscriptions first, then the rest, each group in source order (primary,
// other subscriptions, then backup feeds). Full subscriptions are skipped
// later by slots.take.
func (r *Relay) sourceOrder(id string) []Source {
	r.chLock.RLock()
	c, ok := r.chans[id]
	var srcs []Source
	if ok {
		srcs = append(srcs, c.Sources...)
	}
	r.chLock.RUnlock()
	var up, down []Source
	for _, src := range srcs {
		if r.health.isDown(src.Sub) {
			down = append(down, src)
		} else {
			up = append(up, src)
		}
	}
	return append(up, down...)
}

// probe performs a quick "does first byte arrive" check against an upstream.
func (r *Relay) probe(name string) {
	// Open streams prove the upstream works, and a probe would be one
	// connection too many for the subscription's limit.
	if r.slots.inUse(name) > 0 {
		r.health.mark(name, true, r.cfg.ProbeCount)
		return
	}
	r.health.mu.RLock()
	url := r.probeURL[name]
	r.health.mu.RUnlock()
	if url == "" {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), probeTimeout)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, "GET", url, nil)
	if err != nil {
		r.health.mark(name, false, r.cfg.ProbeCount)
		return
	}
	resp, err := httpClient.Do(req)
	ok := false
	if err == nil {
		defer resp.Body.Close()
		if resp.StatusCode == 200 {
			buf := make([]byte, 512)
			_, err := bufReadTimeout(resp.Body, buf, 5*time.Second)
			ok = err == nil || err == io.EOF
		}
	}
	r.health.mark(name, ok, r.cfg.ProbeCount)
	if !ok {
		log.Printf("probe %s failed: %v (consecutive=%d)", name, err, r.cfg.ProbeCount)
	}
}

func bufReadTimeout(r io.Reader, buf []byte, d time.Duration) (int, error) {
	done := make(chan struct{})
	var n int
	var err error
	go func() {
		n, err = r.Read(buf)
		close(done)
	}()
	select {
	case <-done:
		return n, err
	case <-time.After(d):
		return 0, fmt.Errorf("probe read timeout")
	}
}

func (r *Relay) probeLoop(stop <-chan struct{}) {
	d := probeEveryDefault
	if d2, err := time.ParseDuration(r.cfg.ProbeEvery); err == nil {
		d = d2
	}
	t := time.NewTicker(d)
	defer t.Stop()
	for {
		select {
		case <-stop:
			return
		case <-t.C:
			for _, sub := range r.cfg.Subscriptions {
				r.probe(sub.Name)
			}
		}
	}
}

func (r *Relay) refreshM3ULoop(stop <-chan struct{}) {
	if err := r.refreshM3U(); err != nil {
		log.Printf("initial m3u refresh failed: %v", err)
	}
	t := time.NewTicker(2 * time.Hour)
	defer t.Stop()
	for {
		select {
		case <-stop:
			return
		case <-t.C:
			if err := r.refreshM3U(); err != nil {
				log.Printf("m3u refresh failed: %v", err)
			}
		}
	}
}

// streamChannel pipes the channel from the preferred upstream, falling back to
// the other on connect failure.
func (r *Relay) streamChannel(w http.ResponseWriter, req *http.Request, id string) {
	r.chLock.RLock()
	ch, known := r.chans[id]
	r.chLock.RUnlock()
	if !known {
		http.Error(w, "unknown channel", http.StatusNotFound)
		return
	}
	cw, end := session(fmt.Sprintf("ch %s (%s %s)", id, ch.MTA, ch.Name), req.RemoteAddr, w)
	reason := "client closed"
	defer func() { end(reason) }()
	tracked := liveSession{Kind: "iptv", ID: id, Number: ch.MTA, Name: ch.Name, Client: req.RemoteAddr}
	if ch.From != "" && r.cfg.Translate != nil && *r.cfg.Remux {
		// The feed goes into the translator; the translator writes to the client.
		t := newTranslator(req.Context(), r.cfg.Translate, ch.From, r.cfg.FFmpeg, cw, "ch "+id)
		defer t.close()
		in := &countWriter{ResponseWriter: &trShim{client: cw, t: t}, since: time.Now()}
		defer trackSession(in, tracked)()
		if !r.streamRemux(in, req, id) {
			reason = "refused, all tuners in use"
		}
		return
	}
	defer trackSession(cw, tracked)()
	if *r.cfg.Remux {
		if !r.streamRemux(cw, req, id) {
			reason = "refused, all tuners in use"
		}
		return
	}
	w = cw
	tried := false
	for _, src := range r.sourceOrder(id) {
		name := src.Sub
		if !r.slots.take(name) {
			continue // this subscription's connections are all in use
		}
		tried = true
		cw.setSource(name)
		ok := r.pipeStream(w, req, src.URL, name)
		r.slots.give(name)
		if ok {
			return
		}
		log.Printf("%s connect failed, trying next upstream", name)
	}
	if !tried {
		log.Printf("all upstream connections in use, refusing %s", id)
		http.Error(w, "all tuners in use", http.StatusServiceUnavailable)
		reason = "refused, all tuners in use"
	}
	// If the first upstream connected but died mid-stream, the client already
	// received headers and we cannot swap sources under it; the health probe
	// handles it on the client's next (re)connect.
}

// streamRemux keeps one Plex session alive across provider drops: each
// upstream stream goes through ffmpeg (fMP4 -> MPEG-TS, no re-encode), and
// when it ends the relay reconnects (same subscription first, then the
// other) and keeps writing to the same response. MPEG-TS pieces join
// cleanly. While nothing works, the offline image plays and the relay
// retries. Only when no subscription has a free connection at the start is
// the request refused (503), so Plex can report "all tuners in use".
// It returns false only when the request was refused.
func (r *Relay) streamRemux(w *countWriter, req *http.Request, id string) bool {
	ctx := req.Context()
	rw := w
	out, run := sessionOut(r.cfg.Splice != nil && *r.cfg.Splice, w, "ch "+id)
	started := false
	start := func() {
		if !started {
			rw.Header().Set("Content-Type", "video/mp2t")
			rw.Header().Set("Cache-Control", "no-store")
			rw.WriteHeader(http.StatusOK)
			started = true
		}
	}
	for ctx.Err() == nil {
		live := false
		for _, src := range r.sourceOrder(id) {
			name := src.Sub
			if !r.slots.take(name) {
				continue
			}
			start()
			began, sent := time.Now(), w.sent()
			log.Printf("ch %s: playing from %s", id, name)
			w.setSource(name)
			extra := run(name + " " + src.URL)
			err := runLive(ctx, r.cfg.FFmpeg, "ch "+id, w, out, append(extra, liveArgs([]string{src.URL})...))
			r.slots.give(name)
			if ctx.Err() != nil {
				return true
			}
			// A run counts as working only if it lasted and sent video.
			if time.Since(began) >= shortRun && w.sent() > sent {
				log.Printf("ch %s: %s stream ended after %s, %s (%v), reconnecting", id, name, time.Since(began).Round(time.Second), mb(w.sent()-sent), err)
				live = true
				break
			}
			log.Printf("ch %s: %s failed (%v), trying next", id, name, err)
		}
		if !started {
			log.Printf("all upstream connections in use, refusing %s", id)
			http.Error(rw, "all tuners in use", http.StatusServiceUnavailable)
			return false
		}
		if live {
			continue
		}
		image := r.cfg.OfflineImage
		w.setSource("offline image")
		if vpnDown(ctx) {
			image = vpnDownImage()
			w.setSource("VPN down image")
			log.Printf("ch %s: no subscription works and the VPN is down, playing VPN image", id)
		} else {
			log.Printf("ch %s: no subscription works, playing offline image", id)
		}
		run(slateKey)
		if err := runFFmpeg(ctx, r.cfg.FFmpeg, "ch "+id, out, slateArgs(image, slateRetry)); err != nil && ctx.Err() == nil {
			select { // avoid a tight loop if ffmpeg itself is broken
			case <-ctx.Done():
			case <-time.After(5 * time.Second):
			}
		}
	}
	return true
}

// pipeStream connects to the upstream and copies to w. The connect + first
// header byte is gated by connTimeout; after headers arrive the body is
// unbounded and tied only to the client's context. Returns true if the
// upstream connection was established (regardless of later copy outcome).
func (r *Relay) pipeStream(w http.ResponseWriter, req *http.Request, u string, name string) bool {
	ctx, cancel := context.WithCancel(req.Context())
	defer cancel()
	httpReq, err := http.NewRequestWithContext(ctx, "GET", u, nil)
	if err != nil {
		return false
	}
	respCh := make(chan *http.Response, 1)
	errCh := make(chan error, 1)
	go func() {
		resp, err := httpClient.Do(httpReq)
		if err != nil {
			errCh <- err
			return
		}
		respCh <- resp
	}()
	var resp *http.Response
	select {
	case resp = <-respCh:
	case err := <-errCh:
		log.Printf("%s: %v", name, err)
		return false
	case <-time.After(connTimeout):
		log.Printf("%s: connect timeout", name)
		cancel()
		return false
	}
	defer resp.Body.Close()
	if resp.StatusCode != 200 {
		log.Printf("%s: status %d", name, resp.StatusCode)
		return false
	}
	h := w.Header()
	if ct := resp.Header.Get("Content-Type"); ct != "" {
		h.Set("Content-Type", ct)
	}
	h.Set("Cache-Control", "no-store")
	io.Copy(w, resp.Body) //nolint: errcheck — live stream; client ctx cancels upstream
	return true
}

var (
	chanIDRE  = regexp.MustCompile(`^/ch/([A-Za-z0-9-]+)$`)
	progIDRE  = regexp.MustCompile(`channel="([^"]+)"`)
	chanTagRE = regexp.MustCompile(`(?s)<channel id="([^"]+)">(.*?)</channel>`)
)

// epg serves the cached, MTA-rewritten XMLTV feed.
func (r *Relay) epg(w http.ResponseWriter, req *http.Request) {
	r.epgCache.mu.Lock()
	if time.Since(r.epgCache.at) < epgCacheTTL && len(r.epgCache.bytes) > 0 {
		data := r.epgCache.bytes
		r.epgCache.mu.Unlock()
		w.Header().Set("Content-Type", "text/xml")
		w.Write(data)
		return
	}
	r.epgCache.mu.Unlock()

	resp, err := httpClient.Get(r.guideURLs()[0])
	if err != nil {
		if len(r.epgCache.bytes) > 0 {
			log.Printf("epg fetch failed, serving stale: %v", err)
			r.epgCache.mu.Lock()
			data := r.epgCache.bytes
			r.epgCache.mu.Unlock()
			w.Header().Set("Content-Type", "text/xml")
			w.Write(data)
			return
		}
		http.Error(w, "epg fetch failed: "+err.Error(), http.StatusBadGateway)
		return
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(io.LimitReader(resp.Body, 64<<20))
	if err != nil {
		http.Error(w, "epg read failed", http.StatusBadGateway)
		return
	}
	guides := []string{string(body)}
	for _, u := range r.guideURLs()[1:] {
		g, err := fetchText(u)
		if err != nil {
			log.Printf("guide %s: %v (skipped)", u, err)
			continue
		}
		guides = append(guides, g)
	}
	rewritten := r.rewriteEPG(guides...)
	if r.cfg.ExtraXMLTV != "" {
		if extra, err := os.ReadFile(r.cfg.ExtraXMLTV); err != nil {
			log.Printf("extra_xmltv %s: %v (serving IPTV guide only)", r.cfg.ExtraXMLTV, err)
		} else {
			rewritten = mergeOTA(rewritten, string(extra), r.otaLogos())
		}
	}
	if r.cfg.Custom != nil && len(r.cfg.Custom.Channels) > 0 {
		cs, ps := customGuide(r.cfg.Custom.Channels, time.Now())
		rewritten = insertXMLTV(rewritten, cs, ps)
	}
	rewritten = dropShows(rewritten, r.cfg.dropRE)
	targets := guideTargets(r.cfg.GuideMap, r.guideNames())
	for _, c := range r.sortedChannels() {
		if c.TrOf != "" { // a translated copy shows its channel's guide
			targets[c.MTA] = c.TrOf
		}
	}
	rewritten = applyGuideMap(rewritten, targets, r.cfg.Guides)
	rewritten = r.showImages.add(rewritten, r.channelCategories())
	rewritten = fillGuideGaps(rewritten, time.Now())
	summary := summarizeGuide(rewritten, time.Now())
	r.epgCache.mu.Lock()
	r.epgCache.bytes = rewritten
	r.epgCache.at = time.Now()
	r.epgCache.guide = summary
	r.epgCache.mu.Unlock()
	w.Header().Set("Content-Type", "text/xml")
	w.Write(rewritten)
}

// channelCategories maps channel number to category, for show images.
func (r *Relay) channelCategories() map[string]string {
	cats := map[string]string{}
	r.chLock.RLock()
	for _, c := range r.chans {
		cats[c.MTA] = c.Category
	}
	r.chLock.RUnlock()
	if r.cfg.Custom != nil {
		for _, ch := range r.cfg.Custom.Channels {
			cats[ch.Number] = ch.Category
		}
	}
	return cats
}

// guideNames maps dedupeKey(name) to number for web and IPTV channels, for
// guide_map keys given as names.
func (r *Relay) guideNames() map[string]string {
	names := map[string]string{}
	add := func(name, num string) {
		if k := dedupeKey(name); k != "" {
			if _, ok := names[k]; !ok {
				names[k] = num
			}
		}
	}
	if r.cfg.Custom != nil { // web channel names are written by the user, so they win
		for _, ch := range r.cfg.Custom.Channels {
			add(ch.Name, ch.Number)
		}
	}
	for _, c := range r.sortedChannels() {
		add(c.Name, c.MTA)
		add(r.cfg.displayName(c.Name), c.MTA)
	}
	return names
}

// guideURLs lists the guides to merge: the global epg_url first, then each
// subscription's epg_url, without repeats.
func (r *Relay) guideURLs() []string {
	var out []string
	seen := map[string]bool{}
	for _, u := range append([]string{r.cfg.EPGURL}, subGuides(r.cfg.Subscriptions)...) {
		if u != "" && !seen[u] {
			seen[u] = true
			out = append(out, u)
		}
	}
	if len(out) == 0 {
		out = []string{""}
	}
	return out
}

func subGuides(subs []Upstream) []string {
	var out []string
	for _, s := range subs {
		out = append(out, s.EPGURL)
	}
	return out
}

func fetchText(u string) (string, error) {
	resp, err := httpClient.Get(u)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	if resp.StatusCode != 200 {
		return "", fmt.Errorf("status %d", resp.StatusCode)
	}
	b, err := io.ReadAll(io.LimitReader(resp.Body, 64<<20))
	return string(b), err
}

// rewriteEPG maps xmltv channel ids to MTA strings (both <channel id> and
// <program channel>) and appends the MTA as the LAST <display-name>: Plex
// takes the channel title from the first display-name and matches guide
// channels to lineup GuideNumbers by the numeric one.
func (r *Relay) rewriteEPG(guides ...string) []byte {
	// The EPG keys a channel by the m3u tvg-id, or by the channel NAME when
	// tvg-id is empty. When several m3u channels share a key, the lowest MTA
	// wins (sortedChannels order); the others get no guide.
	byTvg := map[string]string{}
	byName := map[string]string{}
	byKey := map[string]string{} // dedupeKey(name): the kept feed may be named unlike the EPG entry
	for _, c := range r.sortedChannels() {
		if k := dedupeKey(c.Name); k != "" {
			if _, ok := byKey[k]; !ok {
				byKey[k] = c.MTA
			}
		}
		if c.TvgID != "" {
			if _, ok := byTvg[c.TvgID]; !ok {
				byTvg[c.TvgID] = c.MTA
			}
		}
		if _, ok := byName[c.Name]; !ok {
			byName[c.Name] = c.MTA
		}
	}

	byNum := map[string]Channel{}
	for _, c := range r.sortedChannels() {
		byNum[c.MTA] = c
	}
	var icons []string
	fixIcon := func(c Channel, body string) string {
		if r.logos == nil {
			return body
		}
		cur := currentIcon(body)
		if cur == "" {
			cur = c.Logo
		}
		if cur != "" {
			icons = append(icons, cur)
		}
		icon := r.logos.icon(c, cur)
		if icon == "" {
			icon = textLogo(r.textLogoURL, r.cfg.displayName(c.Name))
		}
		return setIcon(body, icon)
	}
	claimed := map[string]bool{}
	var out string
	for gi, xml := range guides {
		// Pass 1: decide xmltv-id -> MTA. Exact tvg-id / name matches first; the
		// cleaned-name fallback only takes a number no exact match claimed, so
		// two guide channels never share one number. Numbers claimed by an
		// earlier guide stay with it.
		mapping := map[string]string{}
		var unmatched []string
		for _, sub := range chanTagRE.FindAllStringSubmatch(xml, -1) {
			id := sub[1]
			mta, ok := byTvg[id]
			if !ok {
				mta, ok = byName[id]
			}
			if !ok {
				// The provider guide escapes "&" and "'" twice ("&amp;amp;").
				mta, ok = byName[xmlUnescape(xmlUnescape(id))]
			}
			if ok && !claimed[mta] {
				mapping[id] = mta
				claimed[mta] = true
			} else if !ok {
				unmatched = append(unmatched, id)
			}
		}
		for _, id := range unmatched {
			if mta, ok := byKey[dedupeKey(xmlUnescape(id))]; ok && !claimed[mta] {
				mapping[id] = mta
				claimed[mta] = true
			}
		}
		// Pass 2: rewrite channel elements and programme refs.
		g := chanTagRE.ReplaceAllStringFunc(xml, func(s string) string {
			sub := chanTagRE.FindStringSubmatch(s)
			mta, ok := mapping[sub[1]]
			if !ok {
				return s
			}
			body := fixIcon(byNum[mta], r.cleanDisplayNames(sub[2]))
			return `<channel id="` + mta + `">` + body + `  <display-name>` + mta + "</display-name>\n  </channel>"
		})
		g = progIDRE.ReplaceAllStringFunc(g, func(s string) string {
			id := progIDRE.FindStringSubmatch(s)[1]
			if mta, ok := mapping[id]; ok {
				return `channel="` + mta + `"`
			}
			return s
		})
		if gi == 0 {
			out = g
			continue
		}
		// Later guides only add the channels they matched, with their shows.
		mine := map[string]bool{}
		for _, mta := range mapping {
			mine[mta] = true
		}
		var cs, ps strings.Builder
		for _, m := range chanTagRE.FindAllStringSubmatch(g, -1) {
			if mine[m[1]] {
				cs.WriteString("  " + m[0] + "\n")
			}
		}
		for _, p := range progBlockRE.FindAllString(g, -1) {
			if m := progIDRE.FindStringSubmatch(p); m != nil && mine[m[1]] {
				ps.WriteString("  " + p + "\n")
			}
		}
		out = string(insertXMLTV([]byte(out), cs.String(), ps.String()))
	}
	// Lineup channels no guide knows still get a name and icon.
	var stubs strings.Builder
	for _, c := range r.sortedChannels() {
		if claimed[c.MTA] {
			continue
		}
		body := fixIcon(c, "\n    <display-name>"+xmlEscape(r.cfg.displayName(c.Name))+"</display-name>\n  ")
		stubs.WriteString(`  <channel id="` + c.MTA + `">` + body + `  <display-name>` + c.MTA + "</display-name>\n  </channel>\n")
	}
	if r.logos != nil {
		r.logos.checkLater(icons)
	}
	return insertXMLTV([]byte(out), stubs.String(), "")
}

// sortedChannels returns a copy of the lineup ordered by number (major, then minor).
func (r *Relay) sortedChannels() []Channel {
	r.chLock.RLock()
	list := make([]Channel, 0, len(r.chans))
	for _, c := range r.chans {
		list = append(list, *c)
	}
	r.chLock.RUnlock()
	sort.Slice(list, func(i, j int) bool { return numLess(list[i].MTA, list[j].MTA) })
	return list
}

var (
	progBlockRE = regexp.MustCompile(`(?s)<programme [^>]*>.*?</programme>`)
	otaNumRE    = regexp.MustCompile(`<display-name>(\d+)_(\d+)</display-name>`)
)

// mergeOTA adds the channels and programmes of an OTA XMLTV file (Schedules
// Direct via tv_grab_zz_sdjson) to the IPTV guide. OTA channel ids are
// rewritten to their "major.minor" number (from the "8_3" display-name) so
// Plex matches them by number like the IPTV channels. OTA channels without a
// number are dropped with their programmes. When two stations share a number
// (a full-power station and a low-power repeater), the full-power one wins.
// Schedules Direct's logo servers refuse Plex's image fetcher (403), and Plex
// will not fetch images from LAN addresses, so logos come from logos
// (call sign without "-" -> Plex-hosted logo URL) when one matches.
func mergeOTA(base []byte, extra string, logos map[string]string) []byte {
	type cand struct{ id, body string }
	byNum := map[string]cand{}
	var order []string
	for _, sub := range chanTagRE.FindAllStringSubmatch(extra, -1) {
		n := otaNumRE.FindStringSubmatch(sub[2])
		if n == nil {
			continue
		}
		num := n[1] + "." + n[2]
		old, seen := byNum[num]
		if !seen {
			order = append(order, num)
		}
		if !seen || (lowPower(old.body) && !lowPower(sub[2])) {
			byNum[num] = cand{sub[1], sub[2]}
		}
	}
	ids := map[string]string{}
	var chans strings.Builder
	for _, num := range order {
		c := byNum[num]
		ids[c.id] = num
		body := withLogo(c.body, logos)
		chans.WriteString(`  <channel id="` + num + `">` + body + `  <display-name>` + num + "</display-name>\n  </channel>\n")
	}
	var progs strings.Builder
	for _, p := range progBlockRE.FindAllString(extra, -1) {
		m := progIDRE.FindStringSubmatch(p)
		if m == nil {
			continue
		}
		num, ok := ids[m[1]]
		if !ok {
			continue
		}
		progs.WriteString("  " + strings.Replace(p, m[0], `channel="`+num+`"`, 1) + "\n")
	}
	return insertXMLTV(base, chans.String(), progs.String())
}

var (
	lowPowerRE = regexp.MustCompile(`<display-name>[A-Z0-9]+-(LD|CD|LP)\d*</display-name>`)
	iconRE     = regexp.MustCompile(`\s*<icon [^>]*/>`)
	dispNameRE = regexp.MustCompile(`<display-name>([^<]+)</display-name>`)
)

// withLogo replaces a channel's <icon> with the logo for its call sign.
func withLogo(body string, logos map[string]string) string {
	for _, m := range dispNameRE.FindAllStringSubmatch(body, -1) {
		if u, ok := logos[strings.ReplaceAll(m[1], "-", "")]; ok {
			return iconRE.ReplaceAllString(body, "") + `  <icon src="` + xmlEscape(u) + "\" />\n"
		}
	}
	return body
}

// lowPower reports whether an OTA channel's call sign is a low-power or
// class-A station (KZSD-LD), which often reuses a full-power station's number.
func lowPower(body string) bool { return lowPowerRE.MatchString(body) }

// otaLogos reads the ota_logos file; a missing or bad file means no logos.
func (r *Relay) otaLogos() map[string]string {
	logos := map[string]string{}
	if r.cfg.OTALogos == "" {
		return logos
	}
	data, err := os.ReadFile(r.cfg.OTALogos)
	if err == nil {
		err = json.Unmarshal(data, &logos)
	}
	if err != nil {
		log.Printf("ota_logos %s: %v (antenna channels keep Schedules Direct logos)", r.cfg.OTALogos, err)
	}
	return logos
}

// insertXMLTV adds <channel> elements before the first <programme> (XMLTV
// order) and <programme> elements before </tv>.
func insertXMLTV(base []byte, chans, progs string) []byte {
	out := string(base)
	at := strings.Index(out, "<programme")
	if at < 0 {
		at = strings.LastIndex(out, "</tv>")
	}
	if at < 0 {
		return base
	}
	out = out[:at] + chans + out[at:]
	end := strings.LastIndex(out, "</tv>")
	out = out[:end] + progs + out[end:]
	return []byte(out)
}

func (r *Relay) channels(w http.ResponseWriter, _ *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(map[string]any{"channels": r.sortedChannels(), "health": r.health.snapshot()})
}

// --- HDHomeRun emulation: Plex Live TV only accepts tuners. ---

// baseURL is the address Plex used to reach us, so lineup URLs point back
// at the same host without extra config.
func baseURL(req *http.Request) string {
	return "http://" + req.Host
}

func writeJSON(w http.ResponseWriter, v any) {
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(v)
}

func (r *Relay) discover(w http.ResponseWriter, req *http.Request) {
	writeDiscover(w, req, "omnituner", r.cfg.DeviceID, r.cfg.TunerCount)
}

func writeDiscover(w http.ResponseWriter, req *http.Request, name, deviceID string, tuners int) {
	base := baseURL(req)
	writeJSON(w, map[string]any{
		"FriendlyName":    name,
		"Manufacturer":    "Silicondust",
		"ModelNumber":     "HDTC-2US",
		"FirmwareName":    "hdhomeruntc_atsc",
		"FirmwareVersion": "20150826",
		"DeviceID":        deviceID,
		"DeviceAuth":      "omnituner",
		"TunerCount":      tuners,
		"BaseURL":         base,
		"LineupURL":       base + "/lineup.json",
	})
}

func (r *Relay) lineupStatus(w http.ResponseWriter, req *http.Request) { writeLineupStatus(w, req) }

func writeLineupStatus(w http.ResponseWriter, _ *http.Request) {
	writeJSON(w, map[string]any{
		"ScanInProgress": 0,
		"ScanPossible":   1,
		"Source":         "Cable",
		"SourceList":     []string{"Cable"},
	})
}

type lineupEntry struct {
	GuideNumber string `json:"GuideNumber"`
	GuideName   string `json:"GuideName"`
	URL         string `json:"URL"`
}

func (r *Relay) lineup(w http.ResponseWriter, req *http.Request) {
	base := baseURL(req)
	chans := r.sortedChannels()
	out := make([]lineupEntry, 0, len(chans))
	for _, c := range chans {
		out = append(out, lineupEntry{GuideNumber: c.MTA, GuideName: r.cfg.displayName(c.Name), URL: base + "/ch/" + c.ID})
	}
	writeJSON(w, out)
}

func main() {
	args := os.Args[1:]
	sync := len(args) > 0 && args[0] == "plex-sync"
	if sync {
		args = args[1:]
	}
	path := "config.json"
	if len(args) > 0 {
		path = args[0]
	}
	r, err := loadConfig(path)
	if err == nil && sync {
		// Plex reads the lineup and guide from the running omnituner; this
		// only tells Plex to save them.
		if err := r.plexSync(os.Stdout); err != nil {
			log.Fatalf("plex-sync: %v", err)
		}
		return
	}
	if err != nil {
		log.Fatalf("config: %v", err)
	}
	var subs []string
	for _, u := range r.cfg.Subscriptions {
		subs = append(subs, u.Name)
	}
	log.Printf("omnituner starting: port=%d subscriptions=%s tuners=%d",
		r.cfg.Port, strings.Join(subs, ","), r.cfg.TunerCount)
	if r.showImages != nil {
		log.Printf("show images: on (TMDB)")
	}
	if proxyURL != "" {
		u, _ := parseProxy(proxyURL)
		log.Printf("proxy: on (%s); internet traffic goes through it, Plex traffic does not", u.Host)
	}
	if cc := r.cfg.Custom; cc != nil && len(cc.Channels) > 0 {
		cr := newCustomRelay(cc)
		go func() {
			log.Printf("custom tuner listening on :%d (%d channels, %d tuners)", cc.Port, len(cc.Channels), cc.TunerCount)
			if err := http.ListenAndServe(fmt.Sprintf(":%d", cc.Port), cr.mux()); err != nil {
				log.Fatalf("custom tuner: %v", err)
			}
		}()
	}

	stop := make(chan struct{})
	go r.refreshM3ULoop(stop)
	go r.probeLoop(stop)

	mux := http.NewServeMux()
	mux.HandleFunc("/ch/", func(w http.ResponseWriter, req *http.Request) {
		m := chanIDRE.FindStringSubmatch(req.URL.Path)
		if m == nil {
			http.Error(w, "want /ch/<id>", http.StatusBadRequest)
			return
		}
		r.streamChannel(w, req, m[1])
	})
	mux.HandleFunc("/epg.xml", r.epg)
	mux.HandleFunc("/discover.json", r.discover)
	mux.HandleFunc("/lineup_status.json", r.lineupStatus)
	mux.HandleFunc("/lineup.json", r.lineup)
	mux.HandleFunc("/channels", r.channels)
	mux.HandleFunc("/healthz", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		json.NewEncoder(w).Encode(map[string]any{
			"health":   r.health.snapshot(),
			"channels": len(r.chans),
			"epg_hash": fmt.Sprintf("%x", sha256.Sum256(r.epgCacheBytes()))[:12],
		})
	})
	mux.HandleFunc("/status.json", r.statusJSON)
	mux.HandleFunc("/", statusPage)
	srv := &http.Server{Addr: fmt.Sprintf(":%d", r.cfg.Port), Handler: mux}
	log.Printf("listening on :%d", r.cfg.Port)
	if err := srv.ListenAndServe(); err != nil {
		log.Fatal(err)
	}
}

func (r *Relay) epgCacheBytes() []byte {
	r.epgCache.mu.Lock()
	defer r.epgCache.mu.Unlock()
	return r.epgCache.bytes
}
