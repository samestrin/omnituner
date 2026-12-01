# Privacy: a VPN through a proxy

`omnituner` has no VPN code. It can send its internet traffic through an HTTP proxy, and a VPN client such as [gluetun](https://github.com/qdm12/gluetun) offers one. gluetun supports many VPN providers (NordVPN, Mullvad, Proton VPN, Surfshark, Private Internet Access and others) and any plain WireGuard or OpenVPN setup, so the provider is your choice.

## What goes through the proxy

With `"proxy"` set in `config.json`, all of this goes through it:

- playlists, guides, logo checks and stream checks
- every stream `ffmpeg` plays (each HLS piece too, and HTTPS)
- `yt-dlp` lookups for YouTube, Rumble and Kick

Plex traffic does not: `plex-sync` and Plex reading the tuner stay on your network.

If the proxy is down, requests fail. `omnituner` never falls back to a direct connection.

Only `http://` proxies work, because `ffmpeg` supports no other kind. The proxy carries HTTPS streams encrypted (it only sees the host name).

## When the VPN is down

When every source of a channel fails, `omnituner` fetches one small page through the proxy (`proxy_check_url`, default `https://www.gstatic.com/generate_204`). If that fails too, the VPN is down, not the channel: viewers see a "VPN down" image instead of "Channel offline", and the log says `VPN down`. `omnituner` keeps retrying, and the channel comes back by itself when the VPN reconnects (the log says `VPN up again`). The check goes through the VPN, so it does not show your address, and it runs at most every 15 seconds, only while a channel is failing.

## gluetun with Docker Compose

`docker-compose.yml` has a gluetun service you can turn on. Put your provider settings in a `.env` file next to it (keep it private), for example for NordVPN:

```bash
VPN_SERVICE_PROVIDER=nordvpn
OPENVPN_USER=your-service-username
OPENVPN_PASSWORD=your-service-password
SERVER_COUNTRIES=United States
```

For NordVPN these are the "service credentials" from the Nord account dashboard, not your login. Other providers: see the gluetun wiki for the variable names.

Then set this in `config.json`:

```json
"proxy": "http://gluetun:8888"
```

## gluetun next to a systemd install

Run gluetun alone with its proxy open only to the same machine:

```bash
docker run -d --name gluetun --restart unless-stopped \
  --cap-add NET_ADMIN --device /dev/net/tun \
  --env-file /path/to/vpn.env -e HTTPPROXY=on \
  -p 127.0.0.1:8888:8888 qmcgaw/gluetun
```

and set `"proxy": "http://127.0.0.1:8888"`. Binding to `127.0.0.1` keeps other devices on your network from using the proxy.

## Check it

```bash
curl -x http://127.0.0.1:8888 https://ipinfo.io/ip   # the VPN address
curl https://ipinfo.io/ip                            # your own address
```

On start-up `omnituner` logs `proxy: on (host:port)`. While a channel plays, `ss -tnp | grep ffmpeg` should show `ffmpeg` connected only to the proxy.
