---
title: "Music generation"
weight: 6
description: "Generate music and sound effects with Venice AI, ElevenLabs, Gemini Lyria, and ChatGPT Sound."
kicker: "Media"
---

Generate music, songs, or sound effects from a prompt.

```bash
term-llm music "single bright xylophone ping" --duration 1
```

By default, music clips are:

- Saved to `~/Music/term-llm/` with timestamped filenames
- Generated with Venice `elevenlabs-sound-effects-v2`
- Returned as MP3

The command also reads the prompt from stdin when no positional prompt is supplied:

```bash
echo "cinematic whoosh" | term-llm music -o - > whoosh.mp3
```

### Providers

`term-llm music` supports:

- `venice`: Venice async audio queue for music, songs, sound effects, and Venice-hosted TTS audio models
- `elevenlabs`: ElevenLabs `/v1/music`, `/v1/music/stream`, and `/v1/music/detailed`
- `gemini` or a configured alias of type `gemini`: Gemini Developer API music generation with Lyria
- `chatgpt` or a configured alias of type `chatgpt`: ChatGPT Sound fixed-connector WAV generation

### Music flags

See the [CLI reference](/reference/cli/#term-llm-music) for the full flag list. Key provider options:

| Flag | Description |
|------|-------------|
| `--provider` / `-p` | `venice`, `elevenlabs`, `gemini`, `chatgpt`, or an alias (`provider:model` for model-selecting providers) |
| `--output` / `-o` | Output path, or `-` for stdout |
| `--model` / `--format` | Model override (not used by ChatGPT Sound) and output format |
| `--duration` | Seconds: ChatGPT `0.1`–`180` (0.1s steps, default 10); integers for others |
| `--lyrics` / `--lyrics-file` / `--lyrics-optimizer` | Lyrics input (Venice, Lyria) and Venice auto-lyrics |
| `--voice` / `--language` / `--speed` | Venice voice, `language_code`, and speed multiplier |
| `--streaming` / `--detailed` / `--composition-plan-file` | ElevenLabs streaming, detailed metadata, and plan JSON |
| `--sections-file` | ChatGPT: JSON array of timed section events (`description`, optional `label`, `start`/`end` or `throughout: true`) |
| `--extend` | ChatGPT (direct login only): paired private `.dat` continuation file |
| `--seed` | Seed for variations (ElevenLabs `0`–`2147483647`; ChatGPT `0`–`9007199254740991`; not guaranteed identical) |
| `--force-instrumental` / `--quote` | Instrumental mode; Venice price quote without queueing |
| `--poll-interval` / `--poll-timeout` | Async polling controls (Venice, ChatGPT) |
| `--json` / `--debug` (`-d`) | Machine-readable JSON output and debug diagnostics |

`--provider`, `--model`, `--format`, and `--voice` include shell completion candidates.

### Examples

```bash
term-llm music "single bright xylophone ping" -p venice --model elevenlabs-sound-effects-v2 --duration 1
term-llm music "upbeat chiptune victory sting" -p venice --model mmaudio-v2-text-to-audio --duration 1 --format wav
term-llm music "polished instrumental funk loop" -p elevenlabs --duration 3 --force-instrumental --format mp3_44100_128
term-llm music "80s synth pop song" -p venice --model minimax-music-v25 --lyrics "Verse 1: Neon lights" --duration 60
term-llm music "quote a one second sound effect" -p venice --model elevenlabs-sound-effects-v2 --duration 1 --quote
```

### Venice music models

term-llm includes the Venice music/audio model catalog:

| Model | Default format | Duration support | Notes |
|-------|----------------|------------------|-------|
| `ace-step-15` | `flac` | 60–210 seconds | Song generation with optional lyrics |
| `elevenlabs-music` | `mp3` | 3–600 seconds | High-quality instrumental music; supports `--force-instrumental` |
| `minimax-music-v2` | `mp3` | Provider default | Requires lyrics |
| `minimax-music-v25` | `mp3` | Provider default | Lyrics optional; supports lyric optimizer and instrumental mode |
| `minimax-music-v26` | `mp3` | Provider default | Lyrics optional; supports instrumental mode |
| `stable-audio-25` | `wav` | 5–190 seconds | Sound effects, ambient textures, short clips |
| `elevenlabs-sound-effects-v2` | `mp3` | 1–22 seconds | Default; good for one-second smoke clips |
| `mmaudio-v2-text-to-audio` | `wav` | 1–30 seconds | Text-to-audio / sound effects |
| `elevenlabs-tts-v3` | `mp3` | Character-priced | Venice-hosted ElevenLabs TTS v3 with voices |
| `elevenlabs-tts-multilingual-v2` | `mp3` | Character-priced | Venice-hosted ElevenLabs multilingual TTS |

Venice options are model-specific. If a model does not support a supplied field, Venice returns the API error directly.

### ElevenLabs music model

ElevenLabs currently documents one music model for the compose endpoints:

| Model | Notes |
|-------|-------|
| `music_v1` | Prompt or composition-plan driven music generation |

ElevenLabs prompt-mode duration is `3` to `600` seconds. So a literal one-second test is not accepted by the direct ElevenLabs music API; use `--duration 3` there. Venice has one-second-capable sound-effect models.

ElevenLabs output formats:

`alaw_8000`, `mp3_22050_32`, `mp3_24000_48`, `mp3_44100_32`, `mp3_44100_64`, `mp3_44100_96`, `mp3_44100_128`, `mp3_44100_192`, `opus_48000_32`, `opus_48000_64`, `opus_48000_96`, `opus_48000_128`, `opus_48000_192`, `pcm_8000`, `pcm_16000`, `pcm_22050`, `pcm_24000`, `pcm_32000`, `pcm_44100`, `pcm_48000`, `ulaw_8000`, `wav_8000`, `wav_16000`, `wav_22050`, `wav_24000`, `wav_32000`, `wav_44100`, `wav_48000`.

### Gemini Lyria models

| Model | Duration | Output |
|-------|----------|--------|
| `lyria-3-clip-preview` (default) | 30 seconds | MP3 |
| `lyria-3.5` | Full song; approximate duration via prompt or `--duration` | MP3 or WAV |
| `lyria-3-pro-preview` | Full song (older preview) | MP3 |

```bash
term-llm music "A bright acoustic riff" -p gemini:lyria-3-clip-preview --force-instrumental
term-llm music "A dreamy pop song with piano and strings" -p gemini-paid:lyria-3.5 --duration 90
```

Lyria makes one song per request without `--streaming`, Lyria RealTime WebSocket, or Vertex `lyria-002`. Returned text appears in `metadata.text` with `--json`; format mismatches fail without writing a file.

### ChatGPT Sound

```bash
term-llm music "warm lo-fi rhodes loop" -p chatgpt --duration 8.5 --seed 42
term-llm music "rain building to thunder" -p chatgpt --duration 12 --sections-file sections.json -o storm.wav
term-llm music "continue and resolve softly" -p chatgpt --duration 8 --extend storm.dat -o storm-part2.wav
```

Sound uses your ChatGPT subscription, not an API key. It returns WAV and doesn't take `--model`. The default poll interval is 4 seconds.

For the storm example, save this as `sections.json`. Times are seconds from the start of the new clip. Order timed sections without overlaps.

```json
[
  {"throughout": true, "description": "Rain on a tin roof"},
  {"start": 4.25, "end": 9, "description": "A clap of thunder rolls away"}
]
```

File output saves any matching continuation as `<base>.dat` (`0600`, no overwrite). `-o -` streams only WAV bytes. `--extend` requires direct ChatGPT login and the original account's `.dat`, not a WAV. The input and new clip together must fit 180 seconds.

The standard `chatgpt-backend` route includes Sound by default, including after a proxy upgrade with existing grants. If you use a custom allowlist, add `POST /ps/mcp` explicitly. To disable Sound while keeping usage and dictation, allow only `GET /wham/usage` and `POST /transcribe`. Only generation and result polling are supported. Clients download signed assets directly over HTTPS without OAuth.

### JSON output

`--json` prints a single structured object to stdout after saving the file.

```json
{
  "provider": "venice",
  "prompt": "single bright xylophone ping",
  "model": "elevenlabs-sound-effects-v2",
  "format": "mp3",
  "output": {
    "path": "/home/me/Music/term-llm/20260503-120000-single_bright_xylophone_ping.mp3",
    "mime_type": "audio/mpeg",
    "bytes": 17180
  }
}
```

### Credentials and config

- **Venice**: `VENICE_API_KEY`, `music.venice.api_key`, `audio.venice.api_key`, or `image.venice.api_key`.
- **ElevenLabs**: `ELEVENLABS_API_KEY`, `XI_API_KEY`, `music.elevenlabs.api_key`, `audio.elevenlabs.api_key`, or `providers.elevenlabs`.
- **Gemini**: `providers.gemini.api_key` or `GEMINI_API_KEY` (paid project required). Custom `base_url` and aliases require an explicit key (or bound proxy token) and never fall back to `GEMINI_API_KEY`.
- **ChatGPT**: existing `term-llm auth login chatgpt` session, or a delegated `chatgpt-backend` proxy grant with Sound enabled.

```yaml
providers:
  gemini-paid:
    type: gemini
    api_key: $GEMINI_PAID_API_KEY
```

Venice and ElevenLabs settings:

```yaml
music:
  provider: venice
  output_dir: ~/Music/term-llm
  venice:
    api_key: $VENICE_API_KEY
    model: elevenlabs-sound-effects-v2
    format: mp3
  elevenlabs:
    api_key: $ELEVENLABS_API_KEY
    model: music_v1
    format: mp3_44100_128
```
