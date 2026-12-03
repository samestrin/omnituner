package main

// Custom channels: 24/7 web streams (Rumble, YouTube) served from a second
// fake HDHomeRun on its own port, so they use their own tuner count and never
// take the IPTV failover slots. Each stream is remuxed to MPEG-TS by ffmpeg
// (no re-encode). While a channel is offline, an "offline" image is played
// instead, and the stream is looked up again, so Plex keeps the channel open.

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/url"
	"os/exec"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"
)

type CustomChannel struct {
	Number       string `json:"number,omitempty"`   // optional fixed number, e.g. "2001.1"
	Category     string `json:"category,omitempty"` // put at the end of this category's block
	NextTo       string `json:"next_to,omitempty"`  // name of another web channel: numbered right after it (.2, .3 ...)
	Name         string `json:"name"`
	Type         string `json:"type"` // youtube, rumble, kick or hls
	URL          string `json:"url"`  // Rumble channel page or video; YouTube .../live URL
	OfflineImage string `json:"offline_image,omitempty"`
	Logo         string `json:"logo,omitempty"` // guide icon URL (must be public: Plex will not load LAN images)
}

type CustomConfig struct {
	Port         int             `json:"port"`
	DeviceID     string          `json:"device_id"`
	TunerCount   int             `json:"tuner_count"`
	FFmpeg       string          `json:"ffmpeg"`
	YtDlp        string          `json:"ytdlp"`
	OfflineImage string          `json:"offline_image"`
	Channels     []CustomChannel `json:"channels"`

	splice bool // from the main config's "splice"
}

const (
	resolveCacheTTL = 20 * time.Minute // HLS URLs from yt-dlp expire after a few hours
	rwTimeout       = "10000000"       // ffmpeg: give up on a stalled input after 10 s (microseconds)
)

var errOffline = errors.New("channel offline")

// customTypes: youtube, rumble and kick are looked up with yt-dlp, which
// picks the best stream up to 1080p ("rumble" channel pages are first
// resolved to the video that is live now). "hls" is any direct .m3u8 URL
// (free TV services, stations), handed to ffmpeg as is.
var customTypes = map[string]bool{"youtube": true, "rumble": true, "kick": true, "hls": true}

// Variables so tests can shorten them.
var (
	slateRetry = 20 * time.Second // how long the offline image plays before the next try
	shortRun   = 15 * time.Second // a live run shorter than this counts as a failure
	liveStall  = 4 * time.Second  // no video out for this long: stop ffmpeg and reconnect (some Plex apps give up after about 9 s)
	hlsStall   = 12 * time.Second // the same for HLS inputs, which arrive in pieces of a few seconds with normal pauses between them
	liveStart  = 20 * time.Second // a new feed may take this long to send its first video
)

func (c *CustomConfig) setDefaults() error {
	if c == nil {
		return nil
	}
	if c.Port == 0 {
		c.Port = 8481
	}
	if c.DeviceID == "" {
		c.DeviceID = "1A2B3C4E"
	}
	if c.TunerCount == 0 {
		c.TunerCount = 2
	}
	if c.FFmpeg == "" {
		c.FFmpeg = "ffmpeg"
	}
	if c.YtDlp == "" {
		c.YtDlp = "yt-dlp"
	}
	if c.OfflineImage == "" {
		c.OfflineImage = defaultOfflineImage()
	}
	for _, ch := range c.Channels {
		if ch.URL == "" || (ch.Number == "" && ch.Category == "" && ch.NextTo == "") {
			return fmt.Errorf("custom channel %q needs url and a number, category or next_to", ch.Name)
		}
		if !customTypes[ch.Type] {
			return fmt.Errorf("custom channel %q: type must be youtube, rumble, kick or hls", ch.Name)
		}
	}
	return nil
}

// numberCustom gives channels with a category (and no fixed number) the last
// numbers of that category's block, in config order, and returns the majors
// they use so IPTV numbering skips them.
func (c *CustomConfig) numberCustom(cats []Category) (map[int]bool, error) {
	reserved := map[int]bool{}
	if c == nil {
		return reserved, nil
	}
	block := map[string]Category{}
	for _, cat := range cats {
		block[cat.Name] = cat
	}
	seen := map[string]bool{}
	count := map[string]int{}
	for _, ch := range c.Channels {
		if ch.Number == "" && ch.NextTo == "" {
			count[ch.Category]++
		}
	}
	next := map[string]int{}
	for i := range c.Channels {
		ch := &c.Channels[i]
		if ch.NextTo != "" {
			continue // numbered below, once its partner has a number
		}
		if ch.Number == "" {
			cat, ok := block[ch.Category]
			if !ok {
				return nil, fmt.Errorf("custom channel %q: unknown category %q", ch.Name, ch.Category)
			}
			maj := cat.End - count[ch.Category] + 1 + next[ch.Category]
			if maj < cat.Start {
				return nil, fmt.Errorf("category %q is too small for its %d web channels", ch.Category, count[ch.Category])
			}
			next[ch.Category]++
			ch.Number = fmt.Sprintf("%d.1", maj)
		}
		parts := strings.SplitN(ch.Number, ".", 2)
		maj, err := strconv.Atoi(parts[0])
		if err != nil {
			return nil, fmt.Errorf("custom channel %q: bad number %q", ch.Name, ch.Number)
		}
		if seen[ch.Number] {
			return nil, fmt.Errorf("custom channel number %s used twice", ch.Number)
		}
		seen[ch.Number] = true
		// IPTV channels are always major.1; a web channel numbered e.g. 707.2
		// sits right after IPTV 707.1 and leaves that number alone.
		if len(parts) == 1 || parts[1] == "1" {
			reserved[maj] = true
		}
	}
	// next_to: same major as the partner, next free minor (.2, .3 ...).
	byName := map[string]string{}
	for _, ch := range c.Channels {
		if ch.Number != "" {
			byName[ch.Name] = ch.Number
		}
	}
	for i := range c.Channels {
		ch := &c.Channels[i]
		if ch.NextTo == "" {
			continue
		}
		partner, ok := byName[ch.NextTo]
		if !ok {
			return nil, fmt.Errorf("custom channel %q: next_to %q is not a numbered web channel", ch.Name, ch.NextTo)
		}
		maj := strings.SplitN(partner, ".", 2)[0]
		for n := 2; ; n++ {
			if num := maj + "." + strconv.Itoa(n); !seen[num] {
				seen[num] = true
				ch.Number = num
				break
			}
		}
	}
	return reserved, nil
}

type customRelay struct {
	cfg *CustomConfig

	mu    sync.Mutex
	cache map[string]resolved // channel number -> resolved stream

	// resolve is replaceable in tests.
	resolve func(ctx context.Context, ch CustomChannel) ([]string, error)
}

type resolved struct {
	urls []string
	at   time.Time
}

func newCustomRelay(cfg *CustomConfig) *customRelay {
	c := &customRelay{cfg: cfg, cache: map[string]resolved{}}
	c.resolve = c.resolveStream
	return c
}

func (c *customRelay) channel(number string) (CustomChannel, bool) {
	for _, ch := range c.cfg.Channels {
		if ch.Number == number {
			return ch, true
		}
	}
	return CustomChannel{}, false
}

// --- lookup ---

var (
	rumbleVideoRE = regexp.MustCompile(`"url":"(https://rumble\.com/v[^"]+)"`)
	rumbleLiveRE  = regexp.MustCompile(`"live":true`)
)

// rumbleLiveURL returns the URL of the video that is live now on a Rumble
// channel page, or "" if none is. In the page JSON each video object has its
// "url" before its "live" flag.
func rumbleLiveURL(page string) string {
	page = strings.ReplaceAll(page, `\/`, `/`)
	loc := rumbleLiveRE.FindStringIndex(page)
	if loc == nil {
		return ""
	}
	urls := rumbleVideoRE.FindAllStringSubmatch(page[:loc[0]], -1)
	if len(urls) == 0 {
		return ""
	}
	return urls[len(urls)-1][1]
}

func isRumbleChannelPage(u string) bool {
	return strings.Contains(u, "rumble.com/c/") || strings.Contains(u, "rumble.com/user/")
}

// ytdlpFormat prefers one stream with picture and sound. YouTube often only
// offers them apart (always, when yt-dlp has no JavaScript runtime), so the
// fallback is H.264 video + audio, joined by ffmpeg without re-encoding; then
// any video + audio (some HLS feeds, like Pluto, do not label the codec).
const ytdlpFormat = "best[height<=1080][vcodec^=avc1][acodec!=none]/best[height<=1080][acodec!=none]/bv*[height<=1080][vcodec^=avc1]+ba/bv*[height<=1080]+ba/bv*+ba/best"

// ytdlpArgs looks up the stream URLs of page. With a proxy, yt-dlp uses it
// too: YouTube stream URLs only play from the address that asked for them,
// and ffmpeg uses the same proxy.
func ytdlpArgs(page string) []string {
	args := []string{"--no-warnings", "-g", "-f", ytdlpFormat}
	if proxyURL != "" {
		args = append(args, "--proxy", proxyURL)
	}
	return append(args, page)
}

// resolveStream turns a channel's page URL into playable stream URLs: one
// (picture and sound together) or two (picture, then sound).
func (c *customRelay) resolveStream(ctx context.Context, ch CustomChannel) ([]string, error) {
	c.mu.Lock()
	if r, ok := c.cache[ch.Number]; ok && time.Since(r.at) < resolveCacheTTL {
		c.mu.Unlock()
		return r.urls, nil
	}
	c.mu.Unlock()

	if ch.Type == "hls" { // a direct stream: ffmpeg reads the master playlist itself
		return []string{ch.URL}, nil
	}
	page := ch.URL
	if ch.Type == "rumble" && isRumbleChannelPage(ch.URL) {
		body, err := fetchPage(ctx, ch.URL)
		if err != nil {
			return nil, err
		}
		if page = rumbleLiveURL(body); page == "" {
			return nil, errOffline
		}
	}
	cctx, cancel := context.WithTimeout(ctx, 90*time.Second)
	defer cancel()
	out, err := exec.CommandContext(cctx, c.cfg.YtDlp, ytdlpArgs(page)...).Output()
	if err != nil {
		return nil, fmt.Errorf("%w (yt-dlp: %v)", errOffline, err)
	}
	urls := parseURLs(string(out))
	if len(urls) == 0 {
		return nil, errOffline
	}
	c.mu.Lock()
	c.cache[ch.Number] = resolved{urls: urls, at: time.Now()}
	c.mu.Unlock()
	return urls, nil
}

// parseURLs keeps the first two http(s) lines of yt-dlp -g output.
func parseURLs(out string) []string {
	var urls []string
	for _, l := range strings.Split(out, "\n") {
		if l = strings.TrimSpace(l); strings.HasPrefix(l, "http") && len(urls) < 2 {
			urls = append(urls, l)
		}
	}
	return urls
}

func (c *customRelay) forget(number string) {
	c.mu.Lock()
	delete(c.cache, number)
	c.mu.Unlock()
}

func fetchPage(ctx context.Context, u string) (string, error) {
	cctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(cctx, "GET", u, nil)
	if err != nil {
		return "", err
	}
	req.Header.Set("User-Agent", "Mozilla/5.0")
	resp, err := httpClient.Do(req)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	if resp.StatusCode != 200 {
		return "", fmt.Errorf("%s: status %d", u, resp.StatusCode)
	}
	b, err := io.ReadAll(io.LimitReader(resp.Body, 8<<20))
	return string(b), err
}

// --- streaming ---

func liveArgs(urls []string) []string {
	args := []string{"-hide_banner", "-loglevel", "error", "-rw_timeout", rwTimeout, "-i", urls[0]}
	if len(urls) > 1 { // separate picture and sound
		return append(args, "-rw_timeout", rwTimeout, "-i", urls[1], "-map", "0:v:0", "-map", "1:a:0", "-c", "copy", "-f", "mpegts", "pipe:1")
	}
	// No -map: ffmpeg picks the highest-resolution video and the best audio,
	// also from an HLS master playlist with separate audio (Pluto). Captions
	// and data tracks (SCTE-35, ID3) are dropped.
	return append(args, "-sn", "-dn", "-c", "copy", "-f", "mpegts", "pipe:1")
}

// slateArgs plays an image with a turning loader ring and silent audio,
// encoded to match a typical live stream (1080p H.264 + AAC) so Plex can
// switch between them. The ring sits in the space the built-in images keep
// free below their text.
func slateArgs(image string, d time.Duration) []string {
	return slateArgsFor(image, d, defaultFormat)
}

// slateArgsFor is slateArgs in a given picture size and frame rate. The
// picture is laid out at 1920x1080, then scaled.
func slateArgsFor(image string, d time.Duration, f videoFormat) []string {
	return []string{"-hide_banner", "-loglevel", "error",
		"-re", "-loop", "1", "-framerate", f.rate, "-i", image,
		"-re", "-loop", "1", "-framerate", f.rate, "-i", spinnerImage(),
		"-f", "lavfi", "-i", "anullsrc=r=48000:cl=stereo",
		"-t", fmt.Sprintf("%.0f", d.Seconds()),
		"-filter_complex", "[0:v]scale=1920:1080,format=yuv420p[bg];" +
			"[1:v]format=rgba,rotate=a=1.6*PI*t:c=none[ring];" +
			fmt.Sprintf("[bg][ring]overlay=x=(W-w)/2:y=900:shortest=1,scale=%d:%d,setsar=1,format=yuv420p[v]", f.width, f.height),
		"-map", "[v]", "-map", "2:a",
		"-c:v", "libx264", "-preset", "veryfast", "-g", "60",
		"-c:a", "aac", "-b:a", "64k", "-f", "mpegts", "pipe:1"}
}

// runFFmpeg copies ffmpeg's stdout to w until ffmpeg exits or ctx ends.
func (c *customRelay) runFFmpeg(ctx context.Context, tag string, w io.Writer, args []string) error {
	return runFFmpeg(ctx, c.cfg.FFmpeg, tag, w, args)
}

// runFFmpeg runs ffmpeg and copies its stdout to w until it exits or ctx ends.
// Its stderr is logged under tag (the channel).
func runFFmpeg(ctx context.Context, bin, tag string, w io.Writer, args []string) error {
	cmd := exec.CommandContext(ctx, bin, args...)
	cmd.Env = proxyEnv()
	out, err := cmd.StdoutPipe()
	if err != nil {
		return err
	}
	stderr, _ := cmd.StderrPipe()
	if err := cmd.Start(); err != nil {
		return err
	}
	logged := make(chan struct{})
	go func() {
		logFFmpeg(tag, stderr)
		close(logged)
	}()
	_, copyErr := io.Copy(w, out)
	if copyErr != nil {
		cmd.Process.Kill() //nolint: errcheck — the writer is gone; stop ffmpeg so stderr closes
	}
	<-logged // all stderr read before Wait closes the pipe
	waitErr := cmd.Wait()
	if copyErr != nil {
		return copyErr
	}
	return waitErr
}

var errNoVideo = errors.New("no video sent")

// runLive is runFFmpeg for a live feed, with a watchdog: when ffmpeg sends
// nothing for liveStall, it is stopped so the caller reconnects before the
// Plex client gives up (about 14 s). A new feed gets liveStart to send its
// first video, so a slow start is not cut off and sources do not flip back
// and forth while a source is down. This catches a source that keeps the
// connection open but sends nothing ffmpeg can pass on, which -rw_timeout
// does not. A pause because Plex is not reading does not count.
// stallLimit is how long a live feed may send no video. An HLS input (a
// .m3u8 playlist) delivers its video in pieces of a few seconds, and ffmpeg
// waits for each new piece, so a pause of several seconds is normal there.
func stallLimit(args []string) time.Duration {
	for i := 0; i+1 < len(args); i++ {
		if args[i] == "-i" && isHLS(args[i+1]) {
			return hlsStall
		}
	}
	return liveStall
}

func isHLS(u string) bool {
	if p, err := url.Parse(u); err == nil {
		u = p.Path
	}
	return strings.HasSuffix(strings.ToLower(u), ".m3u8")
}

func runLive(ctx context.Context, bin, tag string, w *countWriter, out io.Writer, args []string) error {
	rctx, cancel := context.WithCancel(ctx)
	began, limit, grace, every := time.Now(), stallLimit(args), liveStart, stallCheck
	if _, ok := w.ResponseWriter.(*trShim); ok && limit < hlsStall {
		// A translated channel feeds a delay buffer, not Plex: a short pause
		// is hidden there, and a reconnect costs more than it saves.
		limit = hlsStall
	}
	sent0 := w.sent()
	// A new feed has sent nothing until its first audio or video goes out.
	// Stream tables (PAT/PMT) go out at once and do not count.
	nothingYet := func() bool { return w.sent() == sent0 }
	if sp, ok := out.(*splicer); ok {
		nothingYet = func() bool { return !sp.videoOut.Load() }
	}
	stalled, watched := false, make(chan struct{})
	go func() {
		defer close(watched)
		t := time.NewTicker(every)
		defer t.Stop()
		for {
			select {
			case <-rctx.Done():
				return
			case now := <-t.C:
				writing, d := w.state(now)
				if since := now.Sub(began); since < d {
					d = since // count only this run
				}
				max := limit
				if nothingYet() {
					max = grace // nothing sent yet: the feed is still starting
				}
				if !writing && d >= max {
					log.Printf("%s: no video for %s, reconnecting", tag, d.Round(time.Second))
					stalled = true
					cancel()
					return
				}
			}
		}
	}()
	err := runFFmpeg(rctx, bin, tag, out, args)
	cancel()
	<-watched // the watchdog has stopped; stalled is safe to read
	if stalled {
		return errNoVideo
	}
	return err
}

// stream serves one channel until the client disconnects: live when the
// stream resolves, the offline image when it does not, looked up again after
// each failure.
func (c *customRelay) stream(w http.ResponseWriter, req *http.Request, ch CustomChannel) {
	ctx := req.Context()
	w.Header().Set("Content-Type", "video/mp2t")
	w.Header().Set("Cache-Control", "no-store")
	image := ch.OfflineImage
	if image == "" {
		image = c.cfg.OfflineImage
	}
	tag := "custom " + ch.Number
	cw, end := session(fmt.Sprintf("%s (%s)", tag, ch.Name), req.RemoteAddr, w)
	defer end("client closed")
	defer trackSession(cw, liveSession{Kind: "web", ID: ch.Number, Number: ch.Number, Name: ch.Name, Client: req.RemoteAddr})()
	out, run := sessionOut(c.cfg.splice, cw, tag)
	for ctx.Err() == nil {
		urls, err := c.resolve(ctx, ch)
		if err == nil {
			start, sent := time.Now(), cw.sent()
			log.Printf("%s: live", tag)
			cw.setSource("live")
			extra := run(strings.Join(urls, " "))
			err = runLive(ctx, c.cfg.FFmpeg, tag, cw, out, append(extra, liveArgs(urls)...))
			if ctx.Err() != nil {
				return
			}
			c.forget(ch.Number) // the stream may have a new id or URL now
			// A run counts as working only if it lasted and sent video.
			if time.Since(start) >= shortRun && cw.sent() > sent {
				log.Printf("%s: live ended after %s, %s (%v), looking up again", tag, time.Since(start).Round(time.Second), mb(cw.sent()-sent), err)
				continue
			}
		}
		slate := image
		cw.setSource("offline image")
		if vpnDown(ctx) {
			slate = vpnDownImage()
			cw.setSource("VPN down image")
			log.Printf("%s: offline (%v) and the VPN is down, playing VPN image", tag, err)
		} else {
			log.Printf("%s: offline (%v), playing offline image", tag, err)
		}
		run(slateKey)
		if err := c.runFFmpeg(ctx, tag, out, slateArgs(slate, slateRetry)); err != nil && ctx.Err() == nil {
			log.Printf("%s: offline image failed: %v", tag, err)
			select { // avoid a tight loop if ffmpeg itself is broken
			case <-ctx.Done():
			case <-time.After(5 * time.Second):
			}
		}
	}
}

// --- HDHomeRun device + guide ---

func (c *customRelay) lineup(w http.ResponseWriter, req *http.Request) {
	base := baseURL(req)
	out := make([]lineupEntry, 0, len(c.cfg.Channels))
	for _, ch := range c.cfg.Channels {
		out = append(out, lineupEntry{GuideNumber: ch.Number, GuideName: ch.Name, URL: base + "/custom/" + ch.Number})
	}
	writeJSON(w, out)
}

func (c *customRelay) mux() *http.ServeMux {
	m := http.NewServeMux()
	m.HandleFunc("/discover.json", func(w http.ResponseWriter, req *http.Request) {
		writeDiscover(w, req, "omnituner web", c.cfg.DeviceID, c.cfg.TunerCount)
	})
	m.HandleFunc("/lineup_status.json", writeLineupStatus)
	m.HandleFunc("/lineup.json", c.lineup)
	m.HandleFunc("/custom/", func(w http.ResponseWriter, req *http.Request) {
		ch, ok := c.channel(strings.TrimPrefix(req.URL.Path, "/custom/"))
		if !ok {
			http.Error(w, "unknown channel", http.StatusNotFound)
			return
		}
		c.stream(w, req, ch)
	})
	return m
}

const xmltvTime = "20060102150405 -0700"

// customGuide returns XMLTV <channel> and <programme> elements: one-hour
// blocks named after the channel, from the start of this hour for 7 days.
func customGuide(chans []CustomChannel, now time.Time) (string, string) {
	var cs, ps strings.Builder
	start := now.UTC().Truncate(time.Hour)
	for _, ch := range chans {
		name := xmlEscape(ch.Name)
		icon := ""
		if ch.Logo != "" {
			icon = "    <icon src=\"" + xmlEscape(ch.Logo) + "\" />\n"
		}
		fmt.Fprintf(&cs, "  <channel id=\"%s\">\n    <display-name>%s</display-name>\n    <display-name>%s</display-name>\n%s  </channel>\n", ch.Number, name, ch.Number, icon)
		for h := 0; h < 7*24; h++ {
			t := start.Add(time.Duration(h) * time.Hour)
			fmt.Fprintf(&ps, "  <programme start=\"%s\" stop=\"%s\" channel=\"%s\">\n    <title>%s</title>\n    <desc>Live stream. Shows an offline screen when the stream is down.</desc>\n  </programme>\n",
				t.Format(xmltvTime), t.Add(time.Hour).Format(xmltvTime), ch.Number, name)
		}
	}
	return cs.String(), ps.String()
}

var xmlEscaper = strings.NewReplacer("&", "&amp;", "<", "&lt;", ">", "&gt;", `"`, "&quot;")

func xmlEscape(s string) string { return xmlEscaper.Replace(s) }

var xmlUnescaper = strings.NewReplacer("&amp;", "&", "&lt;", "<", "&gt;", ">", "&quot;", `"`, "&#039;", "'", "&apos;", "'")

func xmlUnescape(s string) string { return xmlUnescaper.Replace(s) }
