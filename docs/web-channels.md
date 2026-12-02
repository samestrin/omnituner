# Web channels

The optional `custom` block runs a second fake HDHomeRun on its own port (default `8481`) with its own `tuner_count` (default `2`). Web streams then never use the IPTV subscriptions' connections.

## A channel

```json
{
  "category": "24/7 True Crime",
  "name": "Forensic Files",
  "type": "hls",
  "url": "https://example.com/forensic-files/master.m3u8",
  "logo": "https://example.com/forensic-files.png"
}
```

| Key | Meaning |
|---|---|
| `name` | The name shown in Plex. |
| `type` | `youtube`, `rumble`, `kick` or `hls`. |
| `url` | YouTube: a `watch?v=` URL or `https://www.youtube.com/@NAME/live`. Rumble: a video URL, or a channel page (`https://rumble.com/c/NAME/livestreams`), where `omnituner` finds the video that is live now. Kick: `https://kick.com/NAME`. `hls`: any direct `.m3u8` URL. |
| `category` | The group. The channel gets the last free numbers of that block, in config order, so it sits at the end of the group. |
| `number` | A fixed number instead of `category`, for example `"707.2"` to sit right after IPTV channel 707.1. |
| `next_to` | The name of another web channel. This one gets that channel's number with the next minor (`.2`, `.3`): a second source for the same channel. |
| `logo` | A public image URL for the guide. Plex will not load images from LAN addresses. |
| `offline_image` | A per-channel offline image, instead of the built-in one. |

Give each channel exactly one of `category`, `number` or `next_to`.

## How streams are found

- `youtube`, `rumble` and `kick` go through `yt-dlp`, which picks the best stream up to 1080p. When the site serves picture and sound separately (YouTube does when `yt-dlp` has no JavaScript runtime), `omnituner` joins them with `ffmpeg` without re-encoding. A found URL is reused for 20 minutes.
- `hls` URLs go straight to `ffmpeg`, which picks the highest resolution video and the best audio from the playlist, including playlists that carry audio separately.
- Every stream is copied to MPEG-TS (`ffmpeg -c copy`); captions and data tracks are dropped.

## When a stream is down

While a channel has no working stream, `omnituner` plays the offline image with silent audio for 20 seconds, then looks the stream up again, over and over. Plex keeps the channel open the whole time, and the picture comes back on its own. A stream that ends after running for at least 15 seconds is reconnected at once, and so is one that sends no video for 4 seconds. With `proxy` set and the VPN down, a "VPN down" image plays instead of the offline image (see [vpn.md](vpn.md)).

## Guide

Web channels get one-hour guide blocks named after the channel, seven days ahead.

## Keep yt-dlp current

YouTube changes often break older `yt-dlp` versions. Update it on a schedule (for example a weekly `yt-dlp -U`). With a fixed `watch?v=` URL, a stream that restarts under a new video id shows the offline image until you update the URL.
