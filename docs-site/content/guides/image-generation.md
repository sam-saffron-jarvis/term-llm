---
title: "Image generation"
weight: 3
description: "Generate, edit and process images through configured providers."
kicker: "Media"
source_readme_heading: "Image Generation"
next:
  label: Text embeddings
  url: /guides/text-embeddings/
---

```sh
term-llm image "waving robot, seamless loop" -p chatgpt --gif --frame-count 4 --frame-duration-ms 200
term-llm image "add a hat" -i photo.png
term-llm image "add sparkles" -i clipboard
term-llm image "robot cat" -o - | term-llm video "animate it" -i -
```

Images save under `~/Pictures/term-llm/` or `-o PATH`; `-o -` writes stdout. Interactive runs display and copy unless disabled (`--no-display`, `--no-clipboard`, `--no-save`, `--no-spinner`). Requests default to **one hour** after setup, including Flux polling. `--timeout` and caller deadlines apply; connection and proxy limits differ. Cancellation cannot undo charges. Use `image_generate` directly or via `spawn_script`, not synchronous `code_mode`.

### Animated GIFs

`--gif` or `"gif": {}` in `image_generate` requests 9 frames at 200 ms each. Native routes: ChatGPT (2–16 frames), OpenAI `gpt-image-2.6-flare` and `gpt-image-2.6-sunburst` (2–64). Use `"gif": {"frame_count": 4, "frame_duration_ms": 200}` (20–2000 ms). Describe the loop; omit size, aspect ratio and inputs. Save as `.gif`. The CLI preserves GIFs on the macOS clipboard and animates in compatible Kitty and iTerm2 terminals. Other terminals may show static previews.

### Providers and portable options

Choose `--provider NAME[:MODEL]` or `image.provider` (default Gemini). Environment variables back up `image.<provider>.api_key`:

| Provider | Environment | Editing |
|---|---|---|
| Gemini | `GEMINI_API_KEY` | Multiple inputs |
| OpenAI | `OPENAI_API_KEY` | Supported |
| ChatGPT | OAuth (`term-llm auth login chatgpt`) | One input |
| xAI | `XAI_API_KEY` | Unsupported |
| Venice | `VENICE_API_KEY` | Up to three inputs, model-dependent |
| Flux | `BFL_API_KEY` | Supported |
| OpenRouter | `OPENROUTER_API_KEY` | Multiple inputs |

`--size 1K|2K|4K`, `--aspect-ratio 16:9`, `--quality` and `--background` depend on provider. OpenAI/ChatGPT support quality and background. Venice forwards `low|medium|high`, omits `auto`, rejects `xhigh|max`. ChatGPT defaults legacy settings to GPT Image 2.5 Flare; request Sunburst with `-p chatgpt:gpt-image-2.5-sunburst`.

### Venice CLI capabilities

```sh
term-llm image "poster" -p venice --width 768 --height 1024 --steps 20 --cfg-scale 7 --negative-prompt blur --safe-mode
term-llm image "edit" -p venice -i https://example.org/image.png --edit-model EDITOR --size native
term-llm image "combine" -p venice -i local.png -i https://example.org/ref.png
term-llm image -p venice -i photo.png --operation upscale --scale 2 --enhance --enhance-prompt detail --enhance-creativity 0.3 --replication 0.5
term-llm image -p venice -i photo.png --operation background-remove
term-llm models --provider venice --type image --json
term-llm models --provider venice --type inpaint --json
```

Generation controls are typed and generation-only. Width/height must be paired and positive; pixel dimensions conflict with size/aspect ratio and suppress inherited resolution. Steps must be positive; numeric controls finite. New Venice controls, remote inputs and editor overrides error on unsupported providers rather than being ignored.

Editor precedence is `--edit-model` > `image.venice.edit_model` > the existing generation-model-derived editor (`-edit` suffix). `provider:model` still selects the generation model; use the explicit editor flag to override configured editing selection.

Processing requires exactly one **local file**, no prompt and no stdin/clipboard; it uses input-derived output names. Upscale-only options cannot accompany generation or background removal; processing rejects sizing/quality/background/editor flags. Background removal is not `--background transparent`.

HTTP(S) references pass through to Venice without local fetching. URLs reject credentials, fragments, whitespace and missing hosts. Single URL edits use JSON; mixed edits preserve raw base64 for local images, unlike video's data URLs. The `image_generate` tool remains local-only with its existing approvals; these new controls are CLI-only.

Typed listings use `image.venice.api_key` then `VENICE_API_KEY`, and `image.venice.base_url` then `providers.venice.base_url` then public default. Untyped listings use inference credentials. Only explicit listings refresh that root/type’s cache. Calls and completion never discover implicitly. Stale/missing constraints cannot block requests or override configured/default sizes. Venice’s CLI-only `--size native` omits resolution for generation and editing.

Venice rejects media/catalog redirects. Limits: 8 MiB catalog/errors, 64 MiB raw/decoded images, base64 equivalent plus 1 MiB metadata for JSON. Tested with offline fixtures.

### OpenAI-compatible servers

A named `providers` entry with `type: openai_compatible`, `base_url` (including `/v1` when required) and `model` can serve images through `--provider NAME`. Built-in names retain their native configuration. The adapter posts `/images/generations` with `model`, `prompt`, `n: 1`, `response_format: b64_json`; responses contain `data[].b64_json` or `url`. Size is sent only when requested; editing is unsupported. Optional keys use normal credential resolution; unrelated `OPENAI_API_KEY` is never forwarded. Use `base_url`, not chat-only `url`; term-llm bundles no server or model weights.
