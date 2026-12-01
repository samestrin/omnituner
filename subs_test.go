package main

import (
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func serve(t *testing.T, body string) string {
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.Write([]byte(body)) }))
	t.Cleanup(s.Close)
	return s.URL
}

func TestThreeProvidersMatchedByName(t *testing.T) {
	t.Chdir(t.TempDir())
	x := serve(t, "#EXTM3U\n#EXTINF:-1 group-title=\"News\",US: CNN\nhttp://x.example/live/100\n")
	y := serve(t, "#EXTM3U\n#EXTINF:-1 group-title=\"News\",CNN HD\nhttp://y.example/play/9\n#EXTINF:-1,Only On Y\nhttp://y.example/play/10\n")
	z := serve(t, "#EXTM3U\n#EXTINF:-1,USA CNN\nhttp://z.example/s/55.m3u8\n")
	on := true
	r := &Relay{
		cfg: Config{
			Subscriptions: []Upstream{{Name: "x", M3U: x}, {Name: "y", M3U: y}, {Name: "z", M3U: z}},
			Categories:    compileCategories(defaultCategories), Dedupe: &on,
		},
		chans: map[string]*Channel{}, mtas: map[string]string{}, health: newHealth(),
	}
	if err := r.refreshM3U(); err != nil {
		t.Fatal(err)
	}
	if len(r.chans) != 2 {
		t.Fatalf("want CNN and Only On Y, got %d channels", len(r.chans))
	}
	cnn := r.chans["100"] // x is the highest-priority subscription, so its id is the channel id
	if cnn == nil {
		t.Fatalf("CNN should be keyed by subscription x's id 100: %v", r.chans)
	}
	var got []string
	for _, s := range r.sourceOrder("100") {
		got = append(got, s.Sub+" "+s.URL)
	}
	want := "x http://x.example/live/100,y http://y.example/play/9,z http://z.example/s/55.m3u8"
	if strings.Join(got, ",") != want {
		t.Errorf("sources = %v, want %s", got, want)
	}
	r.health.mark("x", false, 1)
	if first := r.sourceOrder("100")[0].Sub; first != "y" {
		t.Errorf("with x down, first source = %s, want y", first)
	}
}

func TestPlaylistFailureKeepsOthers(t *testing.T) {
	t.Chdir(t.TempDir())
	ok := serve(t, "#EXTM3U\n#EXTINF:-1,Some Channel\nhttp://ok.example/1\n")
	on := true
	r := &Relay{cfg: Config{
		Subscriptions: []Upstream{{Name: "dead", M3U: "http://127.0.0.1:1/none"}, {Name: "ok", M3U: ok}},
		Categories:    compileCategories(defaultCategories), Dedupe: &on,
	}, chans: map[string]*Channel{}, mtas: map[string]string{}, health: newHealth()}
	if err := r.refreshM3U(); err != nil || len(r.chans) != 1 {
		t.Errorf("err=%v channels=%d; one dead playlist must not stop the others", err, len(r.chans))
	}
}

func TestLegacyABConfig(t *testing.T) {
	p := filepath.Join(t.TempDir(), "config.json")
	os.WriteFile(p, []byte(`{"a":{"name":"a","m3u":"http://a/list","stream_base":"http://a/s","max_streams":2},
	                         "b":{"name":"b","m3u":"http://b/list","max_streams":3},"epg_url":"http://g"}`), 0600)
	t.Chdir(t.TempDir())
	r, err := loadConfig(p)
	if err != nil {
		t.Fatal(err)
	}
	subs := r.cfg.Subscriptions
	if len(subs) != 2 || subs[0].Name != "a" || subs[0].StreamBase != "http://a/s" || subs[1].Name != "b" {
		t.Errorf("subscriptions = %+v", subs)
	}
	if r.cfg.TunerCount != 5 {
		t.Errorf("tuner_count default = %d, want 2+3", r.cfg.TunerCount)
	}
}

func TestConfigNeedsASubscription(t *testing.T) {
	p := filepath.Join(t.TempDir(), "config.json")
	os.WriteFile(p, []byte(`{"epg_url":"http://g"}`), 0600)
	if _, err := loadConfig(p); err == nil {
		t.Error("want an error with no subscription")
	}
}

func TestGuidesMergedFirstMatchWins(t *testing.T) {
	r := &Relay{chans: map[string]*Channel{
		"1": {ID: "1", Name: "CNN", MTA: "245.1"},
		"2": {ID: "2", Name: "Only In Second Guide", MTA: "800.1"},
	}}
	g1 := `<tv>
  <channel id="CNN"><display-name>CNN</display-name></channel>
  <programme start="a" stop="b" channel="CNN"><title>From guide 1</title></programme>
</tv>`
	g2 := `<tv>
  <channel id="CNN"><display-name>CNN</display-name></channel>
  <channel id="Only In Second Guide"><display-name>Only In Second Guide</display-name></channel>
  <programme start="a" stop="b" channel="CNN"><title>From guide 2</title></programme>
  <programme start="a" stop="b" channel="Only In Second Guide"><title>Second only</title></programme>
</tv>`
	out := string(r.rewriteEPG(g1, g2))
	if !strings.Contains(out, "From guide 1") || strings.Contains(out, "From guide 2") {
		t.Errorf("CNN must come from guide 1 only:\n%s", out)
	}
	if !strings.Contains(out, `<channel id="800.1">`) || !strings.Contains(out, `channel="800.1"><title>Second only`) {
		t.Errorf("channel only in guide 2 must be added:\n%s", out)
	}
	if strings.Count(out, `<channel id="245.1">`) != 1 {
		t.Errorf("245.1 must appear once:\n%s", out)
	}
}
