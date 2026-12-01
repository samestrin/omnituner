package main

// Show images in the guide. Most provider guides list shows without images,
// so Plex shows empty tiles. With a TMDB key (TMDB_READ_TOKEN or
// TMDB_API_KEY in the environment), each show title is looked up once on
// TMDB (TV shows, or movies on movie channels) and its image is added to the
// guide. Only an exact title match is used, so few images are wrong; news,
// sports and weather channels are skipped (a title like "Live" would match a
// wrong show). Lookups run in the background and are saved in
// show-images.json; the guide gets each image from the next rebuild on.

import (
	"encoding/json"
	"fmt"
	"log"
	"net/http"
	"net/url"
	"os"
	"regexp"
	"strings"
	"sync"
	"time"
	"unicode"
)

const (
	showImagesPath = "show-images.json"
	tmdbImageBase  = "https://image.tmdb.org/t/p/w780"
	showImageTTL   = 30 * 24 * time.Hour // look a title up again after this
)

// Variables so tests can change them.
var (
	tmdbAPI      = "https://api.themoviedb.org/3"
	tmdbInterval = 40 * time.Millisecond // at most 25 lookups a second (TMDB allows about 40)
)

// Channels in these categories get no show images: their titles are too
// general to match safely.
var noShowImageCatRE = regexp.MustCompile(`(?i)news|sport|weather|poker|ppv|event`)

// Titles that are never a real show.
var noShowImageTitleRE = regexp.MustCompile(`(?i)^(paid programming|programa pagado|sign ?off|off ?air|to be announced|tba|tbd|movie|news|live)$`)

var movieCatRE = regexp.MustCompile(`(?i)movie`)

type showImage struct {
	URL string    `json:"url"` // "" = no match
	At  time.Time `json:"at"`
}

type showImager struct {
	token, apiKey string
	path          string
	mu            sync.Mutex
	known         map[string]showImage // kind + ":" + showKey(title)
	looking       bool
	onNew         func() // called after a lookup round found images
}

// newShowImager returns nil when no TMDB key is set.
func newShowImager(path string) *showImager {
	s := &showImager{token: os.Getenv("TMDB_READ_TOKEN"), apiKey: os.Getenv("TMDB_API_KEY"), path: path, known: map[string]showImage{}}
	if s.token == "" && s.apiKey == "" {
		return nil
	}
	if data, err := os.ReadFile(path); err == nil {
		json.Unmarshal(data, &s.known)
	}
	return s
}

// showKey is a title reduced to lower-case letters and digits, "&" as "and".
func showKey(t string) string {
	t = strings.ReplaceAll(strings.ToLower(t), "&", " and ")
	var b strings.Builder
	for _, r := range t {
		if unicode.IsLetter(r) || unicode.IsDigit(r) {
			b.WriteRune(r)
		}
	}
	return b.String()
}

var (
	progChanRE   = regexp.MustCompile(`^<programme [^>]*channel="([^"]+)"`)
	progIconRE   = regexp.MustCompile(`<icon\b`)
	progLookupRE = regexp.MustCompile(`\s*</programme>$`)
)

type showLookup struct{ kind, title string }

// add puts known images into the guide and looks up new titles in the
// background. cats maps channel number to category.
func (s *showImager) add(xml []byte, cats map[string]string) []byte {
	if s == nil {
		return xml
	}
	names := map[string]string{}
	for _, m := range chanTagRE.FindAllSubmatch(xml, -1) {
		if d := displayNameRE.FindSubmatch(m[2]); d != nil {
			names[string(m[1])] = showKey(xmlUnescape(string(d[1])))
		}
	}
	now := time.Now()
	todo := map[string]showLookup{}
	s.mu.Lock()
	out := progBlockRE.ReplaceAllFunc(xml, func(p []byte) []byte {
		ch := progChanRE.FindSubmatch(p)
		tm := progTitleRE.FindSubmatch(p)
		if ch == nil || tm == nil || progIconRE.Match(p) {
			return p
		}
		id, title := string(ch[1]), xmlUnescape(string(tm[1]))
		cat := cats[id]
		key := showKey(title)
		if key == "" || noShowImageCatRE.MatchString(cat) || noShowImageTitleRE.MatchString(strings.TrimSpace(title)) || key == names[id] {
			return p
		}
		kind := "tv"
		if movieCatRE.MatchString(cat) {
			kind = "movie"
		}
		k := kind + ":" + key
		img, ok := s.known[k]
		if !ok || now.Sub(img.At) > showImageTTL {
			todo[k] = showLookup{kind, title}
		}
		if img.URL == "" {
			return p
		}
		icon := fmt.Sprintf("\n    <icon src=\"%s\" />\n  </programme>", xmlEscape(img.URL))
		return progLookupRE.ReplaceAll(p, []byte(icon))
	})
	busy := s.looking
	if len(todo) > 0 && !busy {
		s.looking = true
	}
	s.mu.Unlock()
	if len(todo) > 0 && !busy {
		go s.lookupAll(todo)
	}
	return out
}

// lookupAll looks up titles one at a time and saves the results.
func (s *showImager) lookupAll(todo map[string]showLookup) {
	defer func() {
		s.mu.Lock()
		s.looking = false
		s.mu.Unlock()
	}()
	tick := time.NewTicker(tmdbInterval)
	defer tick.Stop()
	found, done := 0, 0
	for k, l := range todo {
		<-tick.C
		u, err := s.lookup(l.kind, l.title)
		if err != nil {
			log.Printf("show images: %v (stopping this round)", err)
			break
		}
		s.mu.Lock()
		s.known[k] = showImage{URL: u, At: time.Now()}
		s.mu.Unlock()
		done++
		if u != "" {
			found++
		}
		if done%500 == 0 {
			s.save()
		}
	}
	s.save()
	log.Printf("show images: looked up %d titles, %d found", done, found)
	if found > 0 && s.onNew != nil {
		s.onNew()
	}
}

func (s *showImager) save() {
	s.mu.Lock()
	data, err := json.Marshal(s.known)
	s.mu.Unlock()
	if err == nil {
		err = os.WriteFile(s.path, data, 0644)
	}
	if err != nil {
		log.Printf("show images: saving %s: %v", s.path, err)
	}
}

type tmdbResult struct {
	Name          string `json:"name"`
	OriginalName  string `json:"original_name"`
	Title         string `json:"title"`
	OriginalTitle string `json:"original_title"`
	BackdropPath  string `json:"backdrop_path"`
	PosterPath    string `json:"poster_path"`
}

// lookup returns the image for the first TMDB result whose title matches
// exactly, or "" when none does. An error means TMDB could not answer
// (try again later), not that the show is unknown.
func (s *showImager) lookup(kind, title string) (string, error) {
	q := url.Values{"query": {title}, "include_adult": {"false"}}
	if s.token == "" {
		q.Set("api_key", s.apiKey)
	}
	req, err := http.NewRequest("GET", tmdbAPI+"/search/"+kind+"?"+q.Encode(), nil)
	if err != nil {
		return "", err
	}
	if s.token != "" {
		req.Header.Set("Authorization", "Bearer "+s.token)
	}
	req.Header.Set("Accept", "application/json")
	resp, err := httpClient.Do(req)
	if err != nil {
		return "", fmt.Errorf("TMDB: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return "", fmt.Errorf("TMDB answered %s", resp.Status)
	}
	var body struct {
		Results []tmdbResult `json:"results"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&body); err != nil {
		return "", fmt.Errorf("TMDB: %w", err)
	}
	want := showKey(title)
	for _, r := range body.Results {
		for _, n := range []string{r.Name, r.OriginalName, r.Title, r.OriginalTitle} {
			if n == "" || showKey(n) != want {
				continue
			}
			if r.BackdropPath != "" {
				return tmdbImageBase + r.BackdropPath, nil
			}
			if r.PosterPath != "" {
				return tmdbImageBase + r.PosterPath, nil
			}
		}
	}
	return "", nil
}
