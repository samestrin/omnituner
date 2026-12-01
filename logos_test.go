package main

import (
	"image"
	"image/color"
	"net/url"
	"strings"
	"testing"
)

func TestDarkOnTransparent(t *testing.T) {
	mk := func(fill color.NRGBA, frac float64) image.Image {
		img := image.NewNRGBA(image.Rect(0, 0, 100, 100))
		for y := 0; y < 100; y++ {
			for x := 0; x < 100; x++ {
				if float64(x) < 100*frac {
					img.SetNRGBA(x, y, fill)
				}
			}
		}
		return img
	}
	black, white := color.NRGBA{0, 0, 0, 255}, color.NRGBA{255, 255, 255, 255}
	if !darkOnTransparent(mk(black, 0.4)) {
		t.Error("black on transparent must be dark")
	}
	if darkOnTransparent(mk(white, 0.4)) {
		t.Error("white on transparent is fine")
	}
	if darkOnTransparent(mk(black, 1.0)) {
		t.Error("an opaque image is not 'on transparent'")
	}
}

func TestLogoFixerIcon(t *testing.T) {
	f := &logoFixer{
		byKey:   map[string]string{"FOXNEWS": "https://plex/fox.png"},
		darkURL: defaultDarkLogoURL,
		dark:    map[string]bool{"https://logo/cbsn.png": true, "https://logo/ok.png": false},
	}
	f.byKey["KGTVDT"] = "https://plex/kgtv.png"
	if got := f.icon(Channel{Name: "US abc 10 (KGTV) San Diego (H)"}, "https://logo/sabc1.png"); got != "https://plex/kgtv.png" {
		t.Errorf("call-sign logo should win, got %s", got)
	}
	if got := f.icon(Channel{Name: "US: FOX News"}, "https://logo/x.png"); got != "https://plex/fox.png" {
		t.Errorf("Plex logo should win, got %s", got)
	}
	got := f.icon(Channel{Name: "US: CBSN HD"}, "https://logo/cbsn.png")
	if !strings.HasPrefix(got, "https://images.weserv.nl/?url="+url.QueryEscape("https://logo/cbsn.png")) || !strings.Contains(got, "bg=white") {
		t.Errorf("dark logo not wrapped: %s", got)
	}
	if got := f.icon(Channel{Name: "Other"}, "https://logo/ok.png"); got != "https://logo/ok.png" {
		t.Errorf("light logo changed: %s", got)
	}
	if got := f.icon(Channel{Name: "No guide", Logo: "https://logo/ok.png"}, ""); got != "https://logo/ok.png" {
		t.Errorf("playlist logo not used: %s", got)
	}
	f.darkURL = ""
	if got := f.icon(Channel{Name: "US: CBSN HD"}, "https://logo/cbsn.png"); got != "https://logo/cbsn.png" {
		t.Errorf("dark_logo_url off must keep the logo: %s", got)
	}
}

func TestSetIcon(t *testing.T) {
	body := "\n    <display-name>X</display-name>\n    <icon src=\"https://old.png\" width=\"360\" height=\"270\" />\n  "
	out := setIcon(body, "https://new.png?a=1&b=2")
	if strings.Contains(out, "old.png") || !strings.Contains(out, `<icon src="https://new.png?a=1&amp;b=2" />`) {
		t.Errorf("setIcon: %q", out)
	}
	if currentIcon(body) != "https://old.png" {
		t.Errorf("currentIcon: %q", currentIcon(body))
	}
}

func TestRewriteEPGStubGetsPlaylistLogo(t *testing.T) {
	r := &Relay{
		chans: map[string]*Channel{"1": {ID: "1", Name: "CA i24 News (F)", MTA: "291.1", Logo: "https://logo/i24.png"}},
		logos: &logoFixer{byKey: map[string]string{}, dark: map[string]bool{"https://logo/i24.png": false}},
	}
	out := string(r.rewriteEPG("<tv>\n</tv>"))
	if !strings.Contains(out, `<channel id="291.1">`) || !strings.Contains(out, `<icon src="https://logo/i24.png" />`) || !strings.Contains(out, "<display-name>CA i24 News (F)</display-name>") {
		t.Errorf("stub missing name or icon:\n%s", out)
	}
}

func TestLogoOverrideWins(t *testing.T) {
	f := &logoFixer{
		byKey:    map[string]string{"CINEBOXWAR": "https://plex/x.png"},
		override: map[string]string{"CINEBOXWAR": "", "PLUTOANIME": "https://pluto/anime.png"},
		dark:     map[string]bool{},
	}
	if got := f.icon(Channel{Name: "CINEBOX: WAR"}, "https://logo/cinebox.png"); got != "" {
		t.Errorf("empty override must remove the logo, got %q", got)
	}
	if got := f.icon(Channel{Name: "(PLUTO USA) Pluto TV Anime"}, ""); got != "https://pluto/anime.png" {
		t.Errorf("override not used, got %q", got)
	}
}

func TestTextLogo(t *testing.T) {
	for in, want := range map[string]string{
		"DOCUBOX: TECHNOLOGY":    `DOCUBOX\nTECHNOLOGY`,
		"US: CBSN HD":            "CBSN",
		"Total Crime":            "Total Crime",
		"Aniplus Asia (Subbed)":  "Aniplus Asia",
		"USA  HEROS & ICONS (D)": "HEROS & ICONS",
	} {
		got := textLogo("{text}", in)
		if dec, _ := url.QueryUnescape(got); dec != want {
			t.Errorf("textLogo(%q) = %q, want %q", in, dec, want)
		}
	}
	if textLogo("", "X") != "" {
		t.Error("empty template must turn text logos off")
	}
}
