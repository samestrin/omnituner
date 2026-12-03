package main

import (
	_ "embed"
	"log"
	"os"
	"path/filepath"
	"sync"
)

// The default offline image ships inside the binary, so the relay needs no
// files next to it (useful in containers). ffmpeg needs a path, so the image
// is written to the temp directory once, on first use.
//
//go:embed assets/offline.jpg
var offlineJPG []byte

// vpn-down.jpg plays instead while a proxy is set and cannot reach the
// internet, so viewers know the VPN, not the channel, is down.
//
//go:embed assets/vpn-down.jpg
var vpnDownJPG []byte

// spinner.png is the loader ring that turns on every slate.
//
//go:embed assets/spinner.png
var spinnerPNG []byte

var (
	offlineOnce, vpnDownOnce, spinnerOnce sync.Once
	offlinePath, vpnDownPath, spinnerPath string
)

func defaultOfflineImage() string {
	offlineOnce.Do(func() { offlinePath = writeImage("omnituner-offline.jpg", offlineJPG) })
	return offlinePath
}

func vpnDownImage() string {
	vpnDownOnce.Do(func() { vpnDownPath = writeImage("omnituner-vpn-down.jpg", vpnDownJPG) })
	return vpnDownPath
}

func spinnerImage() string {
	spinnerOnce.Do(func() { spinnerPath = writeImage("omnituner-spinner.png", spinnerPNG) })
	return spinnerPath
}

func writeImage(name string, data []byte) string {
	p := filepath.Join(os.TempDir(), name)
	if err := os.WriteFile(p, data, 0644); err != nil {
		log.Printf("writing %s: %v", name, err)
	}
	return p
}
