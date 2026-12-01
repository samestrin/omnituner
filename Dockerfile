# Build
FROM golang:1.26-alpine AS build
WORKDIR /src
COPY go.mod ./
COPY *.go rules.default.json ./
COPY assets ./assets
ARG VERSION=dev
RUN CGO_ENABLED=0 go build -trimpath -ldflags="-s -w -X main.version=${VERSION}" -o /out/omnituner .

# Run: ffmpeg for remuxing, yt-dlp (needs python3) for YouTube, Rumble and Kick.
FROM alpine:3
RUN apk add --no-cache ffmpeg python3 ca-certificates tzdata \
 && wget -q -O /usr/local/bin/yt-dlp https://github.com/yt-dlp/yt-dlp/releases/latest/download/yt-dlp \
 && chmod 0755 /usr/local/bin/yt-dlp \
 && adduser -D -H -u 10001 relay \
 && mkdir -p /data && chown relay /data
COPY --from=build /out/omnituner /usr/local/bin/omnituner
USER relay
# channel-map.json, logo-check.json and show-images.json are written to the working directory.
WORKDIR /data
EXPOSE 8480 8481
ENTRYPOINT ["omnituner", "/config/config.json"]
