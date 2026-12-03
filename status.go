package main

// The status page: a read-only view of what omnituner decided and what it is
// doing (subscriptions, open sessions, the lineup with its sources and guide,
// web channels). GET / serves the page, GET /status.json its data. Nothing
// secret is sent: no stream, playlist, guide or proxy URLs, and no keys.

import (
	_ "embed"
	"net/http"
	"sort"
	"time"
)

//go:embed assets/status.html
var statusHTML []byte

// version is set at build time: -ldflags "-X main.version=v0.2.0".
var version = "dev"

var startedAt = time.Now()

const guideAheadForStatus = 24 * time.Hour

// guideShow is one show in the status page's guide summary.
type guideShow struct {
	Start time.Time `json:"start"`
	Stop  time.Time `json:"stop"`
	Title string    `json:"title"`
}

// guideSummary is, per channel number, the shows from now to a day ahead,
// and whether every one of them is only a gap block named after the channel.
type guideSummary struct {
	At     time.Time
	Shows  map[string][]guideShow
	Filler map[string]bool
}

// summarizeGuide reads the built guide once, so the page never parses it.
func summarizeGuide(xml []byte, now time.Time) guideSummary {
	s := guideSummary{At: now, Shows: map[string][]guideShow{}, Filler: map[string]bool{}}
	names := map[string]string{}
	for _, m := range chanTagRE.FindAllSubmatch(xml, -1) {
		id := string(m[1])
		if !lineupIDRE.MatchString(id) {
			continue
		}
		if d := displayNameRE.FindSubmatch(m[2]); d != nil {
			names[id] = xmlUnescape(string(d[1]))
		}
	}
	real := map[string]bool{}
	until := now.Add(guideAheadForStatus)
	for _, p := range progBlockRE.FindAll(xml, -1) {
		t := progTimesRE.FindSubmatch(p)
		if t == nil {
			continue
		}
		id := string(t[3])
		if _, ok := names[id]; !ok {
			continue
		}
		start, ok1 := parseXMLTVTime(string(t[1]))
		stop, ok2 := parseXMLTVTime(string(t[2]))
		if !ok1 || !ok2 || !stop.After(now) || !start.Before(until) {
			continue
		}
		title := ""
		if m := progTitleRE.FindSubmatch(p); m != nil {
			title = xmlUnescape(string(m[1]))
		}
		s.Shows[id] = append(s.Shows[id], guideShow{Start: start, Stop: stop, Title: title})
		if title != names[id] {
			real[id] = true
		}
	}
	for id, shows := range s.Shows {
		sort.Slice(shows, func(i, j int) bool { return shows[i].Start.Before(shows[j].Start) })
		s.Filler[id] = !real[id]
	}
	return s
}

type statusSource struct {
	Sub  string `json:"sub"`
	ID   string `json:"id"`
	Down bool   `json:"down"`
}

type statusChannel struct {
	ID         string         `json:"id"`
	Number     string         `json:"number"`
	Name       string         `json:"name"`
	Category   string         `json:"category"`
	Group      string         `json:"group,omitempty"`
	Logo       string         `json:"logo,omitempty"`
	Sources    []statusSource `json:"sources"`
	Guide      string         `json:"guide"` // "shows", "filler" or "none"
	Now        string         `json:"now,omitempty"`
	Next       []guideShow    `json:"next,omitempty"`
	Translates string         `json:"translates,omitempty"` // translated copy: the language the channel speaks
}

type statusSub struct {
	Name      string `json:"name"`
	Down      bool   `json:"down"`
	Fails     int    `json:"fails"`
	LastCheck string `json:"last_check,omitempty"`
	InUse     int    `json:"in_use"`
	Max       int    `json:"max"`
}

type statusWeb struct {
	Number   string `json:"number"`
	Name     string `json:"name"`
	Type     string `json:"type"`
	Category string `json:"category,omitempty"`
	Logo     string `json:"logo,omitempty"`
	Playing  bool   `json:"playing"`
}

type statusData struct {
	Version       string          `json:"version"`
	Started       time.Time       `json:"started"`
	LineupRefresh *time.Time      `json:"lineup_refreshed,omitempty"`
	GuideBuilt    *time.Time      `json:"guide_built,omitempty"`
	Proxy         bool            `json:"proxy"`
	ShowImages    bool            `json:"show_images"`
	Subscriptions []statusSub     `json:"subscriptions"`
	Sessions      []liveSession   `json:"sessions"`
	Channels      []statusChannel `json:"channels"`
	Web           []statusWeb     `json:"web_channels"`
}

func (r *Relay) statusData(now time.Time) statusData {
	d := statusData{Version: version, Started: startedAt, Proxy: proxyURL != "", ShowImages: r.showImages != nil}
	r.chLock.RLock()
	if !r.lineupAt.IsZero() {
		t := r.lineupAt
		d.LineupRefresh = &t
	}
	r.chLock.RUnlock()

	r.epgCache.mu.Lock()
	g := r.epgCache.guide
	r.epgCache.mu.Unlock()
	if !g.At.IsZero() {
		t := g.At
		d.GuideBuilt = &t
	}

	r.health.mu.RLock()
	usage := r.slots.usage()
	for _, u := range r.cfg.Subscriptions {
		s := statusSub{Name: u.Name, Down: r.health.down[u.Name], Fails: r.health.fails[u.Name], InUse: usage[u.Name][0], Max: usage[u.Name][1]}
		if t := r.health.lastProbe[u.Name]; !t.IsZero() {
			s.LastCheck = t.Format(time.RFC3339)
		}
		d.Subscriptions = append(d.Subscriptions, s)
	}
	down := map[string]bool{}
	for k, v := range r.health.down {
		down[k] = v
	}
	r.health.mu.RUnlock()

	d.Sessions = sessionList()
	playing := map[string]bool{}
	for _, s := range d.Sessions {
		if s.Kind == "web" {
			playing[s.Number] = true
		}
	}

	for _, c := range r.sortedChannels() {
		sc := statusChannel{ID: c.ID, Number: c.MTA, Name: c.Name, Category: c.Category, Group: c.Group, Logo: c.Logo, Guide: "none", Translates: c.From}
		for _, s := range c.Sources {
			sc.Sources = append(sc.Sources, statusSource{Sub: s.Sub, ID: s.ID, Down: down[s.Sub]})
		}
		r.guideInfo(&sc.Guide, &sc.Now, &sc.Next, g, c.MTA, now)
		d.Channels = append(d.Channels, sc)
	}
	if r.cfg.Custom != nil {
		for _, ch := range r.cfg.Custom.Channels {
			d.Web = append(d.Web, statusWeb{Number: ch.Number, Name: ch.Name, Type: ch.Type, Category: ch.Category, Logo: ch.Logo, Playing: playing[ch.Number]})
		}
	}
	if d.Subscriptions == nil {
		d.Subscriptions = []statusSub{}
	}
	if d.Channels == nil {
		d.Channels = []statusChannel{}
	}
	if d.Web == nil {
		d.Web = []statusWeb{}
	}
	return d
}

// guideInfo fills a channel's guide status, the show on now and the next two.
func (r *Relay) guideInfo(status, cur *string, next *[]guideShow, g guideSummary, num string, now time.Time) {
	shows, ok := g.Shows[num]
	if !ok {
		return
	}
	*status = "shows"
	if g.Filler[num] {
		*status = "filler"
		return // its only "shows" are gap blocks named after the channel
	}
	for _, s := range shows {
		switch {
		case !s.Start.After(now) && s.Stop.After(now):
			*cur = s.Title
		case s.Start.After(now) && len(*next) < 2:
			*next = append(*next, s)
		}
	}
}

func (r *Relay) statusJSON(w http.ResponseWriter, _ *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	writeJSON(w, r.statusData(time.Now()))
}

func statusPage(w http.ResponseWriter, req *http.Request) {
	if req.URL.Path == "/favicon.ico" {
		w.WriteHeader(http.StatusNoContent) // no icon; answers browsers quietly
		return
	}
	if req.URL.Path != "/" {
		http.NotFound(w, req)
		return
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Header().Set("Content-Security-Policy", "default-src 'self'; img-src * data:; style-src 'unsafe-inline'; script-src 'unsafe-inline'")
	w.Write(statusHTML)
}
