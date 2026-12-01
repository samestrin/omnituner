# Icons and guides

## Guide gaps

Plex ends a live TV session when the current show in the guide ends, and after five minutes when no show is listed at all. So every channel in the lineup always gets a show: wherever the guides have nothing for a channel (from two hours ago to seven days ahead), `omnituner` adds one-hour blocks named after the channel.

## Placeholder titles

Some guides list a show called "Channel No Longer Available" for a channel that still plays. `drop_titles` is a list of regexes (case-insensitive) on show titles; matching shows are removed and the gap is filled with the channel name. The default list holds only `^channel no longer available$`. Setting `drop_titles` replaces the default list; `[]` turns it off.

## Channel icons

Plex only loads public image URLs. It refuses images from LAN addresses, so `omnituner` cannot serve or fix icons itself. Instead it chooses which public URL each channel gets, in this order:

1. **`plex_logos`**: a JSON list of `{"title", "call_sign", "thumb"}`. A channel whose name matches a title (after the same name cleanup used for repeat feeds), or whose call sign matches (for local stations such as "ABC 10 (KGTV) San Diego"), gets that logo. A good source is Plex's own guide, whose logos are made for its dark screens: for each lineup in `/livetv/epg/countries/usa/tv.plex.providers.epg.cloud/lineups?postalCode=<zip>` on your Plex server, read `/livetv/epg/lineupchannels?lineup=<uuid>` and keep `title`, `callSign` and `thumb`.
2. **The guide or playlist logo**: the icon in the provider's guide, or the playlist's `tvg-logo`.
3. **Dark logos**: a logo that is mostly see-through with dark content is hard to see on Plex's dark guide. `omnituner` checks each logo once (results cached in `logo-check.json`) and wraps dark ones in `dark_logo_url`, which defaults to the free public service `images.weserv.nl` with a white background. Set `"dark_logo_url": ""` to turn this off. `{url}` in the value is replaced with the escaped logo URL.

4. **Overrides**: `logo_overrides` maps a channel name to a logo URL and wins over everything above. An empty value removes a wrong logo.
5. **Text tiles**: a channel still without a logo gets a tile with its name from `text_logo_url` (default: the free public service `placehold.co`; `{text}` is replaced with the escaped name, with `:` as a line break). Set `"text_logo_url": ""` to turn this off.

Channels with no guide entry still get one, with their name and icon, so Plex shows them properly.

## Show images

Most provider guides list shows without images, so Plex shows empty tiles. With a free [TMDB](https://www.themoviedb.org/settings/api) key in the environment (`TMDB_READ_TOKEN`, or `TMDB_API_KEY`), `omnituner` looks up each show title on TMDB once and adds its image to the guide. Shows on channels in a movie category are looked up as movies; all others as TV shows.

- Only an exact title match is used (case, punctuation and `&`/`and` are ignored), so few images are wrong. Some shows stay without an image.
- News, sports, weather, poker and event channels are skipped: their titles are too general to match safely. Placeholder titles such as "Paid Programming" and gap blocks named after the channel are skipped too.
- Shows that already have an image in the guide keep it.
- Lookups run in the background, about 25 a second, and are saved in `show-images.json` in the working directory. Each title is looked up again after 30 days. The first round for a large guide takes a few minutes; the guide gets the images from its next rebuild, and Plex shows them after its next guide refresh.
- Lookups go through `proxy` when one is set.

Set `"show_images": false` to turn this off while a key is set.

## Merging an antenna guide

`extra_xmltv` names a local XMLTV file to merge into `/epg.xml`, for example an over-the-air guide from Schedules Direct made with `tv_grab_zz_sdjson`. Antenna channels are numbered from their `8_3` style display name as `8.3`. When two stations share a number (a full-power station and a low-power repeater), the full-power one wins.

Schedules Direct's logo servers refuse Plex (HTTP 403). `ota_logos` points at a JSON object of call sign (without the dash) to a logo URL Plex can load, for example built from Plex's own antenna lineup: `{"KGTVDT": "https://..."}`.

To put an antenna tuner and `omnituner` in one Plex DVR, both use this merged guide; see [plex-setup.md](plex-setup.md).

## Shows from another guide

Some channels have no shows in any merged guide. `guide_map` gives such a channel the shows of a channel in another guide. Keys are lineup numbers (`"102.1"`) or channel names (`"Forensic Files"`); values are guide channel ids. A mapped channel's own shows are replaced. When the source has no shows, the channel is left as it was and the log says so.

Each source id is looked up first in the merged guide, so an IPTV local can use the antenna guide of the same station (`"102.1": "10.1"`). Ids not found there are looked up in `guides`, a list of extra XMLTV guides (URLs or files; gzip is unpacked). Extra guides add nothing on their own; only the mapped channels are used. Each is downloaded at most once every three hours.

```json
{
  "guides": ["https://example.com/free-channels.xml.gz"],
  "guide_map": {
    "102.1": "10.1",
    "Forensic Files": "forensic-files-us"
  }
}
```

To find a guide channel id, search the guide for the channel name and copy the `id` of its `<channel>` element. A web stream and a guide channel with the same name can still show different programs (for example a regional feed, or a YouTube loop), so map only channels that carry the same feed.
