package main

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

// fakeTMDB answers /search/tv and /search/movie from a fixed table and
// records what it was asked.
type fakeTMDB struct {
	mu     sync.Mutex
	asked  []string // "tv:Friends"
	auth   []string // Authorization header or api_key
	status int
}

func (f *fakeTMDB) start(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		kind := strings.TrimPrefix(r.URL.Path, "/search/")
		q := r.URL.Query().Get("query")
		f.mu.Lock()
		f.asked = append(f.asked, kind+":"+q)
		a := r.Header.Get("Authorization")
		if a == "" {
			a = "api_key=" + r.URL.Query().Get("api_key")
		}
		f.auth = append(f.auth, a)
		status := f.status
		f.mu.Unlock()
		if status != 0 {
			w.WriteHeader(status)
			return
		}
		var res []tmdbResult
		switch kind + ":" + q {
		case "tv:Friends":
			res = []tmdbResult{{Name: "Friends", BackdropPath: "/friends.jpg"}}
		case "tv:House Hunters":
			res = []tmdbResult{{Name: "House Hunters International", BackdropPath: "/wrong.jpg"}} // not exact: no image
		case "tv:Law & Order":
			res = []tmdbResult{{Name: "Law and Order", PosterPath: "/lo.jpg"}} // no backdrop: poster
		case "movie:Friends":
			res = []tmdbResult{{Title: "Friends", BackdropPath: "/friends-movie.jpg"}}
		}
		json.NewEncoder(w).Encode(map[string]any{"results": res})
	}))
	t.Cleanup(srv.Close)
	old, oldInt := tmdbAPI, tmdbInterval
	tmdbAPI, tmdbInterval = srv.URL, time.Millisecond
	t.Cleanup(func() { tmdbAPI, tmdbInterval = old, oldInt })
}

func (f *fakeTMDB) count() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.asked)
}

func testImager(t *testing.T) *showImager {
	t.Setenv("TMDB_READ_TOKEN", "tok")
	t.Setenv("TMDB_API_KEY", "")
	s := newShowImager(filepath.Join(t.TempDir(), "show-images.json"))
	if s == nil {
		t.Fatal("no imager with a token set")
	}
	return s
}

// waitLookups waits for the background lookup round to end.
func waitLookups(t *testing.T, s *showImager) {
	t.Helper()
	for i := 0; i < 500; i++ {
		s.mu.Lock()
		busy := s.looking
		s.mu.Unlock()
		if !busy {
			return
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatal("lookups did not finish")
}

func prog(ch, title string, extra string) string {
	return `<programme start="20261201100000 +0000" stop="20261201110000 +0000" channel="` + ch + `">` + "\n" +
		"    <title>" + xmlEscape(title) + "</title>" + extra + "\n  </programme>"
}

func guide(progs ...string) []byte {
	return []byte("<tv>\n  <channel id=\"1.1\">\n    <display-name>Comedy TV</display-name>\n  </channel>\n  " +
		strings.Join(progs, "\n  ") + "\n</tv>")
}

func TestNoImagerWithoutKey(t *testing.T) {
	t.Setenv("TMDB_READ_TOKEN", "")
	t.Setenv("TMDB_API_KEY", "")
	s := newShowImager(filepath.Join(t.TempDir(), "x.json"))
	if s != nil {
		t.Fatal("imager made with no key")
	}
	in := guide(prog("1.1", "Friends", ""))
	if out := s.add(in, nil); string(out) != string(in) {
		t.Fatal("nil imager changed the guide")
	}
}

func TestShowImagesExactMatchOnly(t *testing.T) {
	f := &fakeTMDB{}
	f.start(t)
	s := testImager(t)
	found := make(chan struct{}, 1)
	s.onNew = func() { found <- struct{}{} }
	cats := map[string]string{"1.1": "Entertainment"}
	in := guide(prog("1.1", "Friends", ""), prog("1.1", "House Hunters", ""), prog("1.1", "Law & Order", ""))

	first := s.add(in, cats)
	if strings.Contains(string(first), "<icon") {
		t.Fatal("images before the lookup finished")
	}
	waitLookups(t, s)
	select {
	case <-found:
	default:
		t.Error("onNew not called after images were found")
	}
	out := string(s.add(in, cats))
	if !strings.Contains(out, `<icon src="`+tmdbImageBase+`/friends.jpg" />`) {
		t.Errorf("Friends has no image:\n%s", out)
	}
	if strings.Contains(out, "/wrong.jpg") {
		t.Error("a near match got an image")
	}
	if !strings.Contains(out, tmdbImageBase+"/lo.jpg") {
		t.Error("& and \"and\" did not match, or the poster was not used")
	}
	if f.count() != 3 {
		t.Errorf("asked TMDB %d times, want 3 (each title once)", f.count())
	}
	if f.auth[0] != "Bearer tok" {
		t.Errorf("auth %q, want the read token", f.auth[0])
	}
}

func TestShowImagesSkips(t *testing.T) {
	f := &fakeTMDB{}
	f.start(t)
	s := testImager(t)
	cats := map[string]string{"1.1": "Entertainment", "2.1": "News", "3.1": "Sports"}
	in := guide(
		prog("2.1", "Friends", ""),                         // news channel
		prog("3.1", "Friends", ""),                         // sports channel
		prog("1.1", "Paid Programming", ""),                // never a show
		prog("1.1", "Comedy TV", ""),                       // the channel's own name (gap filler)
		prog("1.1", "Friends", "\n    <icon src=\"x\" />"), // has an image already
	)
	s.add(in, cats)
	waitLookups(t, s)
	if f.count() != 0 {
		t.Fatalf("asked TMDB for %v; want nothing", f.asked)
	}
}

func TestShowImagesMovieChannels(t *testing.T) {
	f := &fakeTMDB{}
	f.start(t)
	s := testImager(t)
	cats := map[string]string{"1.1": "Movies"}
	in := guide(prog("1.1", "Friends", ""))
	s.add(in, cats)
	waitLookups(t, s)
	if out := string(s.add(in, cats)); !strings.Contains(out, "/friends-movie.jpg") {
		t.Fatalf("movie channel did not use the movie search:\n%s", out)
	}
}

func TestShowImagesSavedAndReused(t *testing.T) {
	f := &fakeTMDB{}
	f.start(t)
	s := testImager(t)
	cats := map[string]string{"1.1": "Entertainment"}
	in := guide(prog("1.1", "Friends", ""), prog("1.1", "Unknown Show", ""))
	s.add(in, cats)
	waitLookups(t, s)

	s2 := newShowImager(s.path) // a restart
	out := string(s2.add(in, cats))
	waitLookups(t, s2)
	if !strings.Contains(out, "/friends.jpg") {
		t.Error("saved image not used after a restart")
	}
	if f.count() != 2 {
		t.Errorf("asked TMDB %d times, want 2: a miss is saved too", f.count())
	}
}

func TestShowImagesAPIKeyAndErrors(t *testing.T) {
	f := &fakeTMDB{status: http.StatusUnauthorized}
	f.start(t)
	t.Setenv("TMDB_READ_TOKEN", "")
	t.Setenv("TMDB_API_KEY", "k1")
	s := newShowImager(filepath.Join(t.TempDir(), "show-images.json"))
	cats := map[string]string{"1.1": "Entertainment"}
	s.add(guide(prog("1.1", "Friends", ""), prog("1.1", "Law & Order", "")), cats)
	waitLookups(t, s)
	if f.count() != 1 {
		t.Errorf("asked %d times after an error, want 1 (the round stops)", f.count())
	}
	if f.auth[0] != "api_key=k1" {
		t.Errorf("auth %q, want the API key", f.auth[0])
	}
	if len(s.known) != 0 {
		t.Error("an error was saved as \"no image\"")
	}
	if _, err := os.Stat(s.path); err != nil {
		t.Log("no file written after errors (fine)")
	}
}
