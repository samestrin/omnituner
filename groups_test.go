package main

import (
	"net/http"
	"net/http/httptest"
	"regexp"
	"strings"
	"testing"
)

func TestClassify(t *testing.T) {
	cats := compileCategories(defaultCategories)
	cases := []struct {
		name, group, want string
	}{
		{"USA  FOX NEWS", "United States", "News"},
		{"US: MSNBC FHD", "United States", "News"},
		{"US: CNN INTERNATIONAL HD", "United States", "News - International"},
		{"(US) (Prime) World Poker Tour", "US Amazon Prime Linear", "Sports"},
		{"24/7 MAMA'S FAMILY", "24/7 Streams", "24/7 Shows"},
		{"(PLUTO USA) ANIME x HIDIVE", "United States", "Anime"},
		{"US MTV Classic (A)", "US Music", "Music"},
		{"US: FOX WEATHER HD", "United States", "Weather"},
		{"US: CNBC", "US News", "News - Business"},
		{"USA  FOX BUSINESS HD", "United States", "News - Business"},
		{"USA  ESPN 2", "United States", "Sports"},
		{"USA  FOX SPORTS 1", "United States", "Sports"},
		{"USA : Spectrum Sportsnet Dodgers", "United States", "Sports"},
		{"USA  NBC 4 NY", "United States", "Locals"},
		{"US abc 20 (WCJB) Gainesville (H)", "United States", "Locals"},
		{"USA  HBO HD", "United States", "Movies"},
		{"USA  CARTOON NETWORK", "United States", "Kids"},
		{"USA  HISTORY CHANNEL", "United States", "Documentaries"},
		{"UFC PPV Prelims", "PPV Live Events", "PPV / Events"},
		{"USA  HGTV FHD", "United States", "Entertainment"},
		{"US ABC13 (KTNV) Las Vegas (A)", "United States", "Locals"},
		{"US: CNBC", "United States", "News - Business"}, // not Locals via NBC
		{"Some Unknown Channel", "US Sports", "Sports"},  // group fallback
	}
	for _, c := range cases {
		if got := classify(Channel{Name: c.name, Group: c.group}, cats); got != c.want {
			t.Errorf("classify(%q) = %q, want %q", c.name, got, c.want)
		}
	}
}

func TestDedupe(t *testing.T) {
	in := []Channel{
		{ID: "5", Name: "USA  FOX NEWS"},
		{ID: "9", Name: "US: FOX News", TvgID: "foxnews.us"},
		{ID: "3", Name: "US: FOX NEWS HD"},
		{ID: "7", Name: "US: USA NETWORK WEST"},
		{ID: "8", Name: "US: USA NETWORK EAST"},
		{ID: "2", Name: "USA  USA NETWORK"},
		{ID: "11", Name: "US: Discovery"},
		{ID: "12", Name: "US: DISCOVERY CHANNEL EAST HD"},
		{ID: "13", Name: "US: ESPN2"},
		{ID: "14", Name: "US: ESPN 2 HD"},
	}
	out := dedupe(in)
	var ids []string
	for _, c := range out {
		ids = append(ids, c.ID)
	}
	// FOX NEWS: the one with tvg-id wins. USA NETWORK (plain, EAST, WEST):
	// lowest id wins. ESPN2 / ESPN 2 HD differ only in spacing.
	if got := strings.Join(ids, ","); got != "9,2,11,13" {
		t.Errorf("dedupe kept %s, want 9,2,11,13", got)
	}
}

func TestAssignNumbersStable(t *testing.T) {
	cats := compileCategories(defaultCategories)
	mk := func() []Channel {
		return []Channel{
			{ID: "1", Name: "CNN", Category: "News"},
			{ID: "2", Name: "BLOOMBERG", Category: "News"},
			{ID: "3", Name: "ESPN", Category: "Sports"},
		}
	}
	nums := map[string]string{}
	first, full := assignNumbers(mk(), cats, nums, nil)
	if len(full) != 0 || len(first) != 3 {
		t.Fatalf("first pass: %v full=%v", first, full)
	}
	got := map[string]string{}
	for _, c := range first {
		got[c.ID] = c.MTA
	}
	// Name order inside each block.
	if got["2"] != "200.1" || got["1"] != "201.1" || got["3"] != "400.1" {
		t.Errorf("numbers = %v", got)
	}
	// A new channel later gets the next free number; old numbers do not move.
	again := append(mk(), Channel{ID: "4", Name: "ABC NEWS LIVE", Category: "News"})
	second, _ := assignNumbers(again, cats, nums, nil)
	for _, c := range second {
		if c.ID != "4" && c.MTA != got[c.ID] {
			t.Errorf("channel %s moved from %s to %s", c.ID, got[c.ID], c.MTA)
		}
		if c.ID == "4" && c.MTA != "202.1" {
			t.Errorf("new channel got %s, want 202.1", c.MTA)
		}
	}
}

func TestAssignNumbersBlockFull(t *testing.T) {
	cats := compileCategories([]Category{{Name: "News", Start: 200, End: 200}})
	out, full := assignNumbers([]Channel{
		{ID: "1", Name: "A", Category: "News"},
		{ID: "2", Name: "B", Category: "News"},
	}, cats, map[string]string{}, nil)
	if len(out) != 1 || len(full) != 1 || full[0] != "B" {
		t.Errorf("out=%v full=%v", out, full)
	}
}

func TestExcludedName(t *testing.T) {
	cfg := &Config{ExcludeChannels: []string{`^PPV ?(1[4-9]|2\d)\b`, `FANDUEL (DETROIT|SOUTH)`, `NBC SPORTS`}}
	for _, p := range cfg.ExcludeChannels {
		cfg.excludeRE = append(cfg.excludeRE, regexp.MustCompile("(?i)"+p))
	}
	for name, want := range map[string]bool{
		"PPV 16: 16. No Scheduled Event": true,
		"PPV14 |":                        true,
		"PPV 01: UFC 334: English":       false,
		"PPV03 |":                        false,
		"US: Fanduel Detroit":            true,
		"US: Fanduel Southwest":          true,
		"US: Fanduel San Diego":          false,
		"US: Fanduel SoCal":              false,
		"USA  NBC  SPORTS Boston":        true, // spaces collapsed
		"US: NBC GOLF CHANNEL":           false,
	} {
		if got := cfg.excludedName(name); got != want {
			t.Errorf("excludedName(%q) = %v, want %v", name, got, want)
		}
	}
}

func TestAllowedIn(t *testing.T) {
	cfg := &Config{onlyRE: map[string][]*regexp.Regexp{
		"Locals": {regexp.MustCompile("(?i)SAN DIEGO|LOS ANGELES|\\bME TV\\b")},
	}}
	for _, c := range []struct {
		cat, name string
		want      bool
	}{
		{"Locals", "US abc 10 (KGTV) San Diego (H)", true},
		{"Locals", "US FOX 11 (KTTV) Los Angeles (S)", true},
		{"Locals", "US:  ME TV", true},
		{"Locals", "US FOX 4 (KDFW) Dallas (S)", false},
		{"News", "USA NEWS 12 NEW JERSEY", true}, // no rule for News
	} {
		if got := cfg.allowedIn(c.cat, c.name); got != c.want {
			t.Errorf("allowedIn(%q, %q) = %v, want %v", c.cat, c.name, got, c.want)
		}
	}
}

func TestDedupeKeyRepeats(t *testing.T) {
	same := [][]string{
		{"US: MS Now", "US: MSNBC FHD"},
		{"US ION East (A)", "US: iON TV"},
		{"US ESPN 1 (A)", "US: ESPN"},
		{"US: ESPN 3 (ESP)", "USA : ESPN 3"},
		{"US: C SPAN", "USA CSPAN 1 FHD 1080"},
		{"US: Bloomberg TV", "US Bloomberg"},
		{"US: EPIX", "US: MGM+"},
		{"US: FXM", "USA FX MOVIE CHANNEL"},
		{"US: Cartoon Network (D)", "USA: Cartoon Network & Adult Swim"},
		{"US: Golf Channel", "US: NBC GOLF CHANNEL"},
		{"US Game Show Network (GSN) (S)", "US: Game Show Network"},
		{"US: ME TV", "US: METV"},
	}
	for _, p := range same {
		if a, b := dedupeKey(p[0]), dedupeKey(p[1]); a != b {
			t.Errorf("%q (%s) and %q (%s) should be one network", p[0], a, p[1], b)
		}
	}
	diff := [][]string{{"US USA Network (East) (F)", "US: TV ONE"}, {"US: C SPAN", "US: C SPAN 2"}, {"US: MTV", "USA MTV LIVE"}}
	for _, p := range diff {
		if dedupeKey(p[0]) == dedupeKey(p[1]) {
			t.Errorf("%q and %q must stay separate", p[0], p[1])
		}
	}
}

func TestAssignNumbersSkipsReserved(t *testing.T) {
	cats := compileCategories([]Category{{Name: "News", Start: 200, End: 203}})
	out, full := assignNumbers([]Channel{
		{ID: "1", Name: "A", Category: "News"},
		{ID: "2", Name: "B", Category: "News"},
		{ID: "3", Name: "C", Category: "News"},
	}, cats, map[string]string{"3": "203.1"}, map[int]bool{202: true, 203: true})
	got := map[string]string{}
	for _, c := range out {
		got[c.ID] = c.MTA
	}
	// 203 is reserved for a web channel, so channel 3 loses its old number
	// and does not fit (200, 201 taken by A, B).
	if got["1"] != "200.1" || got["2"] != "201.1" || len(full) != 1 {
		t.Errorf("got %v full %v", got, full)
	}
}

func TestRefreshFiltersBeforeDedupe(t *testing.T) {
	t.Chdir(t.TempDir()) // refreshM3U writes channel-map.json
	m3u := "#EXTM3U\n" +
		"#EXTINF:-1 tvg-id=\"\" group-title=\"United States\",US: FOX HD\nhttps://h/x/1\n" +
		"#EXTINF:-1 tvg-id=\"\" group-title=\"United States\",US : FOX (KSWB San Diego)\nhttps://h/x/2\n"
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.Write([]byte(m3u)) }))
	defer srv.Close()
	on := true
	cfg := Config{
		Subscriptions: []Upstream{{Name: "a", M3U: srv.URL}, {Name: "b", M3U: srv.URL}},
		Categories:    compileCategories(defaultCategories), Dedupe: &on,
		onlyRE: map[string][]*regexp.Regexp{"Locals": {regexp.MustCompile("(?i)SAN DIEGO")}},
	}
	r := &Relay{cfg: cfg, chans: map[string]*Channel{}, mtas: map[string]string{}, health: newHealth()}
	if err := r.refreshM3U(); err != nil {
		t.Fatal(err)
	}
	if _, ok := r.chans["2"]; !ok || len(r.chans) != 1 {
		t.Errorf("want only the San Diego FOX (id 2), got %v", r.chans)
	}
}

func TestPlaceVariants(t *testing.T) {
	numbered := []Channel{
		{ID: "1", Name: "US HGTV (East) (H)", MTA: "707.1", Category: "Entertainment"},
		{ID: "2", Name: "US: Adult Swim", MTA: "706.1", Category: "Entertainment"},
	}
	taken := map[string]bool{"707.1": true, "706.1": true, "707.2": true} // 707.2 = HGTV NZ web channel
	placed, rest := placeVariants([]Channel{
		{ID: "3", Name: "CA: HGTV HD"},
		{ID: "4", Name: "CA: Adult Swim"},
		{ID: "5", Name: "CA: Home Network"}, // no US version
	}, numbered, taken)
	got := map[string]string{}
	for _, c := range placed {
		got[c.ID] = c.MTA + " " + c.Category
	}
	if got["3"] != "707.3 Entertainment" || got["4"] != "706.2 Entertainment" {
		t.Errorf("placed = %v", got)
	}
	if len(rest) != 1 || rest[0].ID != "5" {
		t.Errorf("rest = %v", rest)
	}
}

func TestDedupeKeepsBackupSources(t *testing.T) {
	src := func(sub, id string) []Source { return []Source{{Sub: sub, ID: id, URL: sub + "/" + id}} }
	in := []Channel{
		{ID: "1", Name: "US: FOX News", TvgID: "foxnews.us", Sources: append(src("a", "1"), src("b", "1")...)},
		{ID: "2", Name: "USA  FOX NEWS", Sources: src("a", "2")},
		{ID: "3", Name: "US: USA NETWORK", Sources: src("a", "3")},
		{ID: "4", Name: "US: USA NETWORK WEST", Sources: src("a", "4")},
		{ID: "5", Name: "US: USA NETWORK EAST", Sources: src("a", "5")},
	}
	out := dedupe(in)
	if len(out) != 2 {
		t.Fatalf("want 2 channels, got %d", len(out))
	}
	ids := func(c Channel) (s []string) {
		for _, x := range c.Sources {
			s = append(s, x.Sub+"/"+x.ID)
		}
		return
	}
	if got := strings.Join(ids(out[0]), ","); got != "a/1,b/1,a/2" {
		t.Errorf("FOX News sources = %s, want own (a, b) then the other feed", got)
	}
	// USA NETWORK: id 3 wins (lowest); EAST counts as the same time zone,
	// WEST goes last.
	if got := strings.Join(ids(out[1]), ","); got != "a/3,a/5,a/4" {
		t.Errorf("USA Network sources = %s, want a/3,a/5,a/4", got)
	}
}

func TestDefaultRulesAreNeutral(t *testing.T) {
	for _, c := range defaultCategories {
		for _, bad := range []string{"Left", "Right", "Poker", "Seismograph", "True Crime"} {
			if strings.Contains(c.Name, bad) {
				t.Errorf("default group %q is personal or political", c.Name)
			}
		}
		for _, k := range c.Keywords {
			for _, bad := range []string{"ALEX JONES", "INFOWARS", "INFO WARS", "JUDGE JUDY", "TYT", "YOUNG TURKS"} {
				if k == bad {
					t.Errorf("default group %q names a person or show: %q", c.Name, k)
				}
			}
		}
	}
}

// A country channel with no main channel ("CA: ICI RDI") is numbered in a
// second round; it must not get a number the first round already gave out.
func TestRefreshNoDuplicateNumbers(t *testing.T) {
	t.Chdir(t.TempDir()) // refreshM3U writes channel-map.json
	m3u := "#EXTM3U\n" +
		"#EXTINF:-1 tvg-id=\"\" group-title=\"Australia\",AU (9Now) 9Life\nhttps://h/x/1\n" +
		"#EXTINF:-1 tvg-id=\"\" group-title=\"Canada\",CA: ICI RDI\nhttps://h/x/2\n"
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.Write([]byte(m3u)) }))
	defer srv.Close()
	cfg := Config{
		Subscriptions: []Upstream{{Name: "a", M3U: srv.URL}},
		Categories:    compileCategories([]Category{{Name: "Entertainment", Start: 700, End: 799}}),
		Dedupe:        new(bool),
	}
	r := &Relay{cfg: cfg, chans: map[string]*Channel{}, mtas: map[string]string{}, health: newHealth()}
	if err := r.refreshM3U(); err != nil {
		t.Fatal(err)
	}
	seen := map[string]string{}
	for _, c := range r.chans {
		if other, ok := seen[c.MTA]; ok {
			t.Errorf("%s and %s both got %s", other, c.Name, c.MTA)
		}
		seen[c.MTA] = c.Name
	}
	if len(r.chans) != 2 {
		t.Errorf("want 2 channels, got %v", seen)
	}
}

// A channel listed under "translate" gets a copy on the next minor number.
func TestRefreshAddsTranslatedChannel(t *testing.T) {
	t.Chdir(t.TempDir()) // refreshM3U writes channel-map.json
	m3u := "#EXTM3U\n" +
		"#EXTINF:-1 tvg-id=\"RDI\" group-title=\"Canada\",CA: ICI RDI\nhttps://h/x/2\n"
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.Write([]byte(m3u)) }))
	defer srv.Close()
	cfg := Config{
		Subscriptions: []Upstream{{Name: "a", M3U: srv.URL}},
		Categories:    compileCategories([]Category{{Name: "Entertainment", Start: 700, End: 799}}),
		Dedupe:        new(bool),
		Translate:     &TranslateConfig{To: "en", Channels: []TranslateChannel{{"CA: ICI RDI", "fr", true}}},
	}
	r := &Relay{cfg: cfg, chans: map[string]*Channel{}, mtas: map[string]string{}, health: newHealth()}
	if err := r.refreshM3U(); err != nil {
		t.Fatal(err)
	}
	main, copy := r.chans["2"], r.chans["2-en"]
	if main == nil || copy == nil {
		t.Fatalf("chans = %v", r.chans)
	}
	if copy.MTA != strings.SplitN(main.MTA, ".", 2)[0]+".2" || copy.TrOf != main.MTA || copy.From != "fr" || len(copy.Sources) != 1 {
		t.Errorf("main %+v copy %+v", main, copy)
	}
}
