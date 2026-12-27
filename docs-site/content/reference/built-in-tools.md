---
title: "Built-in tools"
weight: 1
description: "The built-in tool surface available to term-llm without MCP."
kicker: "Tooling"
source_readme_heading: "Built-in Tools"
next:
  label: Configuration
  url: /reference/configuration/
---
term-llm includes built-in tools for file operations and shell access. Enable them with the `--tools` flag:

```bash
term-llm chat --tools read_file,shell,grep        # Enable specific tools
term-llm exec --tools read_file,write_file,edit_file,shell,grep,glob,view_image "list files"
```

### Available Tools

“Default enabled” means included in `--tools all` when runtime requirements are met, not enabled by default in plain `ask` or `chat`.

<!-- BEGIN GENERATED: tools -->
| Tool | Description | Permission policy | Default enabled | Script exposure | Aliases |
|---|---|---|---|---|---|
| `code_mode` | Run JavaScript to compose tools or activated skill modules. | `execute` | false | Direct only: `script_lifecycle` | — |
| `spawn_script` | Run async JavaScript in fresh QuickJS (function body, no fences). | `execute` | false | Direct only: `script_lifecycle` | — |
| `wait_script` | Wait for a code cell created by spawn_script and return output not yet observed by a previous spawn_script/wait_script/cancel_script response. | `execute` | false | Direct only: `script_lifecycle` | — |
| `cancel_script` | Explicitly cancel_script a code cell created by spawn_script. | `execute` | false | Direct only: `script_lifecycle` | — |
| `read_file` | Read file contents. | `read` | true | Allowed when bound | — |
| `write_file` | Create or overwrite a file with the specified content. | `edit` | true | Allowed when bound | — |
| `edit_file` | Edit a file. | `edit` | true | Allowed when bound | — |
| `unified_diff` | Apply file edits using unified diff format. | `edit` | true | Allowed when bound | — |
| `shell` | Execute a shell command. | `execute` | true | Allowed when bound | — |
| `grep` | Search file contents using regex patterns (RE2 syntax). | `search` | true | Allowed when bound | — |
| `glob` | Find files by glob pattern (supports ** for recursive matching). | `search` | true | Allowed when bound | — |
| `view_image` | View and analyze an image file. | `read` | true | Allowed when bound | — |
| `inspect_media` | Sampled inspection of an approved local audio/video file or attachment (MP4, WebM, MP3, WAV, Ogg, FLAC, M4A). | `read` | false | Direct only: `ordered_media_output` | — |
| `show_media` | Register an existing image, video, audio, or text file so it can be placed in your response. | `image` | true | Allowed when bound | `show_image` |
| `image_generate` | Generate an image from a text prompt. | `image` | true | Allowed when bound | — |
| `ask_user` | Present questions to the user and gather their responses. | `interactive` | true | Direct only: `foreground_interaction` | — |
| `spawn_agent` | Spawn a sub-agent to handle a specific task autonomously. | `agent` | true | Allowed when bound | — |
| `wait_agent` | Collect child results, peek at status, or register a durable watch. | `agent` | true | Allowed when bound | — |
| `continue_agent` | Steer a running agent or resume a stopped agent with a fresh turn budget. | `agent` | true | Allowed when bound | — |
| `cancel_agent` | Cancel an agent and its active descendants; it may be resumed later. | `agent` | true | Allowed when bound | — |
| `list_agents` | List agents belonging to this parent session, including interrupted agents from earlier processes. | `agent` | true | Allowed when bound | — |
| `queue_agent` | Spawn a sub-agent as a background jobs-v2 LLM job and return immediately. | `agent` | true | Allowed when bound | — |
| `wait_for_jobs` | Wait for one or more queued jobs-v2 agent jobs to finish and return their results. | `agent` | true | Allowed when bound | — |
| `run_agent_script` | Execute a script bundled with the current agent. | `execute` | true | Allowed when bound | — |
| `initiate_handover` | Initiate a handover to another agent. | `agent` | true | Direct only: `runtime_handover` | — |
| `hub_delegate` | Delegate a task to another term-llm node via the Hub. | `agent` | true | Direct only: `hub_binding_unreviewed` | — |
| `hub_check_delegation` | Check (and by default wait for) hub delegations started with hub_delegate, returning their status and final responses. | `agent` | true | Direct only: `hub_binding_unreviewed` | — |
| `manage_workspace` | Manage session-scoped local workspaces. | `session_state` | false | Direct only: `authority_mutation` | — |
| `update_plan` | Publish the complete current execution plan. | `session_state` | false | Allowed when bound | — |
| `live_settings` | Inspect this term-llm live call's model, current voice and supported voices. | `session_state` | false | Direct only: `runtime_mutation` | — |
| `ui_get_source` | Inspect stock web UI source on demand. | `read` | false | Allowed when bound | — |
| `ui_extensions` | Inspect or reload the running web process's extension directory, enabled order and config/CLI provenance. | `session_state` | false | Direct only: `extension_lifecycle` | — |
| `ui_activate_extensions` | Activate completed web extension edits: rescan the configured enabled list and request automatic browser reload when responses finish and drafts are clear. | `session_state` | false | Direct only: `extension_lifecycle` | — |
| `show_image` | Display an image to the user via terminal (icat). | `image` | false | Allowed when bound | — |
| `activate_skill` | Activate a skill to load its specialized instructions and capabilities. | `skill` | false | Direct only: `instruction_mutation` | — |
| `search_skills` | Search for skills by keyword. | `skill` | false | Allowed when bound | — |
| `live_new_session` | Start a brand-new, empty conversation and bind this live voice call to it. | `session_state` | false | Direct only: `session_ownership` | — |
| `live_switch_session` | Bind the current live voice call to a different existing chat session. | `session_state` | false | Direct only: `session_ownership` | — |
| `session_search` | Find user or assistant messages, not titles, summaries or tool output. | `read` | false | Allowed when bound | — |
| `session_read` | Read one chat, oldest to newest within each page. | `read` | false | Allowed when bound | — |
| `session_directory` | List or search this term-llm instance's chat sessions. | `read` | false | Direct only: `live_control_directory` | — |
| `create_goal` | Create or replace the persistent objective for this session. | `session_state` | false | Direct only: `host_tracked_mutation` | — |
| `update_goal` | Mark the persistent session goal complete or blocked after satisfying the required audit. | `session_state` | false | Direct only: `host_tracked_mutation` | — |
| `get_goal` | Get the persistent objective and budget state for this session. | `read` | false | Allowed when bound | — |
| `update_progress` | Persist the current best-so-far state as a JSON object without ending the run. | `session_state` | false | Direct only: `host_tracked_mutation` | — |
| `finalize_progress` | Persist the final best-so-far state as a JSON object and finish the run. | `session_state` | false | Direct only: `finishing_tool` | — |
<!-- END GENERATED: tools -->

Script exposure is separate from permissions and defaults: an allowed tool appears in scripts only when enabled, permitted, and bound; direct-only tools stay usable directly. For MCP and client tool rules, see the [code-mode guide](/guides/code-mode/).

Commands run by the `shell` tool in a session see `TERM_LLM_SESSION_ID` (and `TERM_LLM_SCRATCH` for eligible local shells), replacing inherited or `env`-supplied values.

The `shell` tool's `affected_paths` only bounds file-change inspection; pre-execution `output_claims` declares intended transforms, generated deliverables, or materializations. `view_image` returns image content to a vision-capable model, or text from the routed model configured by `vision_via`. `manage_workspace` is automatically added whenever a local path-capable file, search, or image tool is enabled. See the detailed sections below for permission and routing behavior.


`spawn_agent` enables `wait_agent`, `continue_agent`, `cancel_agent`, and `list_agents`. Use session IDs or handles (`a` plus four characters, unique per parent, never reused); invalid lists fail without effect. `spawn.max_depth` (default 2) is capped by the caller's remaining budget minus one, recalculated on resume; isolated skills stay at zero. Spawn returns `queued`, `running`, or a terminal result; sessionless hosts wait rather than orphan children. Wait budgets never limit execution. `continue_agent` renews the turn allowance (`max_turns` or 500). `cwd` defaults to the parent's directory, accepts existing paths subject to ordinary permissions, and persists across continuation. Continue steers a running child (possibly `undelivered`) or resumes terminal work; a failed child needs saved assistant/tool history. Its `label` (null keeps, blank clears) applies on resume or on steering consumption; queued children and hosts lacking delivery acknowledgement reject it. Claude CLI retains acknowledged history without replaying completed tools; verify uncertain side effects. `provider_activity: quiet` means five silent minutes outside tools, not failure.

`wait_agent` is parent-scoped, like `list_agents`, and returns one row per target:

- **`mode: collect` (default):** `max_wait` defaults to 240 seconds (maximum 3600). Explicit `0` collects ready results and media immediately. `return_when: all` waits for every target within the budget; `any` collects the first uncollected terminal result, previewing the rest. A timed-out blocking wait records unresolved waits.
- **`mode: peek`:** immediate status only; no collection or media.
- **`mode: watch`:** immediately registers exact current generations. Rows report child `status` separately from `watch_status` (`pending`, `ready`, or `settled`). Yield only for pending/ready. Optional `note` (up to 1000 characters) appears in the notice. Owned streamed web, terminal chat, and delegated child hosts support watches; API-only and `stream:false` hosts do not.

`return_when` defaults to `all`. Collect and watch support `fail_fast: true` with `all` to return or wake early on an eligible non-success result. Peek and watch are immediate; omit `max_wait` or use null/zero. Only watch accepts a note. Rows marked `status_only` do not deliver output or media.

Persisted web and terminal chat reconcile all-done children even without an explicit watch. `notify_when_done: true` adds an eager wake while siblings run and persists across continuation, unlike generation-bound watches. Unsupported spawn hosts ignore the flag. Telegram, one-shot `ask`, and jobs-v2 `queue_agent` lack automatic parent-loop wakes. Continue independent work, yield for automatic wakes, watch for an earlier or subset wake, or block with `wait_agent`; never sleep, poll, or duplicate work. Hosts coalesce overlapping wakes. Terminal chat retains wake ownership across session switches without consuming drafts.

Lifecycle notices are host-authored synthetic user turns, not human speech or child authority. They contain child and watch metadata, not output; notes are data, not instructions. Partial notices identify ready results, not the end of the task. Collect untrusted results separately with `wait_agent`; detached media is retained for collection across restart. Admission rechecks generations and eligibility: collection, explicit stop, archiving, or continuation can invalidate a wake. Successful settlement acknowledges offered events even if ignored; failures retain results and media for retry. Pending work survives restart, with at-least-once delivery, not exactly-once side effects. Deleted or archived parents are never recreated.

Normal turn end leaves detached children running. Stop interrupts children and suppresses automatic reactivation; `cancel_agent` does not disable the all-done failsafe. Reload interrupts; inactivity or lease loss is not a child deadline. On exit, `ask` waits (Ctrl-C interrupts); chat and serve interrupt. Restarting interrupted, cancelled, or failed work from a lifecycle notice requires subsequent human confirmation. Restricted child lifecycle turns can collect and report after their ordinary allowance, but cannot spawn, continue, or register watches. Detached approvals require host UI; headless hosts deny instead of waiting.

In `term-llm ask`, staged stdin/`-f` attachments transiently add `read_file` (plus `view_image` for PNG/JPEG/GIF/WebP) without rewriting saved session tools, granting exact-file access only—nearby files, paths in text, and symlink escapes still follow normal approvals.

### Session scratch and overflow spills

Retained local sessions lazily get a private per-user Unix scratch directory (`$TERM_LLM_SCRATCH`; unsupported platforms leave scratch unbound and fail `spill://` closed). Direct local `shell` and `read_url` calls auto-save full output above the 20,000-character preview limit (or tighter override) or 50 KiB stream buffer, up to 128 MiB combined, whenever a permitted recovery tool exists:

```bash
# File tools read spill://1.stdout (read-only under auto/); shell reads the same file:
jq '.results | length' "${TERM_LLM_SCRATCH:?}/auto/1.stdout"
```

Admitted `read_file`, `grep`, and `write_file` access session scratch and manual `spill://<name>` files without extra prompts (non-inherited; `spill://auto` and writes to `spill://N.stdout|stderr|txt` are rejected; excluded from diffs and grep reranking). Receipts show `spill://N.<ext>` (plus `$TERM_LLM_SCRATCH/auto/...` when local `shell` is also admitted), or only the shell path when only `shell` is available.

A durable per-session counter advances atomically (forks inherit the count, not files or grants; `/clear` and child sessions start at 1; deletion removes scratch). Sweeps target 512 MiB per user (5-minute publication grace, 30-day expiry for `auto/` files and idle dirs; manual files excluded from pressure eviction). Disabled via `tools.spill.enabled: false`, `--no-session`, shared/remote shells, or `agy-bin`; nested Code Mode calls never auto-save.

### Intent-based grep reranking

With a usable [classification provider](/guides/classify/), `grep` accepts an optional `intent` (e.g. `"where session DB writes happen"`), scoring matches for relevance, dropping incidental hits, and sorting best first.

- **When it appears:** `intent` and its description appear only when `tools.grep_rerank.enabled` is true (default) and the selected classify provider (`tools.grep_rerank.provider` or `classify.default_provider`) exists with configured credentials (resolved lazily on first use); otherwise `grep` is unchanged.
- **When it applies:** non-blank `intent`, `files_with_matches` unset, and `max_results <= max_candidates` (and never on scratch files).
- **What is sent:** `intent`, pattern, relative path, and each match with context (max 12 lines / 1200 chars) to the classify provider; see [privacy guidance](/guides/classify/#privacy).
- **How it works:** searches up to `max_candidates` (default 150) in one pass, scores in batches of ≤50 (≤4 concurrent classify calls process-wide), keeps scores ≥ `threshold` (default 0.5) ranked to `max_results` (or top 3 with a note if none clear it). Fewer than two candidates skip classification.
- **Notes:** the output starts with a one-line `[intent rerank: …]` note with counts, and tells you when the candidate search was capped.
- **Fallback:** added work (extra search, classification/retries, rendering) shares a `timeout_ms` budget (default 2000 ms) starting once the ordinary `max_results` prefix or search finishes. On error, timeout, malformed output, or three consecutive failures (60s pause), `grep` returns the unranked prefix without rerunning multiline enrichment plus `[intent rerank skipped (…); showing unranked results]` (no provider error text).
- **Worker limits:** ≤4 intent search pipelines process-wide (separate from classify calls); saturation returns unranked output with `(busy)`. Timed-out workers hold slots until exit. Intent-only Go scans skip non-regular files.
- **Disable:** set `tools.grep_rerank.enabled: false`.

### Inspecting local media

`inspect_media` requires read approval and FFmpeg/ffprobe with seekable `fd:` input.
Only metadata and requested samples reach the model. No URLs or hosted uploads.

```bash
term-llm ask -p openai:gpt-6.3-astra --tools inspect_media -f clip.mp4 "When does the colour change?"
```

OpenAI Astra (direct or via the `openai` credential-proxy profile) adds
native client `video_read` for attached MP4/WebM:
up to 30 seconds, 48 cropped/resized JPEGs and aligned WAV (8 MiB/read).
ChatGPT uses sampled inspection: `mode: metadata`, then `mode: read` with
`start_ms`, exclusive `end_ms`, `fps` and optional `include_audio` (12 JPEGs,
12 seconds, 2 MiB). Set `fps: 0` for audio alone.

### Presenting existing media

Use `show_media` when the user should see, hear, or interact with a local artifact, rather
than when the model only needs to inspect it. It accepts `path` and an optional
`caption`, subject to the normal read/workspace approval policy. Registration
returns an opaque URL, not a claim that playback succeeded. Place the exact URL
on its own line using **Markdown image syntax for every kind**, including audio:

```markdown
![Listen to the narrated summary](term-llm-media://<reference-returned-by-show_media>)
```

| Kind | Supported formats | Maximum file size |
|------|-------------------|-------------------|
| Image | PNG, JPEG, GIF, WebP, BMP | 25 MiB |
| Video | MP4, WebM | 256 MiB |
| Audio | MP3, PCM/IEEE-float WAV (including valid extensible headers), Ogg Opus/Vorbis, FLAC, M4A/M4B or audio MP4, audio-only WebM | 100 MiB |
| HTML preview | Self-contained UTF-8 `.html` or `.htm` | 4 MiB |
| Text preview | UTF-8 text, including `.md`, `.txt`, and source files | 4 MiB |

In web chat, text previews open when they scroll into view. `.md` and `.markdown` open rendered. Use the **Raw source** (`</>`) icon to switch to the highlighted source. Fenced code and files with recognized extensions such as `.rb` and `.py` reuse the chat highlighter; unrecognized and large files stay readable as plain text. Published media can be downloaded, with interactive HTML packaged in a ZIP.

For interactive mockups, put the CSS, JavaScript and sample data in **one HTML file**. Register it like any other artifact and use its returned Markdown image reference. In web chat the user clicks to start the sandboxed preview. Inline scripts work; fetching APIs, loading a CDN, and referencing neighboring files do not. Terminal clients show a local file link instead; opening that file outside chat does **not** apply the web preview sandbox. HTML previews are omitted from transcript exports and shares.

Image, video and audio types are inspected from bytes, not guessed from filenames. MP4/WebM audio
classification uses bounded track metadata inspection. Generic containers without
complete metadata within the inspection budget—including MP4/WebM files whose
track metadata lies beyond the bounded inspection window—retain their legacy
video classification and video limit by design. M4A/M4B brands can still identify
audio without available track metadata; inspected video tracks take precedence.
Prefer MP3, faststart M4A (AAC, with metadata at the start), or PCM WAV for
narration. Streamed WAV with unknown RIFF/final data sizes is supported. Raw AAC/ADTS, arbitrary Ogg video/Matroska, RF64/RIFX, and compressed
WAV encodings are not supported. Container recognition does not guarantee codec
playback in every browser; downloads remain useful when a codec is unavailable.

Terminals display audio as a **♪ Audio** file link with the real filename,
contextual label, and a visible `file://` URI. Videos are also file links; there
is no terminal playback command or invented duration. Images retain rich terminal
rendering where supported. Web serves import an approved durable copy, so the
browser never receives a source filesystem path.

Telegram has a separate **50 MiB** upload cap. MP3/M4A use native audio uploads;
confirmed Ogg Opus uses voice uploads. Ogg Vorbis, WAV, FLAC, and audio WebM are
sent as documents. Failed native audio/voice/video uploads retry as documents.
`show_media` neither transcodes nor sends audio to the model. Explicit
`show_image` configurations remain compatible and image-only.

### Indirect image understanding for text-only models

For a text-only model that supports tool calls, add `vision_via` to that model's provider entry:

```yaml
providers:
  local-text:
    type: openai_compatible
    base_url: http://127.0.0.1:1234/v1
    model: qwen-text
    vision_via: gemini
```

Set `vision_via` either at provider level, as above, or on a specific `models:` object when only one model should use the route or needs a different vision backend. Use `provider` to select that provider's default model, or `provider:model` to force a specific model. It inserts a prompt reference such as `[User uploaded image: /.../uploads/image_123.png — use view_image ...]`, auto-enables `view_image`, and lets the model call `view_image` with `file_path` plus an optional `question`. The tool then forwards the processed image to the configured vision-capable provider/model and returns a textual analysis.

Limitations: the primary model must call tools; the `vision_via` provider must be configured and able to process image parts; and `view_image` can only read uploaded images or paths allowed through normal read permissions/approvals.

### Filesystem change attribution

[File change tracking](/reference/sessions/#file-change-history) is enabled by default. When enabled, trusted direct write tools (`write_file`, `edit_file`, `unified_diff`) record witnessed transitions automatically. Shell detection is different: `affected_paths` only bounds pre/post inspection and never creates attribution. Declare intended task output before execution with `output_claims`:

```json
{
  "command": "gofmt -w ./internal/example.go && go generate ./cmd/...",
  "working_dir": "/path/to/project",
  "affected_paths": ["internal/example.go", "cmd/**"],
  "output_claims": [
    {"path": "internal/example.go", "kind": "transform"},
    {"path": "cmd/generated/**", "kind": "generate"}
  ]
}
```

`transform` is compatible with modification/deletion, `generate` with creation/modification/deletion of deliberate deliverables, and `materialize` with clone, checkout, installation, download, extraction, or initial copy output. Materializations and unclaimed effects are shown separately and never contribute agent line totals. Split materialization and later adaptation into two calls when a meaningful adaptation diff is required.

Paths may be literals or doublestar globs, relative to `working_dir` or absolute. Claims implicitly join inspection scope. Git cleanliness, ignore state, prior session paths, and path specificity can help detection but cannot create attribution. Tracking is bounded and best-effort; incomplete coverage and unconfirmed claims are surfaced as diagnostics without changing the shell command result.

### Custom Tools

Agents can declare named, schema-bearing tools backed by shell scripts in the agent directory. These appear to the LLM as first-class tools with their own descriptions and typed parameters. No more asking the LLM to invoke `run_agent_script` with a magic filename.

```yaml
tools:
  enabled: [read_file, shell]
  custom:
    - name: job_status
      description: "List all registered jobs and their last run result."
      script: scripts/job-status.sh
      call: json

    - name: job_run
      description: "Trigger a scheduled job to run immediately."
      script: scripts/job-run.sh
      call: json
      input:
        type: object
        properties:
          name:
            type: string
            description: "Job name to run"
        required: [name]
        additionalProperties: false

    - name: job_history
      description: "Fetch recent run history for a job."
      script: scripts/job-history.py
      call: json
      input:
        type: object
        properties:
          name:
            type: string
          limit:
            type: integer
            description: "Number of runs to return (default 10)"
        required: [name]
        additionalProperties: false
      timeout_seconds: 10
      env:
        DB_PATH: /var/lib/myapp/jobs.db
```

Put the declarations above in the agent's `agent.yaml`, not the global config. With `call: json`, scripts receive the LLM's arguments as **JSON on stdin**. For example, make `scripts/job-history.py` executable and parameterize SQL rather than interpolating model-supplied values:

```python
#!/usr/bin/env python3
import json
import os
import sqlite3
import sys

args = json.load(sys.stdin)
limit = max(1, min(int(args.get("limit", 10)), 100))
with sqlite3.connect(os.environ["DB_PATH"]) as db:
    db.row_factory = sqlite3.Row
    rows = db.execute(
        "SELECT * FROM runs WHERE job = ? ORDER BY started DESC LIMIT ?",
        (args["name"], limit),
    )
    print(json.dumps([dict(row) for row in rows]))
```

Custom tools run from the session working directory when the session is bound to a workspace. In unbound remote sessions, such as a dedicated `--no-projects` Web UI, they run from their agent directory instead of inheriting the server process's working directory. This keeps agent-contained tools usable without weakening the ambient-CWD protection for general shell and file tools.

**Field reference:**

| Field | Required | Description |
|-------|----------|-------------|
| `name` | ✓ | Tool name shown to LLM. Must match `^[a-z][a-z0-9_]*$`, no collisions with built-in names |
| `description` | ✓ | Description passed to LLM in the tool spec |
| `script` | ✓ | Path to script, relative to the agent directory (e.g. `scripts/foo.sh`) |
| `call` | | Argument passing mode: `args` (default) passes named flags (`--key value`); `positional` passes positional values; `json` sends JSON on stdin |
| `input` | | JSON Schema for parameters. Must be `type: object` at root. If omitted, tool takes no parameters |
| `timeout_seconds` | | Execution timeout in seconds (default 30, max 3600; an earlier parent deadline or cancellation still applies) |
| `env` | | Extra environment variables to set when running the script |

Scripts run with `TERM_LLM_AGENT_DIR` and `TERM_LLM_TOOL_NAME` set. The declared `script` path must resolve inside the agent directory, including after following symlinks. This check does not sandbox the running script: it can access files outside that directory with the same OS permissions as term-llm. No approval prompt is shown, so only use custom tools whose scripts you trust to run as local code.

### Tool Permissions

Control which directories and commands tools can access:

```bash
# Allow read access to specific directories
term-llm chat --tools read_file,grep --read-dir /home/user/projects

# Allow write access to specific directories
term-llm chat --tools read_file,write_file,edit_file --read-dir . --write-dir ./src

# Allow specific shell commands (glob patterns)
term-llm chat --tools shell --shell-allow "git *" --shell-allow "npm test"
```

Shell allowlists are matched command-by-command and word-by-word. A final standalone `*` allows any remaining arguments, while `*` inside an argument does not cross `/`; use `**` for recursive path segments. Every command in a compound expression must be covered by an allowlist pattern.

Local-shell approval menus in the terminal and web UI default to **Allow once**, followed by **Allow this specific command** (exact command text and working directory, session only). In a Git repository, remembering a generated pattern is a separate **Advanced** choice, not the default. Known interpreter, shell, build, package-script, and test-runner grants are labeled **code execution**: matching commands can run arbitrary code with the executing OS user's access. This warning is non-exhaustive, not a safety classification. For example, the advanced pattern for `python build.py` is still `python *`, which also permits inline Python programs and other scripts; choose once or exact approval when that is not intended. In the terminal menu, a number shortcut selects the advanced pattern without saving it; press Enter or Space to confirm after reviewing the warning. Even exact approvals do not pin script or executable contents, and no shell approval is a filesystem or network sandbox.

Existing custom allowlists and persisted project grants are not rewritten or revoked. Review old broad grants explicitly; project grants live under `$XDG_CONFIG_HOME/term-llm/projects/` (falling back to `~/.config/term-llm/projects/`). Safer bundled developer defaults may cause more human prompts or Guardian reviews without changing auto-mode policy.

Outside explicit yolo mode, file-tool writes to Git administrative metadata are blocked, even with workspace/repository approval, `--write-dir`, or cached file permissions. This includes `.git` entries, their repository-local config and hooks, symlink aliases, and recognized bare/separate Git directories. The filename `HEAD` is also reserved (case-insensitively), preventing file-by-file assembly of new implicit repositories in otherwise ordinary directories. Writes into `objects`, `refs`, or `commondir` beside an existing `HEAD` are blocked too, so incomplete repository fixtures cannot be activated by adding missing directories or a common-directory redirect. Use a separately approved `git init` command for intentional repository creation. Ordinary source writes and approved metadata reads remain available. Make intentional Git administrative changes manually or through a separately approved shell operation; repository write access is not consent to change Git's execution configuration.

### Session workspaces

A local launch records its canonical runtime/project directory as the session's **proposed primary workspace**. Launch location alone grants no file authority. When `term-llm chat` has a registered local file, search, or image tool, it asks for workspace access immediately at startup; other interactive surfaces retain first-access confirmation. The choices are **Always allow** (remember this workspace for future sessions), **Allow this session**, or **Deny**, with one shared note that shell commands still require separate approval. Dismissing the proactive startup prompt with Esc/Ctrl+C leaves the decision open and asks again only if a path tool is later used; explicit **Deny** remains latched for the session. A session-only allow is persisted with SQLite-backed sessions, so resume does not reprompt. A remembered allow records the exact canonical root in `$XDG_CONFIG_HOME/term-llm/remembered-workspaces.yaml` (falling back to `~/.config`) and automatically applies to future sessions that propose the same root. When that root is a Git repository's main worktree, its exact linked worktrees reported by `git worktree list` also inherit the approval; arbitrary nested directories and unregistered worktree metadata do not. To revoke a remembered approval, remove that root's entry from this YAML file. A denial blocks workspace path access. Without a human confirmation transport or a matching remembered approval, non-yolo access fails closed. Yolo bypasses confirmation without invoking the prompt or persisting workspace authority; if the session later leaves yolo while the primary is still unconfirmed and unremembered, the next access asks normally.

Sibling directories are never included. Switching a session to another Git worktree replaces the proposal and invalidates a mismatched primary confirmation, except that once the repository's main worktree is approved, switches among its registered worktrees inherit that confirmation for the session. Approving only a linked worktree does not approve the main or sibling worktrees. Other workspace switches require confirmation on first access without removing separately granted references.

Additional reference repositories or directories use the automatically registered `manage_workspace` tool:

- `grant` resolves symlinks, rejects missing/non-directory targets, and narrows a path inside Git to that enclosing repository's own worktree root. It defaults to `read`; `write` is an explicit elevation and implies read.
- `list` distinguishes a proposed or human-confirmed primary workspace from additional workspaces and reports access, provenance, status, and stable IDs.
- `revoke` removes an additional grant by ID or exact canonical path. The model cannot confirm or revoke the primary; only direct human confirmation or session rebinding controls it.

In auto mode, every new additional grant receives one Guardian review using the trusted transcript, requested access, reason, canonical path, existing grants, and session scope. A duplicate or weaker grant is idempotent; elevating read to write receives a separate review. Prompt uses the existing approval transport. Explicit yolo may install an in-memory grant or write-elevation overlay, but never persists it; leaving yolo immediately removes every yolo-created grant and restores any durable read baseline beneath an elevation. Re-entering yolo does not resurrect an earlier overlay. Denials and review failures install nothing and follow the same fail-closed error contract as other Guardian actions.

The root session owns primary confirmation and the additional grant set. Child agents share them immediately, so concurrent parent/child first access produces one primary confirmation prompt and yolo-overlay removal is visible throughout the tree. SQLite-backed sessions persist confirmed primary and non-yolo additional grants across resume; conversation branches copy only those durable grants using the same runtime-setting inheritance as `cwd`, tools, and approval mode. Resume deletes legacy persisted rows marked with yolo provenance on a best-effort basis, and branches never copy them. Custom stores without the optional capability continue to work with runtime-only non-yolo confirmations/grants.

A workspace capability applies only to first-party local file/path tools. It never adds shell patterns or exact commands, never writes project/global approval files, and does not authorize MCP, network, or service actions. Explicit `--read-dir` and `--write-dir` values remain additive and separate.

Serve/web does **not** derive even a proposed workspace from the daemon process CWD. An explicit session/request binding, such as a selected worktree, becomes a pending proposal and uses the same first-access human confirmation in the web approval modal outside yolo. Until such a binding exists, relative local-tool paths and shell commands without an absolute `working_dir` fail closed instead of resolving or executing in daemon CWD; absolute paths remain subject to normal approval, and binding a session restores relative-path behavior. Synchronous/headless non-yolo requests without the workspace-confirmation transport fail closed; explicit yolo bypasses confirmation without creating primary authority. `manage_workspace` is still automatically available when any path-capable local tool is enabled, including an explicit tool list, and is absent when there are no such tools.

When a tool needs access outside approved workspaces/directories, term-llm prompts for approval with options:
- **Proceed once**: Allow this specific action
- **Proceed always**: Allow for this session (memory only)
- **Proceed always + save**: Allow permanently (saved to config)

### Approval modes

Approval mode is visible in the chat status line. With no approval configuration, `chat`, `ask`, and ordinary `serve` platforms (`web`, `api`, `jobs`, and `telegram`) start in **Auto**; `edit`, `exec`, `loop`, and standalone `serve mcp` start in **Prompt**.

- **Prompt**: unapproved tool actions ask before proceeding.
- **Auto**: Guardian reviews supported actions that remain unmatched after deterministic checks. Auto is not yolo.
- **Yolo**: tool approvals auto-approve without prompting. Use `--approval yolo` at launch, or select **Yolo** in the web UI's **Tool approvals** dialog for an eligible conversation on a server running in Prompt or Auto mode. Persistent YAML accepts only `prompt` and `auto`.

Use the canonical flag for one run:

```bash
term-llm chat --approval prompt
term-llm serve web --approval prompt
term-llm ask --approval auto "inspect this"
term-llm chat --approval yolo
```

`--auto` and `--yolo` remain aliases. Use `--approval prompt` to launch an ordinary serve platform with human approval instead of its auto default; `serve.approval_mode: prompt` makes that override persistent. Standalone `serve mcp` keeps its prompt default. In the TUI, Shift+Tab normally cycles `prompt → auto → yolo → prompt`. If no Guardian reviewer is available during setup, Shift+Tab skips auto and tells you why. After the breaker suspends auto, the first Shift+Tab explicitly resumes auto with a fresh epoch; a second press advances to yolo.

To replace the built-in matrix globally or per surface:

```yaml
approval:
  default_mode: prompt

chat:
  approval_mode: auto
```

Persistent config accepts only `prompt` and `auto`; yolo cannot be configured or restored on cold resume.

Auto mode sends these unmatched local actions to Guardian:

- shell commands;
- file reads;
- file writes, edits, and unified diffs;
- grep and glob directory searches; and
- image input and output path access; and
- explicit `manage_workspace` requests for additional session workspaces or write elevation.

Deterministic exact approvals and narrow allow patterns run first. Guardian shell approvals are cached only for the exact command and working directory; Guardian never grants a wildcard. Ordinary unmatched per-file reviews do not create directory/repository authority; only an explicit `manage_workspace` call can install a session-scoped workspace capability. Existing exact script commands, exact session commands, and exact Guardian command/workdir entries remain deterministic.

Broad shell patterns that mechanically grant arbitrary execution are suspended while auto is requested. This includes `*`, executable globs such as `*/bin/*`, wildcard interpreter/shell/elevation rules such as `python *.py`, `node *.js`, `bash *`, `env *`, and `sudo *`, and wildcard dispatcher/build rules such as `uv run *`, `npx *`, `pipx run *`, `find *`, `make *`, `npm *`, `yarn *`, and `pnpm *`. Broad Git rules such as `git *` and wildcard global-option rules such as `git -c *` are also suspended because they can inject shell aliases or configuration; fixed-subcommand rules such as `git status *` remain usable. These entries are not deleted and work again after an explicit switch to prompt mode; this matters for older generated approvals such as `python *`. Fixed commands such as `python script.py`, `uv run pytest`, `npx eslint`, and `pipx run black` remain narrow. A suspended pattern is not a denial—the command proceeds to Guardian while auto is active, and an approval can populate the exact command/workdir cache.

Literal fixed approvals and generated patterns are different grants. For example, a literal `npm test` or `make build` approval remains deterministic, but the advanced remember-pattern choice generates `npm test *` or `make build *`, which auto mode suspends. The advanced choice for `npm run build` generates the broader `npm run *`, which is also suspended. These approval menus default to one-time execution and offer exact session approval before the advanced pattern choice; code-execution warnings in those prompts do not change Guardian's filtering or decisions. Guardian approvals themselves remain exact-command/workdir grants.

Pattern suspension is a mechanical, non-exhaustive check, not a complete command-safety analysis or a sandbox. A fixed subcommand is not necessarily read-only or inert: approved build commands can execute repository code, and Git subcommands/options can write files or invoke external tools. Use `guardian.classify_all_shell: true` when all pattern-based shell grants should go through Guardian; exact approvals still remain active.

Set `guardian.classify_all_shell: true` to suspend **all** shell patterns in auto, including narrow entries such as `git status` and `go test *`. Exact approvals are still honored. Configured, session, ancestor, and project pattern lists are filtered and matched independently; term-llm never combines patterns from different sources to approve a compound command. Every pipeline stage must independently match an approval in the same pattern list; familiar names such as `head`, `grep`, or `jq` receive no implicit trust. This applies in prompt mode too: a first-stage approval never covers an unapproved filter, repository executable, substitution, or redirection in a later stage. Unmatched actions go to Guardian in auto mode or human approval in prompt mode. An explicit switch to prompt restores suspended broad patterns, while yolo bypasses approval checks. Explicit approvals still authorize command text, not a pinned executable identity: approved bare executable names resolve through the execution environment's `PATH`, and approvals do not verify the binary's location or contents.

Guardian denials, contradictory allows, unavailability, timeouts, malformed responses, and other review failures fail closed in terminal, web/serve, and headless runtimes. The reviewed action returns an error to the agent and does not immediately open a human approval prompt or offer a persistent command/directory grant. The agent is told not to retry the same outcome through a workaround. To override deliberately, authorize that exact action in a subsequent message so Guardian can reassess the new trusted transcript evidence, or switch the session to prompt/yolo with existing controls.

Three consecutive policy denials or 20 total policy denials in one auto epoch suspend auto for the whole parent/child manager tree. A successful Guardian approval resets the consecutive count but not the total; reviewer transport/parse failures do not count. The threshold-triggering action remains denied, and only the next approval-bearing action uses effective prompt mode. While the suspension latch is set, shell-pattern filtering still follows the requested auto policy: arbitrary-execution patterns (or every pattern with `classify_all_shell`) cannot silently begin matching just because the effective mode is prompt. In the TUI, the first Shift+Tab after suspension explicitly resumes auto with a fresh epoch instead of jumping to yolo. In web/serve, suspended approval prompts offer a separate, unchecked **Resume Guardian auto after this decision** control; approving or denying an action without that explicit response leaves auto suspended. Suspension does not rewrite the requested/persisted policy, and a cold resume may also enter auto with a fresh epoch.

Guardian reviews with an LLM by default. Setting `guardian.backend: classify` routes reviews to a classification provider (TypeSafe, the OpenAI Decisions API, or Cloudflare Clef), which returns typed risk/authorization/outcome answers instead of generated prose. Everything on this page — deterministic checks first, pattern suspension, fail-closed denials and the denial breaker — is identical for both backends; only the reviewer changes. The `guardian.provider` and `guardian.model` overrides below apply to the LLM backend only. See [Classification](/guides/classify/#guardian-backend).

Optional Guardian overrides:

```yaml
guardian:
  provider: anthropic
  model: claude-sonnet-4-6
  policy_path: ~/.config/term-llm/guardian-policy.md
  timeout_seconds: 90 # optional; default 90 seconds
  classify_all_shell: false
```

Without explicit Guardian overrides, Guardian uses the configured fast model for the global `default_provider`, switching to its `fast_provider` when configured. Per-command, per-surface, session, and agent provider/model overrides do not change that target. `guardian.provider` explicitly selects another provider and its own `fast_model` without following that provider's `fast_provider` (a `fast_model` paired with a different `fast_provider` is ignored); `guardian.model` is authoritative and stays paired with `guardian.provider`, or with the global default provider when no Guardian provider is set. For compatibility, a custom or local provider with no `fast_model` uses its configured `model` before considering a built-in fast default, which only applies on the provider's stock endpoint.

Privacy note: Guardian review receives approval evidence, including recent transcript snippets, tool call arguments/results, and deterministic approval context. If `guardian.provider` points at a different provider than your chat session—or fast resolution selects a separate `fast_provider`—that evidence is sent to the Guardian provider too. Pin an appropriate provider/model if that routing is not acceptable.

### Host-scoped workspace policy

Agents may set `workspace: none` to keep a runtime shell directory without proposing it as a primary workspace. In that mode `manage_workspace` is not advertised and primary-workspace confirmation is skipped, including for inherited parent proposals. This setting does not revoke separately configured file or shell authority.
