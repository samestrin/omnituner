# Translated captions

`omnituner` can add live captions in your language to a foreign-language channel. The channel plays a few seconds behind live, with its own sound and the translated captions, so people who speak either language can watch it together. For example, the French news channel "CA: ICI RDI" keeps its number and gets English captions.

If you want the original to stay live as well, set `"copy": true` on the channel: it then gets a translated copy on the next minor number (for example "CA: ICI RDI (English)" on 706.2 next to 706.1), and the original stays as it is.

`omnituner` does no speech recognition or translation itself. It uses two servers you run or choose, both with OpenAI-style APIs:

- **Speech to text:** a Whisper server (for example [faster-whisper-server / Speaches](https://github.com/speaches-ai/speaches)), called at `/v1/audio/transcriptions`.
- **Translation:** a chat LLM (for example a local model behind [LiteLLM](https://github.com/BerriAI/litellm) or Ollama), called at `/v1/chat/completions`.

## How it works

1. The sound of the feed goes to a small `ffmpeg` that turns it into 16 kHz mono audio.
2. Every 4 to 6 seconds of sound (cut at a quiet moment, so words are not split) goes to the speech server, in the channel's language. It returns the words and when they were said.
3. The LLM translates the words, with the last few lines as context.
4. The feed waits in a buffer for `delay` (15 seconds by default). Each translated line goes into the video as CEA-608 closed captions, at the moment it was said.

While the buffer fills, the channel shows a "Translation Starting" picture, so Plex starts playing at once. If the feed sends nothing for more than 10 seconds (for example during a long reconnect), the picture shows again until the feed is back.

In Plex, turn on the channel's subtitles (closed captions). Some Plex apps show 608 captions themselves; others make Plex burn them into the picture, which needs a Plex transcode.

## Setup

Add a `translate` block to `config.json`:

```json
"translate": {
  "stt_url": "http://WHISPER_HOST:8000",
  "stt_model": "Systran/faster-whisper-small",
  "llm_url": "http://LLM_HOST:4000",
  "llm_model": "your-model-name",
  "to": "en",
  "delay": "15s",
  "channels": [
    {"channel": "CA: ICI RDI", "from": "fr"}
  ]
}
```

| Key | Default | Meaning |
|---|---|---|
| `stt_url` | none (required) | Base URL of the speech-to-text server. |
| `stt_model` | `whisper-1` | Model name sent to it. |
| `llm_url` | none (required) | Base URL of the chat LLM server. |
| `llm_model` | none (required) | Model name sent to it. |
| `to` | `en` | The language of the captions. |
| `delay` | `15s` | How far behind live a translated channel plays, from `8s` to `1m`. It must cover about 6 seconds of sound plus the time both servers need. |
| `channels` | none | Each item: `channel` (the channel name as in the lineup or the status page) and `from` (the language it speaks, a Whisper code such as `fr`, `es`, `it`), and optionally `copy` (`true`: add a translated copy and leave the channel as it is; default `false`: translate the channel itself). |
| `OMNITUNER_STT_KEY`, `OMNITUNER_LLM_KEY` (environment) | none | Bearer keys, if the servers need them. |

Restart `omnituner`. The channel now plays with captions. A copy (`"copy": true`) appears on the same main number with the next free minor number, with the original channel's guide. With `plex.auto_sync` on, Plex gets it by itself; otherwise run `plex-sync`.

The speech and LLM servers are always called directly, never through `proxy`: they are expected on your own network, and the sound of what you watch should not leave it. If you point them at a cloud service, the sound and text go there.

If the channel has captions of its own (many news channels have them in the original language), the translated channel loses them, so they do not mix with the translation. With `"copy": true`, the original channel keeps them.

## Limits

- **H.264 video only.** MPEG-2 (most antenna channels) and HEVC feeds play without captions; the log says `the video is not H.264, so it plays without captions`. `remux` must be on.
- **Each viewer runs its own translation.** Two people on the same translated channel send the sound twice.
- **Speed depends on your servers.** When a server is slow or down, that part has no captions; the video keeps playing and the log says why, at most once a minute. A small Whisper model on a GPU and a fast LLM keep up easily.
- **Captions are plain text.** CEA-608 shows 2 rows of 32 characters. Accents and letters outside basic Latin are simplified ("é" becomes "e"), so captions into languages with other scripts do not work.
- **Whisper can mishear,** mostly names, crosstalk and music. Quiet parts are not sent.

## Reading the logs

| Log line | Meaning |
|---|---|
| `ch 4 (706.1 CA: ICI RDI): session start` | A viewer opened a translated channel (a copy has `-en` after its id). |
| `ch 4-en (translated): new feed, started at a keyframe` | The start picture ended and the delayed feed began. |
| `translation: 14 lines translated, 0 parts failed in the last minute` | Once a minute while a translated channel plays. |
| `translation: speech-to-text failed: server not reachable` | The speech server is down or `stt_url` is wrong. |
| `translation: translation failed: no answer in time` | The LLM took longer than half the delay. |
| `translation: the speech or translation server is too slow; some speech was skipped` | The servers fall behind the live sound. |
