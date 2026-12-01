package main

import (
	"context"
	"fmt"
	"log"
	"net/http"
	"net/url"
	"os"
	"strings"
	"sync"
	"time"
)

// proxyURL is the HTTP proxy all internet traffic goes through (for example
// gluetun's, for a VPN), or "" for a direct connection. ffmpeg and yt-dlp
// get it too. Plex traffic does not use it (plexsync.go has its own client).
var proxyURL string

// parseProxy checks the "proxy" setting. Only http:// works, because that is
// the only kind ffmpeg supports.
func parseProxy(s string) (*url.URL, error) {
	if s == "" {
		return nil, nil
	}
	u, err := url.Parse(s)
	if err != nil {
		return nil, fmt.Errorf("bad proxy: %w", err)
	}
	if u.Scheme != "http" || u.Host == "" {
		return nil, fmt.Errorf("bad proxy %q: use http://host:port", u.Redacted())
	}
	return u, nil
}

// setProxy sends httpClient, ffmpeg and yt-dlp through u; nil means direct.
// A fixed proxy ignores NO_PROXY, so no host skips it, and when the proxy is
// down requests fail instead of going out directly.
func setProxy(u *url.URL) {
	vpnCheck.Lock()
	vpnCheck.at, vpnCheck.down = time.Time{}, false
	vpnCheck.Unlock()
	if u == nil {
		proxyURL = ""
		httpClient.Transport = nil
		return
	}
	proxyURL = u.String()
	tr := http.DefaultTransport.(*http.Transport).Clone()
	tr.Proxy = http.ProxyURL(u)
	httpClient.Transport = tr
}

// proxyEnv is the environment for ffmpeg: ffmpeg reads http_proxy for every
// connection it makes (each HLS piece too). no_proxy is removed so no host
// skips the proxy. nil (inherit) when there is no proxy.
func proxyEnv() []string {
	if proxyURL == "" {
		return nil
	}
	var env []string
	for _, kv := range os.Environ() {
		name, _, _ := strings.Cut(kv, "=")
		switch strings.ToLower(name) {
		case "http_proxy", "https_proxy", "no_proxy":
			continue
		}
		env = append(env, kv)
	}
	return append(env, "http_proxy="+proxyURL)
}

// defaultProxyCheckURL answers "204 No Content" to anyone; a tiny request.
const defaultProxyCheckURL = "https://www.gstatic.com/generate_204"

var (
	proxyCheckURL = defaultProxyCheckURL
	vpnCheckEvery = 15 * time.Second // a result is reused this long
	vpnCheck      struct {
		sync.Mutex
		at   time.Time
		down bool
	}
)

func setProxyCheck(s string) error {
	if s == "" {
		proxyCheckURL = defaultProxyCheckURL
		return nil
	}
	u, err := url.Parse(s)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
		return fmt.Errorf("bad proxy_check_url %q: use an http:// or https:// URL", s)
	}
	proxyCheckURL = s
	return nil
}

// vpnDown reports whether a proxy is set and cannot reach the internet. It
// is asked only after every source failed, so a working proxy costs nothing.
// Changes are logged once.
func vpnDown(ctx context.Context) bool {
	if proxyURL == "" {
		return false
	}
	vpnCheck.Lock()
	defer vpnCheck.Unlock()
	if !vpnCheck.at.IsZero() && time.Since(vpnCheck.at) < vpnCheckEvery {
		return vpnCheck.down
	}
	cctx, cancel := context.WithTimeout(ctx, 8*time.Second)
	defer cancel()
	var why string
	req, err := http.NewRequestWithContext(cctx, "GET", proxyCheckURL, nil)
	if err == nil {
		var resp *http.Response
		if resp, err = httpClient.Do(req); err == nil {
			resp.Body.Close()
			if resp.StatusCode >= 400 {
				why = resp.Status
			}
		}
	}
	if err != nil {
		why = err.Error()
	}
	if ctx.Err() != nil {
		return vpnCheck.down // the viewer left; keep the last result
	}
	down := why != ""
	if down && !vpnCheck.down {
		log.Printf("VPN down: %s through the proxy failed (%s)", proxyCheckURL, why)
	} else if !down && vpnCheck.down {
		log.Printf("VPN up again")
	}
	vpnCheck.at, vpnCheck.down = time.Now(), down
	return down
}
