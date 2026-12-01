package main

import (
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"
)

type fakePlex struct {
	mu        sync.Mutex
	calls     []string
	puts      map[string]string // path -> raw query of channel map PUTs
	mapPolls  int
	bigLineup int // >0: channel map with this many channels
}

func (f *fakePlex) handler(t *testing.T) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		f.mu.Lock()
		defer f.mu.Unlock()
		if req.URL.Query().Get("X-Plex-Token") != "tok" {
			http.Error(w, "no token", 401)
			return
		}
		f.calls = append(f.calls, req.Method+" "+req.URL.Path)
		switch {
		case req.URL.Path == "/livetv/dvrs":
			fmt.Fprint(w, `<MediaContainer><Dvr key="6" lineup="lineup://tv.plex.providers.epg.xmltv/http%3A%2F%2Fx%2Fepg.xml#omni">
<Device key="5" uuid="device://tv.plex.grabbers.hdhomerun/1A2B3C4D"/><Device key="2" uuid="device://tv.plex.grabbers.tunerservice/usb"/></Dvr></MediaContainer>`)
		case req.URL.Path == "/media/grabbers/devices":
			fmt.Fprint(w, `<MediaContainer><Device key="8" uuid="device://tv.plex.grabbers.hdhomerun/1A2B3C4E"/></MediaContainer>`)
		case req.URL.Path == "/livetv/epg/channelmap":
			f.mapPolls++
			dev := req.URL.Query().Get("device")
			fmt.Fprint(w, `<MediaContainer>`)
			if f.bigLineup > 0 {
				for i := 0; i < f.bigLineup; i++ {
					fmt.Fprintf(w, `<ChannelMapping channelKey="%d.1" deviceIdentifier="%d.1" lineupIdentifier="%d.1"/>`, 1000+i, 1000+i, 1000+i)
				}
			} else if strings.HasSuffix(dev, "1A2B3C4D") {
				fmt.Fprint(w, `<ChannelMapping channelKey="10.1" deviceIdentifier="10.1" lineupIdentifier="10.1"/>`)
				if f.mapPolls > 2 { // the guide is still loading on the first poll
					fmt.Fprint(w, `<ChannelMapping channelKey="CNN &amp; Co" deviceIdentifier="8.1" lineupIdentifier="CNN &amp; Co"/>`)
				} else {
					fmt.Fprint(w, `<ChannelMapping deviceIdentifier="8.1"/>`)
				}
			} else {
				fmt.Fprint(w, `<ChannelMapping channelKey="2001.1" deviceIdentifier="2001.1" lineupIdentifier="2001.1"/>`)
			}
			fmt.Fprint(w, `</MediaContainer>`)
		case req.Method == "PUT" && strings.HasSuffix(req.URL.Path, "/channelmap"):
			f.puts[req.URL.Path] = req.URL.RawQuery
			fmt.Fprint(w, `<MediaContainer/>`)
		default:
			io.WriteString(w, `<MediaContainer/>`)
		}
	})
}

func syncRelay(plexURL string) *Relay {
	return &Relay{cfg: Config{
		DeviceID: "1A2B3C4D", Port: 8480,
		Custom: &CustomConfig{DeviceID: "1A2B3C4E", Port: 8481, Channels: []CustomChannel{{Name: "x"}}},
		Plex:   &PlexConfig{URL: plexURL, Token: "tok"},
	}}
}

func TestPlexSync(t *testing.T) {
	plexPoll = 10 * time.Millisecond
	f := &fakePlex{puts: map[string]string{}}
	srv := httptest.NewServer(f.handler(t))
	defer srv.Close()
	var out strings.Builder
	if err := syncRelay(srv.URL).plexSync(&out); err != nil {
		t.Fatal(err)
	}
	q := f.puts["/media/grabbers/devices/5/channelmap"]
	want := "channelMapping[8.1]=CNN+%26+Co&channelMappingByKey[8.1]=CNN+%26+Co&channelMapping[10.1]=10.1&channelMappingByKey[10.1]=10.1&channelsEnabled=8.1,10.1"
	if !strings.HasPrefix(q, want) {
		t.Errorf("IPTV channel map query:\n got %s\nwant %s...", q, want)
	}
	if !strings.Contains(f.puts["/media/grabbers/devices/8/channelmap"], "channelsEnabled=2001.1") {
		t.Errorf("web tuner channel map not saved: %v", f.puts)
	}
	calls := strings.Join(f.calls, "\n")
	for _, c := range []string{"PUT /livetv/dvrs/6/devices/8", "POST /livetv/dvrs/6/reloadGuide"} {
		if !strings.Contains(calls, c) {
			t.Errorf("missing call %q in:\n%s", c, calls)
		}
	}
	if strings.Count(calls, "reloadGuide") != 2 {
		t.Errorf("want a guide reload before and after saving:\n%s", calls)
	}
	if f.mapPolls < 3 {
		t.Errorf("sync did not wait for the guide to load (%d polls)", f.mapPolls)
	}
	if strings.Contains(calls, "PUT /livetv/dvrs/6/devices/5") {
		t.Errorf("IPTV tuner is already in the DVR; must not be added again")
	}
	if !strings.Contains(out.String(), "IPTV tuner: 2 channels, 2 matched to the guide, 2 enabled") {
		t.Errorf("report:\n%s", out.String())
	}
}

func TestPlexSyncRefusesOversizedList(t *testing.T) {
	plexPoll = 10 * time.Millisecond
	f := &fakePlex{puts: map[string]string{}, bigLineup: 900}
	srv := httptest.NewServer(f.handler(t))
	defer srv.Close()
	err := syncRelay(srv.URL).plexSync(io.Discard)
	if err == nil || !strings.Contains(err.Error(), "Plex accepts about") {
		t.Fatalf("want a size error, got %v", err)
	}
	if len(f.puts) != 0 {
		t.Errorf("nothing may be saved when the list is too big: %v", f.puts)
	}
}

func TestPlexSyncNeedsToken(t *testing.T) {
	t.Setenv("PLEX_TOKEN", "")
	r := &Relay{cfg: Config{Plex: &PlexConfig{URL: "http://plex"}}}
	if err := r.plexSync(io.Discard); err == nil || !strings.Contains(err.Error(), "PLEX_TOKEN") {
		t.Errorf("want a token error, got %v", err)
	}
}

func TestNumLess(t *testing.T) {
	in := []string{"10.2", "8.1", "10.1", "2001.1", "707.3", "707.10"}
	got := append([]string{}, in...)
	for i := range got {
		for j := i + 1; j < len(got); j++ {
			if numLess(got[j], got[i]) {
				got[i], got[j] = got[j], got[i]
			}
		}
	}
	if strings.Join(got, " ") != "8.1 10.1 10.2 707.3 707.10 2001.1" {
		t.Errorf("order: %v", got)
	}
}
