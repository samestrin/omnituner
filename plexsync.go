package main

// plex-sync: saves omnituner's channel lists in Plex. Plex keeps, per tuner
// device, which channels are enabled and which guide channel each one maps
// to. omnituner's lineup changes (new channels, new numbers), and Plex only
// picks that up when the list is saved again. These are the same calls the
// Plex web app makes.

import (
	"crypto/tls"
	"encoding/xml"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/url"
	"os"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
)

// PlexConfig is the "plex" block in config.json.
type PlexConfig struct {
	URL         string `json:"url"`          // e.g. https://plex.example:32400
	Token       string `json:"token"`        // prefer the PLEX_TOKEN environment variable
	DVR         int    `json:"dvr"`          // DVR key; default: the DVR that holds omnituner's tuner
	TunerURL    string `json:"tuner_url"`    // how Plex reaches omnituner, e.g. http://10.0.0.5 (needed only to add a tuner Plex does not know)
	InsecureTLS bool   `json:"insecure_tls"` // accept Plex's self-signed certificate
	AutoSync    bool   `json:"auto_sync"`    // sync after start-up and whenever the lineup changes
}

// plexURLLimit is where Plex starts rejecting a channel map: it sends the
// whole list in one URL and answers 400 past about 32 KB.
const plexURLLimit = 32000

var (
	plexGuideWait = 5 * time.Minute  // longest wait for Plex to load the guide
	plexPoll      = 10 * time.Second // how often to check
)

type plexClient struct {
	base, token string
	hc          *http.Client
}

func newPlexClient(pc *PlexConfig) (*plexClient, error) {
	if pc == nil || pc.URL == "" {
		return nil, fmt.Errorf(`config needs "plex": {"url": ...}`)
	}
	token := os.Getenv("PLEX_TOKEN")
	if token == "" {
		token = pc.Token
	}
	if token == "" {
		return nil, fmt.Errorf("set the PLEX_TOKEN environment variable (or plex.token)")
	}
	tr := http.DefaultTransport.(*http.Transport).Clone()
	if pc.InsecureTLS {
		tr.TLSClientConfig = &tls.Config{InsecureSkipVerify: true}
	}
	return &plexClient{base: strings.TrimRight(pc.URL, "/"), token: token, hc: &http.Client{Transport: tr, Timeout: 2 * time.Minute}}, nil
}

// call sends one request. rawQuery is used as is (Plex needs raw [ ] in
// channel map keys); the token is added.
func (p *plexClient) call(method, path, rawQuery string) ([]byte, error) {
	q := rawQuery
	if q != "" {
		q += "&"
	}
	q += "X-Plex-Token=" + url.QueryEscape(p.token)
	req, err := http.NewRequest(method, p.base+path, nil)
	if err != nil {
		return nil, err
	}
	req.URL.RawQuery = q
	req.Header.Set("Accept", "application/xml")
	resp, err := p.hc.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(io.LimitReader(resp.Body, 32<<20))
	if resp.StatusCode != 200 {
		return nil, fmt.Errorf("%s %s: HTTP %d", method, path, resp.StatusCode)
	}
	return body, nil
}

type plexDevice struct {
	Key      string        `xml:"key,attr"`
	UUID     string        `xml:"uuid,attr"`
	URI      string        `xml:"uri,attr"`
	ParentID string        `xml:"parentID,attr"`
	Mappings []plexMapping `xml:"ChannelMapping"`
}

type plexMapping struct {
	ChannelKey string `xml:"channelKey,attr"`
	DeviceID   string `xml:"deviceIdentifier,attr"`
	LineupID   string `xml:"lineupIdentifier,attr"`
	Enabled    string `xml:"enabled,attr"`
}

type plexDVR struct {
	Key     string       `xml:"key,attr"`
	Lineup  string       `xml:"lineup,attr"`
	Devices []plexDevice `xml:"Device"`
}

type plexContainer struct {
	DVRs     []plexDVR     `xml:"Dvr"`
	Devices  []plexDevice  `xml:"Device"`
	Mappings []plexMapping `xml:"ChannelMapping"`
}

func (p *plexClient) get(path, q string) (*plexContainer, error) {
	b, err := p.call("GET", path, q)
	if err != nil {
		return nil, err
	}
	var c plexContainer
	if err := xml.Unmarshal(b, &c); err != nil {
		return nil, fmt.Errorf("%s: %w", path, err)
	}
	return &c, nil
}

// omniTuner is one of omnituner's tuner devices as Plex knows it.
type omniTuner struct {
	label string // "IPTV" or "web"
	uuid  string
	port  int
}

func hdhrUUID(deviceID string) string { return "device://tv.plex.grabbers.hdhomerun/" + deviceID }

func (r *Relay) omniTuners() []omniTuner {
	ts := []omniTuner{{"IPTV", hdhrUUID(r.cfg.DeviceID), r.cfg.Port}}
	if cc := r.cfg.Custom; cc != nil && len(cc.Channels) > 0 {
		ts = append(ts, omniTuner{"web", hdhrUUID(cc.DeviceID), cc.Port})
	}
	return ts
}

// plexSync runs the whole sync and returns a short report.
func (r *Relay) plexSync(out io.Writer) error {
	p, err := newPlexClient(r.cfg.Plex)
	if err != nil {
		return err
	}
	tuners := r.omniTuners()

	// 1. The DVR.
	dvrs, err := p.get("/livetv/dvrs", "")
	if err != nil {
		return err
	}
	dvr, err := pickDVR(dvrs.DVRs, r.cfg.Plex.DVR, tuners[0].uuid)
	if err != nil {
		return err
	}
	fmt.Fprintf(out, "DVR %s, guide %s\n", dvr.Key, dvr.Lineup)

	// 2. Tuners Plex does not have in this DVR: register if needed, then add.
	inDVR := map[string]string{} // uuid -> device key
	for _, d := range dvr.Devices {
		inDVR[d.UUID] = d.Key
	}
	var missing []omniTuner
	for _, t := range tuners {
		if _, ok := inDVR[t.uuid]; !ok {
			missing = append(missing, t)
		}
	}
	known := map[string]string{}
	if len(missing) > 0 {
		all, err := p.get("/media/grabbers/devices", "")
		if err != nil {
			return err
		}
		for _, d := range all.Devices {
			known[d.UUID] = d.Key
		}
	}
	for _, t := range missing {
		key, ok := known[t.uuid]
		if !ok {
			if r.cfg.Plex.TunerURL == "" {
				return fmt.Errorf("Plex does not know the %s tuner; set plex.tuner_url (how Plex reaches omnituner, e.g. http://10.0.0.5)", t.label)
			}
			uri := fmt.Sprintf("%s:%d", strings.TrimRight(r.cfg.Plex.TunerURL, "/"), t.port)
			reg, err := p.get("/media/grabbers/tv.plex.grabbers.hdhomerun/devices", "uri="+url.QueryEscape(uri))
			if err == nil && len(reg.Devices) == 0 {
				err = fmt.Errorf("Plex found no device at %s", uri)
			}
			if err != nil {
				return fmt.Errorf("register %s tuner: %w", t.label, err)
			}
			key = reg.Devices[0].Key
			fmt.Fprintf(out, "registered %s tuner at %s (device %s)\n", t.label, uri, key)
		}
		inDVR[t.uuid] = key
	}

	// 3. Plex suggests channel matches from the guide it has loaded, so load
	// the current guide first and wait until it covers the lineup.
	if _, err := p.call("POST", "/livetv/dvrs/"+dvr.Key+"/reloadGuide", ""); err != nil {
		return err
	}
	maps := map[string][]plexMapping{}
	deadline := time.Now().Add(plexGuideWait)
	for {
		ready := true
		for _, t := range tuners {
			m, err := p.get("/livetv/epg/channelmap", "device="+url.QueryEscape(t.uuid)+"&lineup="+url.QueryEscape(dvr.Lineup))
			if err != nil {
				return err
			}
			maps[t.uuid] = m.Mappings
			if matched(m.Mappings) < len(m.Mappings) {
				ready = false
			}
		}
		if ready || time.Now().After(deadline) {
			break
		}
		time.Sleep(plexPoll)
	}

	// 4. Save each tuner's list, then add new tuners to the DVR.
	for _, t := range tuners {
		key := inDVR[t.uuid]
		q, n := channelMapQuery(maps[t.uuid])
		if len(q) > plexURLLimit {
			return fmt.Errorf("%s tuner: %d channels make a %d-byte request; Plex accepts about %d bytes (roughly 470 channels). Remove channels with exclude_channels or exclude_categories",
				t.label, n, len(q), plexURLLimit)
		}
		if _, err := p.call("PUT", "/media/grabbers/devices/"+key+"/channelmap", q); err != nil {
			return fmt.Errorf("%s tuner: %w", t.label, err)
		}
		for _, m := range missing {
			if m.uuid == t.uuid {
				if _, err := p.call("PUT", "/livetv/dvrs/"+dvr.Key+"/devices/"+key, ""); err != nil {
					return fmt.Errorf("add %s tuner to DVR %s: %w", t.label, dvr.Key, err)
				}
				fmt.Fprintf(out, "added %s tuner to DVR %s\n", t.label, dvr.Key)
			}
		}
		fmt.Fprintf(out, "%s tuner: %d channels, %d matched to the guide, %d enabled\n", t.label, len(maps[t.uuid]), matched(maps[t.uuid]), n)
	}

	// 5. Reload so the guide shows the saved list.
	if _, err := p.call("POST", "/livetv/dvrs/"+dvr.Key+"/reloadGuide", ""); err != nil {
		return err
	}
	fmt.Fprintln(out, "guide reload started")
	return nil
}

func pickDVR(dvrs []plexDVR, want int, iptvUUID string) (plexDVR, error) {
	if want != 0 {
		for _, d := range dvrs {
			if d.Key == strconv.Itoa(want) {
				return d, nil
			}
		}
		return plexDVR{}, fmt.Errorf("Plex has no DVR %d", want)
	}
	for _, d := range dvrs {
		for _, dev := range d.Devices {
			if dev.UUID == iptvUUID {
				return d, nil
			}
		}
	}
	var xmltv []plexDVR
	for _, d := range dvrs {
		if strings.HasPrefix(d.Lineup, "lineup://tv.plex.providers.epg.xmltv/") {
			xmltv = append(xmltv, d)
		}
	}
	if len(xmltv) == 1 {
		return xmltv[0], nil
	}
	return plexDVR{}, fmt.Errorf("no Plex DVR holds the omnituner tuner yet; set it up first (docs/plex-setup.md) or set plex.dvr")
}

func matched(ms []plexMapping) int {
	n := 0
	for _, m := range ms {
		if m.ChannelKey != "" {
			n++
		}
	}
	return n
}

// channelMapQuery builds the channel map Plex expects: for each matched
// channel, channelMapping[id] and channelMappingByKey[id], plus one
// channelsEnabled list. Keys keep raw brackets; values are escaped.
func channelMapQuery(ms []plexMapping) (string, int) {
	var on []plexMapping
	for _, m := range ms {
		if m.ChannelKey != "" {
			on = append(on, m)
		}
	}
	sort.SliceStable(on, func(i, j int) bool { return numLess(on[i].DeviceID, on[j].DeviceID) })
	parts := make([]string, 0, 2*len(on)+1)
	ids := make([]string, 0, len(on))
	for _, m := range on {
		parts = append(parts,
			"channelMapping["+m.DeviceID+"]="+url.QueryEscape(m.LineupID),
			"channelMappingByKey["+m.DeviceID+"]="+url.QueryEscape(m.ChannelKey))
		ids = append(ids, m.DeviceID)
	}
	parts = append(parts, "channelsEnabled="+strings.Join(ids, ","))
	return strings.Join(parts, "&"), len(on)
}

// numLess orders "8.1" < "10.1" < "10.2".
func numLess(a, b string) bool {
	pa, pb := strings.Split(a, "."), strings.Split(b, ".")
	for i := 0; i < len(pa) && i < len(pb); i++ {
		x, e1 := strconv.Atoi(pa[i])
		y, e2 := strconv.Atoi(pb[i])
		if e1 != nil || e2 != nil {
			return a < b
		}
		if x != y {
			return x < y
		}
	}
	return len(pa) < len(pb)
}

// autoSync runs plexSync in the background when plex.auto_sync is on,
// never two at a time.
type autoSyncer struct {
	mu      sync.Mutex
	running bool
	again   bool
}

func (r *Relay) requestPlexSync() {
	if r.cfg.Plex == nil || !r.cfg.Plex.AutoSync {
		return
	}
	a := &r.autoSync
	a.mu.Lock()
	if a.running {
		a.again = true
		a.mu.Unlock()
		return
	}
	a.running = true
	a.mu.Unlock()
	go func() {
		for {
			if err := r.plexSync(logWriter{}); err != nil {
				log.Printf("plex-sync: %v", err)
			}
			a.mu.Lock()
			if !a.again {
				a.running = false
				a.mu.Unlock()
				return
			}
			a.again = false
			a.mu.Unlock()
		}
	}()
}

type logWriter struct{}

func (logWriter) Write(b []byte) (int, error) {
	log.Printf("plex-sync: %s", strings.TrimSpace(string(b)))
	return len(b), nil
}
