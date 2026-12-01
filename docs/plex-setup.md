# Plex setup

`omnituner` is two tuners: the IPTV tuner on port `8480` and, if you use web channels, the web tuner on port `8481`. Each is added to Plex once.

## First tuner, with the XMLTV guide

1. In Plex, open Settings, Live TV & DVR, and choose Set up Plex DVR.
2. If Plex does not list the device, enter `<host>:8480`.
3. On the guide step, use the link "Have an XMLTV guide on your server? Click here to use it." and enter `http://<host>:8480/epg.xml`.
4. Plex matches guide channels to tuner channels by number. Save.

## When Plex hides the XMLTV option

When a DVR already exists (for example an antenna DVR on Plex's own guide), the Plex web app offers only "Add Another Device", which joins that DVR and hides the XMLTV option. You can create the XMLTV DVR through Plex's API instead. All calls take your Plex token as `X-Plex-Token`.

Register the tuner (once per port):

```bash
curl -X POST "http://<plex>:32400/media/grabbers/tv.plex.grabbers.hdhomerun/devices?uri=http%3A%2F%2F<host>%3A8480&X-Plex-Token=<token>"
```

Create a DVR for it with the XMLTV guide. The `device` value is the device's `uuid` from the answer above (`device://tv.plex.grabbers.hdhomerun/<DeviceID>`); the `lineup` value is `lineup://tv.plex.providers.epg.xmltv/<URL-encoded epg.xml URL>#<title>`, URL-encoded again as a query value:

```bash
curl -X POST "http://<plex>:32400/livetv/dvrs?device=<device>&lineup=<lineup>&language=eng&X-Plex-Token=<token>"
```

## Saving the channel list

After the first setup, and whenever the lineup changes, Plex needs the list of enabled channels saved again. Run [`omnituner plex-sync`](plex-sync.md), or turn on `plex.auto_sync`.

## Adding the web tuner and an antenna to the same DVR

`plex-sync` adds the web channel tuner to the DVR for you (set `plex.tuner_url` if Plex has never seen it). An antenna tuner can join the same DVR too, when its guide is merged into `epg.xml` (see [icons-and-guides.md](icons-and-guides.md)): register it, save its channel list, then `PUT /livetv/dvrs/<dvr>/devices/<key>`.

## Tuner count

Plex stores a device's tuner count when it is added. After changing `max_streams` or `tuner_count`, Plex may keep the old count until Plex Media Server restarts.
