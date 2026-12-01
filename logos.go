package main

// Channel icons in the guide. Plex only loads public image URLs (it refuses
// LAN addresses), so the relay cannot serve fixed-up images itself. Instead:
//   1. plex_logos: a JSON list of Plex's own cloud-guide channels
//      ({title, call_sign, thumb}); a channel whose name matches one gets
//      that logo (Plex draws these well on its dark UI).
//   2. Otherwise the playlist/guide logo is kept, but a logo that is dark on
//      a see-through background is wrapped in dark_logo_url (default: the
//      public images.weserv.nl service on a white background).
//   3. Channels with no guide entry get one, so they still show a name and icon.

import (
	"context"
	"encoding/json"
	"image"
	_ "image/gif"
	_ "image/jpeg"
	_ "image/png"
	"io"
	"log"
	"net/http"
	"net/url"
	"os"
	"regexp"
	"strings"
	"sync"
	"time"
)

const (
	defaultTextLogoURL = "https://placehold.co/360x270/1e2a3a/ffffff/png?text={text}&font=roboto"
	defaultDarkLogoURL = "https://images.weserv.nl/?url={url}&bg=white&w=360&h=270&fit=contain&cbg=white"
	logoCheckPath      = "logo-check.json" // url -> dark, so each logo is checked once
)

type plexLogo struct {
	Title    string `json:"title"`
	CallSign string `json:"call_sign"`
	Thumb    string `json:"thumb"`
}

type logoFixer struct {
	byKey       map[string]string // dedupeKey(name or call sign) -> Plex logo
	override    map[string]string // dedupeKey(name) -> logo from logo_overrides ("" = none)
	darkURL     string            // "" = leave dark logos alone
	mu          sync.Mutex
	dark        map[string]bool // checked logos
	checking    bool
	onNewChecks func() // called after a check round found something
}

func newLogoFixer(plexLogosPath, darkURL string) *logoFixer {
	f := &logoFixer{byKey: map[string]string{}, override: map[string]string{}, darkURL: darkURL, dark: map[string]bool{}}
	if data, err := os.ReadFile(logoCheckPath); err == nil {
		json.Unmarshal(data, &f.dark)
	}
	if plexLogosPath == "" {
		return f
	}
	var list []plexLogo
	data, err := os.ReadFile(plexLogosPath)
	if err == nil {
		err = json.Unmarshal(data, &list)
	}
	if err != nil {
		log.Printf("plex_logos %s: %v (no Plex logos)", plexLogosPath, err)
		return f
	}
	for _, l := range list {
		if l.Thumb == "" {
			continue
		}
		for _, n := range []string{l.Title, l.CallSign} {
			if k := dedupeKey(n); k != "" {
				if _, ok := f.byKey[k]; !ok {
					f.byKey[k] = l.Thumb
				}
			}
		}
	}
	return f
}

// icon returns the icon URL to use for a channel whose current icon is cur
// (from the guide, or "" if none).
func (f *logoFixer) icon(c Channel, cur string) string {
	if u, ok := f.override[dedupeKey(c.Name)]; ok {
		return u
	}
	if u, ok := f.byKey[dedupeKey(c.Name)]; ok {
		return u
	}
	// Local stations: "US abc 10 (KGTV) San Diego" -> KGTV / KGTVDT. The
	// playlist's own logo for these is sometimes simply wrong.
	if m := callSignRE.FindStringSubmatch(strings.ToUpper(c.Name)); m != nil {
		for _, k := range []string{m[1], m[1] + "DT"} {
			if u, ok := f.byKey[k]; ok {
				return u
			}
		}
	}
	if cur == "" {
		cur = c.Logo
	}
	if cur == "" || f.darkURL == "" {
		return cur
	}
	f.mu.Lock()
	dark := f.dark[cur]
	f.mu.Unlock()
	if dark {
		return strings.Replace(f.darkURL, "{url}", url.QueryEscape(cur), 1)
	}
	return cur
}

// checkLater looks at logos not seen before, in the background.
func (f *logoFixer) checkLater(urls []string) {
	if f.darkURL == "" {
		return
	}
	f.mu.Lock()
	var todo []string
	for _, u := range urls {
		if _, seen := f.dark[u]; !seen && strings.HasPrefix(u, "http") {
			todo = append(todo, u)
		}
	}
	if len(todo) == 0 || f.checking {
		f.mu.Unlock()
		return
	}
	f.checking = true
	f.mu.Unlock()
	go func() {
		results := map[string]bool{}
		var rmu sync.Mutex
		sem := make(chan struct{}, 8)
		var wg sync.WaitGroup
		for _, u := range todo {
			wg.Add(1)
			sem <- struct{}{}
			go func(u string) {
				defer wg.Done()
				defer func() { <-sem }()
				d := isDarkLogo(u)
				rmu.Lock()
				results[u] = d
				rmu.Unlock()
			}(u)
		}
		wg.Wait()
		f.mu.Lock()
		n := 0
		for u, d := range results {
			f.dark[u] = d
			if d {
				n++
			}
		}
		data, _ := json.Marshal(f.dark)
		f.checking = false
		f.mu.Unlock()
		os.WriteFile(logoCheckPath, data, 0644)
		log.Printf("checked %d logos, %d dark", len(results), n)
		if f.onNewChecks != nil {
			f.onNewChecks()
		}
	}()
}

// isDarkLogo reports whether an image is mostly see-through with dark
// visible pixels (black text on a transparent background), which is hard to
// see on Plex's dark guide. Errors count as not dark.
func isDarkLogo(u string) bool {
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, "GET", u, nil)
	if err != nil {
		return false
	}
	req.Header.Set("User-Agent", "Mozilla/5.0")
	resp, err := httpClient.Do(req)
	if err != nil {
		return false
	}
	defer resp.Body.Close()
	img, _, err := image.Decode(io.LimitReader(resp.Body, 4<<20))
	if err != nil {
		return false
	}
	return darkOnTransparent(img)
}

func darkOnTransparent(img image.Image) bool {
	b := img.Bounds()
	step := max(1, max(b.Dx(), b.Dy())/200)
	var total, clear, visible int
	var lum float64
	for y := b.Min.Y; y < b.Max.Y; y += step {
		for x := b.Min.X; x < b.Max.X; x += step {
			r, g, bl, a := img.At(x, y).RGBA() // 16-bit, alpha-premultiplied
			total++
			if a < 0x4000 {
				clear++
				continue
			}
			visible++
			af := float64(a)
			lum += (0.299*float64(r) + 0.587*float64(g) + 0.114*float64(bl)) / af * 255
		}
	}
	if total == 0 || visible == 0 {
		return false
	}
	return float64(clear)/float64(total) > 0.2 && lum/float64(visible) < 90
}

var (
	textTagRE = regexp.MustCompile(`\([^)]*\)|^(USA?|CA|UK|GB|AU|NZ)\s*:?\s+|\b(F?HD|UHD|SD|1080)\b`)
	textSepRE = regexp.MustCompile(`\s*[:|]\s*`)
)

// textLogo builds a text-tile URL for a channel with no logo: the name
// without tags ("(D)", "US:", "HD"), with ":" as a line break, so
// "DOCUBOX: TECHNOLOGY" becomes two lines. tmpl's {text} is replaced.
func textLogo(tmpl, name string) string {
	if tmpl == "" {
		return ""
	}
	t := textTagRE.ReplaceAllString(name, " ")
	// placehold.co breaks lines on the two characters backslash and n.
	t = strings.Trim(textSepRE.ReplaceAllString(strings.Join(strings.Fields(t), " "), "|"), "| ")
	t = strings.ReplaceAll(t, "|", `\n`)
	if t == "" {
		t = name
	}
	return strings.Replace(tmpl, "{text}", url.QueryEscape(t), 1)
}

var callSignRE = regexp.MustCompile(`\b([KW][A-Z]{2,3})\b`)

var iconSrcRE = regexp.MustCompile(`<icon src="([^"]*)"\s*(width="\d+"\s*height="\d+"\s*)?/>`)

// setIcon replaces (or adds) the <icon> in a channel element body.
func setIcon(body, icon string) string {
	body = iconSrcRE.ReplaceAllString(body, "")
	if icon == "" {
		return body
	}
	return strings.TrimRight(body, " \n") + "\n    <icon src=\"" + xmlEscape(icon) + "\" />\n  "
}

func currentIcon(body string) string {
	if m := iconSrcRE.FindStringSubmatch(body); m != nil {
		return xmlUnescape(m[1])
	}
	return ""
}
