# plex-sync

Plex keeps, for each tuner, a saved list of which channels are enabled and which guide channel each one maps to. When `omnituner`'s lineup changes (new channels, removed channels, new numbers), Plex only picks that up after the list is saved again. `plex-sync` does that.

## Setup

Add a `plex` block to `config.json`:

```json
"plex": {
  "url": "https://PLEX_HOST:32400",
  "insecure_tls": true,
  "auto_sync": true
}
```

| Key | Meaning |
|---|---|
| `url` | Your Plex server. |
| `dvr` | The Plex DVR to use. Default: the DVR that already holds the `omnituner` tuner. |
| `tuner_url` | How Plex reaches `omnituner`, for example `http://10.0.0.5`. Only needed when Plex does not know one of the tuners yet (for example the web channel tuner); the port is added for you. |
| `insecure_tls` | Accept Plex's self-signed certificate. |
| `auto_sync` | Run the sync after start-up and whenever the lineup changes. |

The Plex token comes from the `PLEX_TOKEN` environment variable (`plex.token` in the config also works, but keeps a secret in the file).

## Running it

```bash
PLEX_TOKEN=xxxxxxxx ./omnituner plex-sync config.json
```

`omnituner` itself must be running: Plex reads the lineup and guide from it. The command prints what it did, for example:

```text
DVR 6, guide lineup://tv.plex.providers.epg.xmltv/...
IPTV tuner: 287 channels, 287 matched to the guide, 287 enabled
web tuner: 68 channels, 68 matched to the guide, 68 enabled
guide reload started
```

## What it does

1. Finds the DVR (from `plex.dvr`, or the one holding the `omnituner` tuner, or the only XMLTV DVR).
2. Registers any `omnituner` tuner Plex does not know yet, and adds it to that DVR.
3. Tells Plex to reload the guide, and waits (up to five minutes) until the guide covers every channel.
4. Saves each tuner's channel list in one request: every channel Plex matched to the guide, enabled.
5. Reloads the guide again so Plex shows the saved list.

## Limits

- **About 470 channels per tuner.** Plex sends the whole list in one URL and rejects it past about 32 KB. `plex-sync` stops with a clear message instead of saving part of the list; remove channels with `exclude_channels` or `exclude_categories`.
- **Creating the DVR is a one-time manual step.** See [plex-setup.md](plex-setup.md).
- **Antenna tuners are left alone.** Only `omnituner`'s own tuners are changed.
- **It uses Plex's web app API,** which Plex does not document and may change.
