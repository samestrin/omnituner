package main

import (
	"context"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// useProxy turns the proxy on for one test and off again after it.
func useProxy(t *testing.T, raw string) {
	t.Helper()
	u, err := parseProxy(raw)
	if err != nil {
		t.Fatal(err)
	}
	setProxy(u)
	t.Cleanup(func() { setProxy(nil) })
}

func TestParseProxy(t *testing.T) {
	if u, err := parseProxy(""); u != nil || err != nil {
		t.Errorf("empty: got %v, %v; want no proxy", u, err)
	}
	if u, err := parseProxy("http://gluetun:8888"); err != nil || u.Host != "gluetun:8888" {
		t.Errorf("http: got %v, %v", u, err)
	}
	for _, bad := range []string{"socks5://h:1080", "ftp://h:21", "https://h:8888", "gluetun:8888", "http://", "http://%zz"} {
		if _, err := parseProxy(bad); err == nil {
			t.Errorf("%q: accepted, want an error", bad)
		}
	}
	// A password in the URL is not shown in the error.
	if _, err := parseProxy("socks5://user:secret@h:1080"); err == nil || strings.Contains(err.Error(), "secret") {
		t.Errorf("error shows the password: %v", err)
	}
}

func TestLoadConfigRejectsBadProxy(t *testing.T) {
	p := filepath.Join(t.TempDir(), "config.json")
	if err := os.WriteFile(p, []byte(`{"subscriptions":[{"name":"a","m3u":"x"}],"proxy":"socks5://h:1080"}`), 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := loadConfig(p); err == nil || !strings.Contains(err.Error(), "proxy") {
		t.Fatalf("got %v, want a proxy error", err)
	}
}

func TestHTTPClientGoesThroughProxy(t *testing.T) {
	var host atomic.Value
	proxy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		host.Store(r.URL.Host) // a proxy gets the full URL
		w.Write([]byte("via proxy"))
	}))
	defer proxy.Close()
	useProxy(t, proxy.URL)

	body, err := fetchPage(context.Background(), "http://origin.invalid/page")
	if err != nil {
		t.Fatal(err)
	}
	if body != "via proxy" || host.Load() != "origin.invalid" {
		t.Fatalf("body %q, proxy saw host %v; want the request through the proxy", body, host.Load())
	}
}

func TestProxyDownFailsClosed(t *testing.T) {
	var direct atomic.Int32
	origin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		direct.Add(1)
	}))
	defer origin.Close()
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	dead := "http://" + l.Addr().String()
	l.Close() // nothing listens here now
	useProxy(t, dead)

	if _, err := fetchPage(context.Background(), origin.URL); err == nil {
		t.Fatal("request worked with the proxy down; want an error")
	}
	if direct.Load() != 0 {
		t.Fatal("request went out directly with the proxy down")
	}
}

func TestFFmpegGetsProxyEnv(t *testing.T) {
	p := filepath.Join(t.TempDir(), "ffmpeg")
	script := "#!/bin/sh\nprintf 'proxy=%s no=%s%s' \"$http_proxy\" \"$no_proxy\" \"$NO_PROXY\"\n"
	if err := os.WriteFile(p, []byte(script), 0755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("no_proxy", "*")
	t.Setenv("NO_PROXY", "*")
	useProxy(t, "http://127.0.0.1:8888")

	var out strings.Builder
	if err := runFFmpeg(context.Background(), p, "t", &out, nil); err != nil {
		t.Fatal(err)
	}
	if got := out.String(); got != "proxy=http://127.0.0.1:8888 no=" {
		t.Fatalf("ffmpeg env: %q", got)
	}
}

func TestYtdlpArgsProxy(t *testing.T) {
	if slices.Contains(ytdlpArgs("https://x/live"), "--proxy") {
		t.Error("--proxy given with no proxy set")
	}
	useProxy(t, "http://127.0.0.1:8888")
	a := ytdlpArgs("https://x/live")
	i := slices.Index(a, "--proxy")
	if i < 0 || a[i+1] != "http://127.0.0.1:8888" || a[len(a)-1] != "https://x/live" {
		t.Fatalf("args: %v", a)
	}
}

// TestFFmpegHLSLeak runs the real ffmpeg on an HLS stream at a host that does
// not exist. Every request (the playlist and each piece) must reach the proxy.
func TestFFmpegHLSLeak(t *testing.T) {
	bin, err := exec.LookPath("ffmpeg")
	if err != nil {
		t.Skip("ffmpeg not installed")
	}
	dir := t.TempDir()
	mk := exec.Command(bin, "-hide_banner", "-loglevel", "error",
		"-f", "lavfi", "-i", "testsrc=duration=3:size=160x120:rate=10",
		"-c:v", "mpeg2video", "-f", "hls", "-hls_time", "1", "-hls_list_size", "0",
		"-hls_playlist_type", "vod", "-hls_segment_filename", filepath.Join(dir, "p%d.ts"),
		filepath.Join(dir, "index.m3u8"))
	if out, err := mk.CombinedOutput(); err != nil {
		t.Fatalf("make HLS: %v %s", err, out)
	}
	pieces, _ := filepath.Glob(filepath.Join(dir, "p*.ts"))
	if len(pieces) < 2 {
		t.Fatalf("want 2+ pieces, got %d", len(pieces))
	}

	var mu sync.Mutex
	seen := map[string]bool{}
	proxy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Hostname() != "origin.invalid" { // ffmpeg may add :80
			http.Error(w, "wrong host", http.StatusBadGateway)
			return
		}
		mu.Lock()
		seen[r.URL.Path] = true
		mu.Unlock()
		http.ServeFile(w, r, filepath.Join(dir, filepath.Base(r.URL.Path)))
	}))
	defer proxy.Close()
	useProxy(t, proxy.URL)

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	var n countBytes
	if err := runFFmpeg(ctx, bin, "t", &n, liveArgs([]string{"http://origin.invalid/index.m3u8"})); err != nil {
		t.Fatalf("ffmpeg: %v", err)
	}
	if n == 0 {
		t.Fatal("ffmpeg wrote no video")
	}
	mu.Lock()
	defer mu.Unlock()
	if !seen["/index.m3u8"] {
		t.Error("playlist did not go through the proxy")
	}
	for _, p := range pieces {
		if name := "/" + filepath.Base(p); !seen[name] {
			t.Errorf("piece %s did not go through the proxy", name)
		}
	}
}

type countBytes int

func (c *countBytes) Write(p []byte) (int, error) { *c += countBytes(len(p)); return len(p), nil }

// checkProxy is a fake proxy whose answer to the VPN check is status.
func checkProxy(t *testing.T, status int) *atomic.Int32 {
	var hits atomic.Int32
	proxy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		w.WriteHeader(status)
	}))
	t.Cleanup(proxy.Close)
	useProxy(t, proxy.URL)
	old := proxyCheckURL
	proxyCheckURL = "http://check.invalid/generate_204"
	t.Cleanup(func() { proxyCheckURL = old })
	return &hits
}

func TestVPNDownNoProxy(t *testing.T) {
	setProxy(nil)
	if vpnDown(context.Background()) {
		t.Fatal("VPN down with no proxy set")
	}
}

func TestVPNUp(t *testing.T) {
	checkProxy(t, http.StatusNoContent)
	if vpnDown(context.Background()) {
		t.Fatal("VPN down while the check answers 204")
	}
}

func TestVPNDownWhenProxyFails(t *testing.T) {
	hits := checkProxy(t, http.StatusBadGateway) // gluetun with no tunnel
	if !vpnDown(context.Background()) {
		t.Fatal("VPN up while the proxy answers 502")
	}
	vpnDown(context.Background())
	if hits.Load() != 1 {
		t.Errorf("checked %d times within %s, want 1", hits.Load(), vpnCheckEvery)
	}
}

func TestVPNDownWhenProxyGone(t *testing.T) {
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	dead := "http://" + l.Addr().String()
	l.Close()
	useProxy(t, dead)
	if !vpnDown(context.Background()) {
		t.Fatal("VPN up while nothing listens at the proxy")
	}
}

func TestProxyCheckURLSetting(t *testing.T) {
	t.Cleanup(func() { setProxyCheck("") })
	for _, bad := range []string{"ftp://x/", "nohost", "http://"} {
		if setProxyCheck(bad) == nil {
			t.Errorf("%q accepted", bad)
		}
	}
	if err := setProxyCheck("https://example.org/ok"); err != nil || proxyCheckURL != "https://example.org/ok" {
		t.Errorf("good URL: %v, %q", err, proxyCheckURL)
	}
}

// When every source fails and the VPN is down, the VPN image plays, not the
// offline image.
func TestRemuxPlaysVPNImageWhenVPNDown(t *testing.T) {
	p := filepath.Join(t.TempDir(), "ffmpeg")
	script := "#!/bin/sh\ncase \"$*\" in\n*vpn-down*) printf VPN; sleep 0.05 ;;\n*-loop*) printf SLATE; sleep 0.05 ;;\nesac\n"
	if err := os.WriteFile(p, []byte(script), 0755); err != nil {
		t.Fatal(err)
	}
	r := remuxRelay(p, 1, 1)

	checkProxy(t, http.StatusBadGateway)
	w := runRemux(t, r, func(b string) bool { return len(b) >= 3 })
	if got := w.Body.String(); !strings.HasPrefix(got, "VPN") {
		t.Errorf("VPN down: got %q, want the VPN image", got)
	}

	checkProxy(t, http.StatusNoContent)
	w = runRemux(t, r, func(b string) bool { return len(b) >= 5 })
	if got := w.Body.String(); !strings.HasPrefix(got, "SLATE") {
		t.Errorf("VPN up: got %q, want the offline image", got)
	}
}
