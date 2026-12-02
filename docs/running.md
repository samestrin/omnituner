# Running as a service

## Docker

`docker compose up -d --build` builds an Alpine image with `ffmpeg` and `yt-dlp`, runs `omnituner` as a non-root user, mounts `./config.json` read-only and keeps `channel-map.json` and `logo-check.json` in `./data`. To update `yt-dlp` inside the image, rebuild it (`docker compose build --pull`). Plex must be able to reach ports `8480` (and `8481` for web channels) on the Docker host. For `plex-sync` or `auto_sync`, put `PLEX_TOKEN=...` in a `.env` file next to `docker-compose.yml`; compose passes it into the container.

## systemd

These steps run `omnituner` with systemd on Linux. Paths are examples.

### Files

```text
/opt/omnituner/omnituner           the binary
/opt/omnituner/config.json          your config (keep it private: it holds account keys)
```

`omnituner` writes `channel-map.json`, `logo-check.json` and `show-images.json` in its working directory, so that directory must be writable by the service user.

### Unit

```ini
[Unit]
Description=omnituner
After=network-online.target
Wants=network-online.target

[Service]
User=iptv
Environment=PLEX_TOKEN=xxxxxxxx
WorkingDirectory=/opt/omnituner
ExecStart=/opt/omnituner/omnituner /opt/omnituner/config.json
Restart=always
RestartSec=3

[Install]
WantedBy=multi-user.target
```

```bash
sudo cp omnituner.service /etc/systemd/system/
sudo systemctl daemon-reload
sudo systemctl enable --now omnituner
journalctl -u omnituner -f
```

### Updating

Restarting `omnituner` ends every stream that is playing through it. Check that nobody is watching first.

```bash
go build -o omnituner . && sudo install omnituner /opt/omnituner/omnituner && sudo systemctl restart omnituner
```

### Dependencies

- `ffmpeg` (any recent version). Some free streams use ad servers whose segment URLs have no `.ts` ending; `ffmpeg` 7 and later reject those unless told otherwise, which `omnituner` does not do yet.
- `yt-dlp` for YouTube, Rumble and Kick channels. Install the standalone release and update it weekly, for example with a systemd timer that runs `yt-dlp -U`. Distribution packages are usually too old.

## Reading the logs

`omnituner` logs to standard output (`journalctl -u omnituner` with systemd, `docker logs omnituner` with Docker). Each line about a stream starts with the channel: `ch <id> (<number> <name>)` for IPTV channels, `custom <number>` for web channels. To trace a playback error, look up the channel near the time it happened.

| Log line | Meaning |
|---|---|
| `session start (client <address>)` | Plex opened the channel. |
| `playing from <subscription>`, `live` | The feed that plays. |
| `<subscription> failed (...), trying next` | A source failed at once; the next one is tried. |
| `stream ended after <time>, <size> (...), reconnecting` | A feed ended after running; it is opened again in the same session. |
| `no video for 4s, reconnecting` | The source kept its connection open but sent no video for 4 seconds (12 seconds for HLS sources such as web channels) (20 seconds for a feed that has not sent its first video yet); the feed is restarted. A run that sent no video counts as failed, so the next source is tried. |
| `joined the same feed, dropped <n>s of repeated video` | After a reconnect, the source sent again what Plex already had; that part was dropped. |
| `new feed, started at a keyframe` | The stream switched to another source or to the offline image; time continues where it was. |
| `no data from the source for <time>` | A pause of 10 seconds or more; the source sent nothing. |
| `Plex stopped reading for <time> (omnituner is waiting to send)` | A pause of 10 seconds or more on the Plex side: the client or Plex stopped taking video. |
| `stream moving again` | The pause ended. |
| `no subscription works, playing offline image` | Every source failed; the offline image plays and the sources are tried again. |
| `... and the VPN is down, playing VPN image` | Every source failed and the check through the proxy failed too. |
| `VPN down: ...`, `VPN up again` | The VPN changed state (logged once per change). |
| `session end after <time>, <size> sent (<reason>)` | Plex closed the channel. `client closed` means Plex or the viewer ended it; `refused, all tuners in use` means no connection was free. |
| `ffmpeg <channel>: ...` | A message from `ffmpeg` for that channel. A message repeated within 10 seconds is printed once, with `(repeated N more times)`. |
| `show images: looked up N titles, M found` | A round of TMDB lookups ended. |

A playback error with `session end ... (client closed)` and no pause before it was ended by the viewer or the Plex client. A `no data from the source` line just before it points at the source; `Plex stopped reading` points at Plex or the network to the viewer.
