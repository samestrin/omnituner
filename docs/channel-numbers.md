# Channel numbers and filters

`omnituner` gives every channel a number inside a block for its type, so related channels sit together in the Plex guide.

## Default blocks

| Group | Numbers |
|---|---|
| Locals | 100–199 |
| News | 200–279 |
| News - Business | 280–289 |
| News - International | 290–299 |
| Sports | 400–699 |
| Entertainment | 700–1199 |
| Movies | 1200–1499 |
| Kids | 1500–1549 |
| Anime | 1550–1599 |
| Documentaries | 1600–1699 |
| Tech | 1700–1799 |
| Music | 1800–1899 |
| PPV / Events | 1900–1999 |
| Weather | 2000–2049 |
| 24/7 Shows | 2100–2499 |

A channel joins the first group whose keywords match its name. If none match, the playlist's `group-title` decides. Anything left goes to Entertainment. Groups are checked in the order they appear in [rules.default.json](../rules.default.json), so an earlier group wins a tie ("FOX WEATHER" is Weather, not Locals; "FOX SPORTS" is Sports).

The blocks, keywords and network aliases ship in `rules.default.json`, which is built into the binary. To change them, copy `categories` and/or `same_network` from that file into `config.json` and edit them there. Setting `categories` replaces the whole list.

## Your own groups

The defaults are deliberately general. To split a group, add a smaller block in front of it in your copy of `categories`. For example, to give true-crime channels their own numbers inside the 24/7 area:

```json
{"name": "24/7 True Crime", "start": 2500, "end": 2599, "keywords": ["TRUE CRIME", "DATELINE", "FORENSIC"]}
```

Put it before `24/7 Shows` in the list so it wins the match, and make sure blocks do not overlap. Web channels can use the new name as their `category`.

## Stable numbers

Numbers are saved in `channel-map.json` in the working directory, so they stay the same across restarts. A new channel gets the next free number in its block, in name order. A channel whose block is full is left out and logged.

Inside a block, numbers follow name order the first time; later additions go to the next free number. To renumber everything from scratch, stop `omnituner`, move `channel-map.json` aside, and start it again (Plex then needs its channel list saved again, see [plex-setup.md](plex-setup.md)).

## Filters

Filters run before repeat feeds are merged, so a wanted feed never loses to an unwanted copy.

| Key | Effect |
|---|---|
| `exclude_categories` | Leaves whole groups out. Default `["PPV / Events"]`; set `[]` to keep everything. |
| `exclude_channels` | A list of regexes on channel names. Matching is case-insensitive and runs of spaces count as one. |
| `category_only` | Per group, keeps only channels matching one of the regexes, for example `{"Locals": ["SAN DIEGO", "LOS ANGELES"]}`. |

## Repeat feeds

With `dedupe` on (the default), `omnituner` keeps one feed per network. Names are compared after removing country prefixes (`US:`, `USA`), words such as `HD`, `FHD`, `EAST`, `WEST`, `CHANNEL`, `NETWORK`, `TV`, text in parentheses, and spacing. So "USA FOX NEWS", "US: FOX News" and "US: FOX NEWS HD" are one channel, and so are "ESPN2" and "ESPN 2 HD". The feed with a `tvg-id` (it has guide data) becomes the channel; then the higher-priority subscription; then the lowest stream id. The other feeds become its backups, feeds from another time zone ("WEST") last.

Renamed networks are joined with `same_network`, a map from one normalized name to another (for example `"MSNOW": "MSNBC"` or `"EPIX": "MGM"`). Setting it in `config.json` replaces the default list.

## Country versions

A channel whose name starts with `CA:`, `UK:`, `GB:`, `AU:`, `NZ:` or `IE:` and whose main version is in the lineup gets the main channel's number with the next free minor: "CA: HGTV HD" becomes 707.3 when US HGTV is 707.1 and 707.2 is taken. Without a main version it is numbered normally.

## Plex's channel limit

Plex saves at most about 470 channels per tuner, because it sends the whole channel list in one URL and rejects it past about 32 KB. Keep the lineup under that with the filters above.
