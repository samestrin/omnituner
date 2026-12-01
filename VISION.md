# Vision

## Purpose

`omnituner` turns the live TV sources a person already has into one dependable channel lineup for their own media server. It is a virtual tuner: it accepts many inputs (IPTV playlists, public web live streams, an over-the-air guide), cleans and organizes them, keeps channels playing when a source fails, and presents the result to Plex as an ordinary network tuner with a proper guide.

It exists because live TV on a home server is fragile and messy. Playlists change without notice, streams drop in the middle of a show, guides do not match channel names, and Plex accepts only tuners. `omnituner` absorbs that mess so the viewer sees a guide that reads like a cable lineup and channels that keep playing.

The project is free software under the MIT license (see [LICENSE](LICENSE)). It is not for sale.

## Audience

- People who run their own Plex server and want live TV that behaves like cable: steady channels, a full guide, and sensible channel numbers.
- People with more than one source for the same channels (several subscriptions or providers, or a public stream next to a paid one) who want one channel that falls back between them.
- Technically comfortable users who are fine editing one config file and running a single program or container.

## Principles

- **Keep playing.** A failing source should cost a few seconds, not an error screen. Failover, reconnect and the offline screen come before new features.
- **The user decides the lineup.** Defaults are neutral and general; grouping, filtering and naming are the user's to set in their own config.
- **Plain inputs, plain outputs.** Standard M3U and XMLTV in, a standard HDHomeRun interface and XMLTV out. No lock-in to one provider.
- **Small and local.** One program, one config file, no database, no account. It runs on the same machine as the media server or next to it.
- **Honest about limits.** What it cannot do is documented, not hidden.

## Out of scope

- **No content.** `omnituner` provides no channels, playlists, accounts or streams, and does not help find them. Users bring sources they are allowed to use.
- **No copy-protection removal.** DRM-protected streams are not supported and will not be.
- **No re-encoding by default.** Streams are copied, not transcoded; transcoding stays the media server's job.
- **No hosted service.** No cloud version, no paid tier, no telemetry, no accounts.
- **No replacement for the media server.** Recording, playback, users and clients remain Plex's job; `omnituner` only feeds it.

## Direction

- Support for HDHomeRun clients beyond Plex (for example Jellyfin and Emby), once tested.
- A read-only status page to review the lineup and channel matches, so the config file is not the only window into what `omnituner` decided (done in 0.2.0; editing from the browser stays out, to keep one config file).
- Broader source matching across providers (guide ids, logos and names) with clear reports of what matched and why.
