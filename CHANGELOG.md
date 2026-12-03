# Changelog

All notable changes to omnituner are documented in this file. The format follows [Keep a Changelog](https://keepachangelog.com/en/1.1.0/), and the project uses [Semantic Versioning](https://semver.org/spec/v2.0.0.html).

## [Unreleased]

## [0.2.1] - 2026-12-03

### Changed

- Translation: a listed channel now gets the captions itself, with its own sound, instead of a separate copy, since people watch the captioned channel together. Set `"copy": true` on a channel for the old behavior (a translated copy on the next minor number, with the original left as it is).
- Translation: a caption stays up until the next one when the next starts within 2 seconds, so the screen does not go blank between lines while someone keeps talking. A caption also stays up long enough to read (17 characters per second, the same rate video-subtitles uses).

## [0.2.0] - 2026-12-02

### Added

- Status page at `/` (data at `/status.json`): subscriptions with health and connections in use, what is playing now and from which feed, the lineup by number block with each channel's sources and the show on now, filters for channels with no guide or one source only, and the web channels. Read-only; no URLs or keys are shown.
- Translated captions (`translate`): a listed channel gets a copy on the next minor number (for example 706.2 "CA: ICI RDI (English)") that plays the feed 15 seconds behind live with captions in your language. The sound goes to your own Whisper server, the words to your own LLM, and the translation goes into the video as CEA-608 closed captions at the moment it was said. A "Translation Starting" picture plays while the delay fills, with a caption so Plex offers the caption track from the start. The channel's own captions are removed from the copy, so they do not mix with the translation. The start picture is made in the source's picture size and frame rate, so Plex does not restart its converter when the feed begins. Short pauses in the source (4 to 6 seconds is normal for many feeds) are covered by the delay and do not bring the picture back. A malformed LLM reply is asked again once. H.264 channels only. See `docs/translation.md`.

### Changed

- New look for the "Channel Offline", "VPN Down" and "Translation Starting" screens: the omnituner artwork, title-case titles, and a turning loader ring. The images are JPEGs now, so the binary is smaller than with three large PNGs.
- A live stream that sends no video is restarted after 4 seconds instead of 8 (12 seconds for HLS inputs such as web channels, which arrive in pieces with normal pauses between them). Some Plex apps give up after about 9 seconds without video, which left too little time for the new feed to start. The splicer makes a restart seamless, so restarting sooner costs little.

### Fixed

- Two channels could get the same number (for example 700.1): a country channel with no main channel ("CA: ICI RDI") was numbered in a second round that did not know the numbers the first round gave out. Plex then played one channel with the other's guide.
- A new feed gets its full start time (20 seconds) until its first audio or video goes out. Before, the stream tables sent at the start counted, so a new feed could be cut off after 4 seconds and the channel switched sources for no reason.

## [0.1.0] - 2026-12-01

First release.

### Added

- HDHomeRun emulation (`/discover.json`, `/lineup.json`, `/lineup_status.json`) so Plex Live TV accepts `omnituner` as a tuner.
- Any number of IPTV subscriptions (`subscriptions`), matched by stream id or network name across providers; each channel keeps an ordered list of backup sources, and a failing stream moves to the next one inside the same Plex session (`remux`, on by default). The older `a` / `b` keys still work.
- A live stream that sends no video for 8 seconds is restarted (same source first, then the next), even when the source keeps its connection open, so the Plex client does not give up first. A newly started feed gets 20 seconds for its first video, and a run that sent no video counts as failed, so sources do not flip back and forth while a source is down.
- Reconnects are seamless (`splice`, on by default): the feeds of one Plex session are joined into one MPEG-TS stream whose time only moves forward, seconds a source sends again after a reconnect are dropped, a new source or the offline image starts at a keyframe, and packet counters stay continuous. Before, a reconnect could show a loop, choppy video and an echo.
- Per-subscription connection limits (`max_streams`); viewers are spread across subscriptions.
- `omnituner plex-sync` saves the lineup in Plex; `plex.auto_sync` does it on start-up and on every lineup change.
- XMLTV guide at `/epg.xml`, keyed by channel number, with `tvg-id`, name and cleaned-name matching. Per-subscription guides (`epg_url`) are merged after the main one.
- Guide gaps are filled with one-hour blocks named after the channel, so Plex never ends a live session early for lack of a listed show.
- `drop_titles`: guide shows titled "Channel No Longer Available" (or any title you list) are removed, so a working channel shows its name instead.
- `guide_map` and `guides`: a channel can take its shows from another guide channel, such as the antenna guide of the same station or a public XMLTV guide.
- Merging a local antenna guide (`extra_xmltv`).
- Channel grouping into number blocks by type, with filters (`exclude_categories`, `exclude_channels`, `category_only`), repeat-feed merging, and country versions numbered next to their main channel. Rules ship in `rules.default.json` with neutral, general groups; your own groups go in `config.json`.
- A second tuner for web channels (`youtube`, `rumble`, `kick`, `hls`) with an offline image while a stream is down.
- Guide icons from public sources (`plex_logos`, `ota_logos`), dark logos shown on a white background (`dark_logo_url`), text logo tiles for channels with no logo (`text_logo_url`), logo overrides (`logo_overrides`), cleaner names in Plex (`display_strip`), and guide entries for channels the provider guide lacks.
- Show images: with a TMDB key (`TMDB_READ_TOKEN` or `TMDB_API_KEY`), each show title is looked up once on TMDB and its image is added to the guide. Exact title matches only; news, sports and weather channels are skipped. Results are saved in `show-images.json`. `show_images: false` turns it off.
- `proxy`: all internet traffic (playlists, guides, logos, `ffmpeg` streams, `yt-dlp`) can go through an HTTP proxy, such as a VPN client like gluetun. Plex traffic stays local. If the proxy is down, requests fail instead of going out directly. See `docs/vpn.md`.
- "VPN down" image: with `proxy` set, when every source of a channel fails, a small check page (`proxy_check_url`) is fetched through the proxy. If it fails too, viewers see "VPN down" instead of "Channel offline", and the log says so.
- Session logs: each Plex request for a channel logs its start (client address), which subscription or web stream played, how long each feed ran and how much it sent, and its end with the total and the reason. `ffmpeg` lines carry the channel, and a message repeated within 10 seconds is printed once with a count.
- Stall logs: a pause of 10 seconds or more in a stream is logged once, naming the side that stopped ("Plex stopped reading" or "no data from the source"), and again when data flows.
- The offline image is built into the binary; `offline_image` is optional.
- Docker image with `ffmpeg` and `yt-dlp`, a non-root user, a read-only config mount and a data volume.
- Release binaries for Linux and macOS (`amd64`, `arm64`) with a `checksums.txt` file.

[Unreleased]: https://github.com/samestrin/omnituner/compare/v0.2.1...HEAD
[0.2.1]: https://github.com/samestrin/omnituner/releases/tag/v0.2.1
[0.2.0]: https://github.com/samestrin/omnituner/releases/tag/v0.2.0
[0.1.0]: https://github.com/samestrin/omnituner/releases/tag/v0.1.0
