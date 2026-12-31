---
title: "Make UI Mine: web extensions"
description: "Personalize term-llm's web interface with local CSS and JavaScript, or ask the extension builder to build a look for you."
---

`term-llm serve web` loads trusted extensions in order without rebuilding. Use CSS for themes, JavaScript for controls and optional server-side SQLite for shared data.

## Make UI Mine

**Settings → Extensions → Make UI Mine** starts or resumes `extension-builder`.

Try:

> Make this feel like a quiet reading room. Warm colors, compact navigation, and slightly softer borders. Keep code easy to read.

The builder inspects source, edits extensions and requests activation across browsers with `ui_activate_extensions`. HTTP tabs reload after responses finish, drafts and attachments clear and dialogs close. Safe-mode tabs never auto-activate. Only the verified built-in web builder automatically gets extension-directory access, never parent directories, main config, shell or SQL approval.

## Install from GitHub

[Browse the community gallery](/extensions/) for previews and setup tips, or search the catalog in **Settings → Extensions → Browse extensions**. Opening Browse fetches the list from GitHub. Filtering runs locally. Select **Preview** to review the displayed repository and commit before installing.

You can also enter a catalog ID in **Install from GitHub** or use the CLI:

```bash
term-llm extensions install md-viewer
```

A listing can point to a directory in `term-llm-contrib` or a separate repository. Listing an extension does not make it official. The installer records the resolved GitHub source, so catalog edits never redirect updates. Existing installs keep their original source, even if the same ID is now listed elsewhere.

To skip the catalog or select a specific ref, install a repository or subdirectory containing `extension.yaml`:

```bash
term-llm extensions install term-llm/term-llm/examples/extensions/dracula
term-llm extensions install owner/repo@v1.2.0              # a branch, tag or commit
term-llm extensions install owner/repo/themes/dracula      # a subdirectory
term-llm extensions install https://github.com/owner/repo/tree/main/themes/dracula
term-llm extensions install owner/repo --name glow         # choose the extension ID
```

Review the commit, source, files and size before confirming. Installation runs neither code nor `git`. Only manifests, supported assets, database SQL, Markdown, text and licenses survive; hidden files and links are excluded. IDs default to directory or repository names minus `term-llm-`. Enabled IDs (including legacy defaults) are rejected. Enable in Settings.

```bash
term-llm extensions                   # list extensions, their status and source
term-llm extensions update dracula    # show changed files, then ask to update
term-llm extensions update --all
term-llm extensions update dracula --ref v2.0.0
term-llm extensions rollback dracula  # restore the version the last update replaced
term-llm extensions remove dracula    # also removes it from the enabled list
```

Updates are manual. Check the file diff and local edits before confirming. `--yes` skips ordinary prompts and is required without a terminal. Unattended updates also need `--allow-js` to add JavaScript, `--overwrite-local` to replace local edits, and `--allow-db` for database extensions (also on install). `.previous/` keeps one rollback copy, including dropped files. Rollback swaps code, **not data**.

Install, update, rollback, remove and Settings saves share a directory lock. Interrupted changes recover on the next command or rescan, finishing recorded installs and undoing others. Updates stop if files change during review. `extensions/extensions.lock.json` records source and file hashes; older records may only detect edits, not identify them. Local extensions aren't tracked, updated or removed by the installer.

Use `GITHUB_TOKEN` for private repositories or higher limits. `GITHUB_API_URL` overrides the API root; tokens require HTTPS or loopback. After CLI changes select **Rescan files** in Settings, then reload.

### Safety checks

A static scan reports file, line and severity for patterns including network calls, token access, session creation, dynamic code, external assets and server file operations. It never runs the code. False positives and missed findings are possible.

Community JavaScript and SQL also prompt for AI review. Only default-branch commits in non-redirected `term-llm` GitHub repositories count as official, not fork commits accessible through the parent repository.

The built-in `extension-reviewer` makes one tool-free model call using its provider preferences or your default. Files go to the provider as untrusted data. Updates review changed files, including diffs, entry points when the manifest changes, and the whole SQL program. Oversized reviews list omissions; SQL must fit in full. Without a provider only static checks run, unless you explicitly requested AI review, which then fails.

```bash
term-llm extensions install owner/repo --scan              # always review, even official or CSS-only
term-llm extensions install owner/repo --no-scan           # static check only
term-llm extensions install owner/repo --provider claude-bin:sonnet
```

`--yes` accepts the default AI review. High-severity findings (including sign-in token access and runtime code generation), failed or incomplete reviews require additional confirmation or `--accept-risk`. Neither check guarantees safety.

### Installing from Settings

**Settings → Extensions → Install from GitHub** accepts the same sources, except SQL extensions require CLI approval. **Preview** shows the validated source, commit, JavaScript, hosts, files and static findings without installing. Each 15-minute preview allows one AI review and installs exactly those files. For ID conflicts, choose **Install under a different ID**.

**Scan and install** defaults to AI review for third-party JavaScript, using the server's default provider and `extension-reviewer` preferences. Failed reviews or high-severity findings from either check block installation until you explicitly accept the risk.

Enable new installs and save. The list shows source, commit, update, rollback (after updating) and removal. Updates repeat the checks, show changed files, flag **(new)** hosts and require approval to add JavaScript.

**Enable only trusted JavaScript.** It runs as you and can install and enable more code without asking.

## Directory and manifest

Default: `$XDG_CONFIG_HOME/term-llm/extensions` (normally `~/.config/term-llm/extensions`).

```text
extensions/
  extensions.yaml       # ordered enabled list
  extensions.lock.json  # where installed extensions came from
  dracula/
    extension.yaml
    style.css
  studio-clock/
    extension.yaml
    style.css
    main.js
```

Each direct subdirectory names an extension: 1–64 lowercase letters, digits or hyphens; no leading hyphen.

```yaml
title: My reading room
description: Warm paper, quiet borders, and a little more breathing room
format_version: 1
css: style.css
js: main.js
icons: icons.svg
```

Specify `css`, `js` or `icons`. Use browser-ready modules, not TypeScript or JSX. Keep entries, imports, fonts and images relative and inside the directory; no symlinks. Limit: 512 supported assets per extension, 32 MiB total enabled. Examples: `examples/extensions/`.

## Network permissions

Declare external origins in `extension.yaml`. The [Content-Security-Policy](#content-security-policy) reports undeclared requests by default; `serve.csp: enforce` or `--csp enforce` blocks them. Frames always require the same origin.

```yaml
permissions:
  connect: [https://api.example.com, wss://stream.example.com]  # fetch, XHR, EventSource, WebSocket
  img: [https://images.example.com, https://*.cdn.example.com]   # <img>, CSS backgrounds
  font: [https://fonts.gstatic.com]                              # @font-face
  style: [https://fonts.googleapis.com]                          # <link rel=stylesheet>, @import
```

Google Fonts needs that `font` and `style` pair: the stylesheet from `fonts.googleapis.com`, font files from `fonts.gstatic.com`.

Each entry must be a bare origin:

- `https://host` or `https://host:port`. IPv4 literals such as `https://203.0.113.9` are accepted; IPv6 literals are not.
- `https://*.example.com` covers subdomains of `example.com` (not `example.com` itself). The part after `*.` must be a registrable domain, not a public suffix: `*.co.uk`, `*.workers.dev`, `*.vercel.app` and `*.ngrok.io` are rejected as covering every tenant of shared hosting. Name your own subdomain instead, such as `https://*.my-app.workers.dev`.
- `http://` (and `ws://` for `connect`) only for `localhost` and `127.0.0.1`, for local development.
- `wss://` origins only under `connect`.
- No paths, queries, credentials, bare `*`, `data:` or other schemes. At most 16 origins per kind. Unknown kinds such as `image:` are errors.

Invalid `permissions` prevent loading. Activation reloads open pages after permission changes.

**Permissions are page-wide.** Every enabled extension and the app share all enabled origins. Review them together in Settings → Extensions. Bearer-token pages start extensions without reloading, so even before sign-in visitors can see those origins, not extension code or settings.

## Speed colors

Fast and Ultrafast use black text in light mode and light text on near-black in dark mode. To distinguish them:

```css
:root {
  --speed-fast-color: var(--accent-blue);
  --speed-ultrafast-color: var(--accent-amber);
}
```

These color the lightning icons and the inspector's speed badges; `--speed-fast-bg` and `--speed-ultrafast-bg` set the badge backgrounds. Omitted variables keep defaults.

## Icons

Set `icons:` to an SVG sprite with one `<symbol>` per replacement. Its `id` is the icon name:

```xml
<svg xmlns="http://www.w3.org/2000/svg">
  <symbol id="send" viewBox="0 0 24 24"><path d="M5 12h14"/><path d="m13 6 6 6-6 6"/></symbol>
  <symbol id="copy" viewBox="0 0 24 24"><rect x="8" y="8" width="12" height="12" rx="2"/></symbol>
</svg>
```

Inspect `data-icon` for names or see `frontend/src/components/icons.svg`. Unknown symbols are ignored; unspecified icons keep their defaults and later extensions win conflicts. IDs use lowercase letters, numbers and hyphens. Sprites support any `viewBox` up to 1 MiB per file.

Symbols inherit `fill="none"`, `stroke="currentColor"`, round caps and stroke width. Use `fill="currentColor" stroke="none"` for filled shapes.

Set line weight with `--icon-stroke-width` (default `1.9`):

```css
:root {
  --icon-stroke-width: 1.5;
}
```

Replaced icons apply from the first paint, like stylesheets, and safe mode skips them.

## Enable extensions

Add an ordered list to `extensions/extensions.yaml`:

```yaml
enabled:
  - dracula
  - studio-clock
```

Or use boot flags:

```sh
term-llm serve web --extensions dracula,studio-clock
term-llm serve web --extensions-dir ./extensions --extensions dracula
term-llm serve web --extensions ''
term-llm serve web --disable-extensions
```

`serve.extensions_dir` changes the directory. Enabled list precedence: flags, `extensions.yaml`, then legacy `serve.extensions` if the file is absent. An empty list disables everything. The UI cannot override `--disable-extensions`.

In Settings, select and reorder extensions, then **Save and reload UI**. **Disable all** also requires saving. Only `extensions.yaml` changes; comments survive. Refresh before saving if another client changed configuration.

After edits, **Rescan files** and refresh. `ui_extensions` rescans; `ui_activate_extensions` also requests activation without confirming rendering. Boot flags still apply.

## Loading and updates

Startup and rescans snapshot validated assets. CSS loads sequentially in `<head>` before signed-in first paint; JavaScript activates sequentially after startup.

Generation-specific direct and Hub URLs bypass service-worker caching. Private caches revalidate unchanged assets without retransmission. Reload to reset JavaScript effects.

## JavaScript helpers

Export `activate(ui)` from your JavaScript module. Prefer CSS and `ui.mount` over private selectors in `ui.root` (Preact). CSS cannot restyle terminal content.

- `getContext()`: `sessionId`, frontend `version`, app `prefix`.
- `getContextUsage()`: snapshot or `null`. Mark estimates `~`. `usedTokens` measures occupancy; `cachedInputTokens` is cumulative. Percentages require `inputLimit`. Only term-llm-managed compaction exposes `autoCompactAt`.
- `onSessionChanged(callback)` and `onContextUsageChanged(callback)` fire immediately and on changes; usage includes loads and completed responses. Both return unsubscribe.
- `onActivityChanged(callback)` reports `{sessionId, phase}` for the open chat immediately and on changes, and returns unsubscribe. Phases are `idle`, `working`, `waiting` (needs a decision), `compacting`, `offline`, `completed` and `failed`. The last two require watching the response finish: old results, stopped responses and hidden tabs report `idle`.
- `insertComposerText(text)` appends without sending; `icon(name)` returns fresh SVG including replacements.

Agent, skill, AI, memory, job, cost and title-refresh helpers are owner-only (no linked devices).

### Header items and session cost

```js
export function activate(ui) {
  ui.header.mount(({ element }) => ui.onSessionCostChanged(cost => {
    const { usd, partial } = cost?.total.effective ?? {};
    element.textContent = usd ? `${partial ? '≥' : ''}$${usd.toFixed(2)}` : '';
  }));
}
```

`ui.header.mount` returns unregister. Its slot persists beside the controls (title row on phones). The renderer returns unsubscribe for cleanup.

Callbacks fire immediately and on recorded usage (`null` while loading, unavailable or unsent). `total` combines `own` and `descendants`, including archived agents. Pass `{ agents: true }` second for `agents` (up to 200 sessions with `own` and `total`). `agentsTruncated` never limits totals.

Choose one; never add these:

- `effective.usd`: reported charges where available, otherwise list price, including subscriptions.
- `spend.usd`: metered charges (`reportedUsd` plus `estimatedUsd`). Subscriptions add zero.
- `apiValue.usd`: everything at list price.

`null` means unknown; `partial` marks a lower bound. Older records often lack billing details. Estimates exclude credits, discounts, free tiers, plan overages and long-context rates. Deleted agents may disappear.

### Runtime state and picker

```js
export function activate(ui) {
  ui.runtime.registerPicker(({ element, showDefault }) => {
    const button = document.createElement('button');
    button.type = 'button';
    button.textContent = 'Full picker';
    button.onclick = showDefault;
    element.append(button);
    return ui.runtime.onChange(snap => {
      button.disabled = snap.pending;
    });
  });
}
```

- `ui.runtime.current()` returns a frozen snapshot of the effective runtime (matching the message box): `provider`, `model`, `effort` (`''` = Auto), `speed` (`''` = Standard), `modelName`, `listed`, `pending`, `locked`, `efforts`, `speeds` (`{id, name}` entries starting with Standard when selectable) and `fixedSpeed`.
- `ui.runtime.onChange(callback)` fires immediately and on snapshot changes (deduped, untracked, error-isolated and activation-scoped), returning a disposer.

Use `set()` in response to a user action. It returns the new snapshot. For example, `await ui.runtime.set({effort: 'high'})` changes only effort. To switch providers, include an explicit model:

```js
await ui.runtime.set({ provider: 'example', model: 'large', effort: '', speed: '' });
```

Omitted fields keep their preferences. An explicit empty effort selects Auto, even in a chat with a previous effort; an empty speed selects Standard. Selection uses the native browser preferences. The explicit Auto override is scoped to the current chat and selection. Switching models checks missing or expired catalogs before publishing the selection. Supported effort and speed changes on the current model use cached capabilities without waiting for discovery. Model handover still happens on send.

During an active run only an effort-only patch matching the running selection is allowed. Success means **queued**, not that the server has applied the change. Don't replay a failed request automatically. Invalid patch shapes throw `TypeError`. Other rejections carry `error.code`:

- `locked`: a send, session creation or incompatible run update is in progress.
- `unavailable`: the target or capability isn't available, discovery failed, or the server rejected the change.
- `superseded`: the selection, session, draft or run changed during the operation.

`registerPicker` returns an unregister function. The host keeps the dialog, its positioning and dismissal. The last ready registration wins when the dialog opens. Render synchronously (a placeholder is fine) and return a cleanup function. Safe mode, failed activation, removal, a thrown render or an empty mount leaves native controls available. `showDefault()` restores them for this opening only. Closing the popover doesn't cancel a pending `set()`.

### Prompt navigation

`const page = await ui.transcript.prompts()` lists prompts including unmounted turns (latest 200; `limit` ≤ 250). Follow `nextBefore`/`nextAfter` with `before`/`after`, even across empty pages. Oversized rows are skipped. Inexact totals and ordinals are `null` (`totalExact: false`).

For `{id, snippet}` in `page.prompts`, check `(await ui.transcript.jumpTo(id, page)).ok` on selection. `ui.transcript.returnToLatest()` exits history. Debounce refreshes from `ui.transcript.onChanged(callback)`.

### Tool group decorations

`ui.transcript.registerToolGroupDecoration(render)` adds a slot inside each mounted tool card, including single calls. It returns an unregister function. The host owns grouping, ordering, expansion and the original results; decorations never become messages or change stored history.

```js
export function activate(ui) {
  ui.transcript.registerToolGroupDecoration(({ element, tools, expanded }) => {
    if (expanded) return;
    for (const tool of tools) {
      if (tool.name !== 'view_image' || tool.status !== 'done' || tool.resultStatus === 'error') continue;
      for (const image of tool.images) element.append(image.createButton());
    }
  });
}
```

`tools` is a frozen snapshot of visible top-level calls in display order, excluding script children. Each has `id`, `name`, `status`, optional `resultStatus` and `images` (ordered image parts take precedence over legacy images). Each image can create a native gallery button. No raw arguments or result text are supplied.

Render synchronously. Return an optional cleanup function; the host calls it and clears the slot before re-rendering or removing it. Expect repeated renders as tools stream, expand or remount. Safe mode and failed activations leave native cards alone.

### Project sidebar and sessions

`ui.projects.mount(render)` adds a slot (`data-extension-slot` = extension ID) above chats in each expanded, available, unarchived project. Return cleanup synchronously for collapse/removal. `mount` returns unregister.

```js
export function activate(ui) {
  if (!ui.projects || !ui.agents.list().includes('reviewer')) return;
  ui.projects.mount(({ element, projectId }) => {
    const button = document.createElement('button');
    button.textContent = 'New review chat';
    button.onclick = async () => {
      button.disabled = true;
      try {
        const id = await ui.sessions.create({ projectId, agent: 'reviewer' });
        if (button.isConnected) await ui.sessions.open(id);
      } catch (error) {
        button.textContent = String(error);
      } finally {
        button.disabled = false;
      }
    };
    element.append(button);
  });
}
```

`agents.list()` returns selectable names (none when pinned). `sessions.create` saves a blank chat without navigation, sends or draft changes. Omit `projectId` outside projects. Create on request; save the ID. Never auto-retry.

`sessions.open(id)` navigates even to unloaded chats, returning `opened`, `missing` or `superseded`. It can close the shell or interrupt connecting voice before lookup finishes. Both helpers can reject. Keep bookmarks on errors or supersession.

### Ongoing conversations

```js
function followBookmark(ui, id) {
  ui.sessions.setContextPolicy?.(id, { idleHours: 5, retainTurns: 2, retainTokens: 2000 });
  return () => ui.sessions.setContextPolicy?.(id, null);
}
```

Register on activation; call the returned function on removal. Registration is synchronous and tab-local. Last enabled extension wins; `null` clears yours. Required integers: hours 1–168, turns 0–10, estimated tokens 0–8000. Invalid values throw. Either zero retention limit omits prior text.

Here the next eligible Web composer send after five idle hours carries at most two exchanges as historical quotes. The context change persists; scrollback stays intact. No summarizer runs. Requires an owner, a completed chat and host-managed context. Opening, steering and recovery never trigger it.

`ui.sessions.watchTitle(id, callback)` returns unsubscribe. It reports `{id, title, agent, projectId, responseId}` immediately and on changes, or `null` outside the loaded catalog. Independently:

```js
if (snapshot?.responseId) {
  await ui.sessions.refreshTitle(snapshot, { lookbackHours: 5, maxTurns: 10, minNewTurns: 2 });
}
```

Returns whether saved. With `serve.auto_title`, refresh uses `maxTurns` exchanges after `minNewTurns` prompts (each 1–20, default 2). Optional `lookbackHours` (1–168) excludes older context and permits one exchange after that much inactivity. Manual names stick.

### Agent files

**Trusted JavaScript can change real agents, including executable scripts.** Uninstalling the extension doesn't undo edits.

```js
// Inside a click handler:
const a = ui.agents;
await a.create('ada', {
  'agent.yaml': 'name: ada\ntools:\n  enabled: [glob]\n',
  'system.md': 'You are Ada. {{file:prompts/voice.md}}',
  'prompts/voice.md': 'Be concise.'
});
const id = await ui.sessions.create({ agent: 'ada' });
await ui.sessions.open(id);

// Later, edit one fragment:
const path = 'prompts/voice.md';
const file = await a.read('ada', path);
await a.update('ada', { [path]: 'Give one example.' }, {
  ifMatch: { [path]: file.revision }
});
```

`a.catalog()` returns registry summaries, `a.files(name, dir?)` one directory and `a.read(name, path)` raw `{content, revision, executable}` (strict UTF-8; pass `{encoding: 'bytes'}` for binary).

Map relative paths to strings, `Uint8Array` or `{content, executable}`. Omit unchanged files; `null` deletes. `ifMatch` checks revisions (`null` requires absence). On conflict (409) reload; never retry uncertain saves automatically. Saves return `{name, revisions}`, aren't crash-atomic, reject symlinks and need hard links for replacements and deletions.

Saves validate `agent.yaml`. Existing chats keep their [rendered prompt](/guides/agents/#system-prompt-file-includes); permission edits apply independently. `create` can shadow built-ins and search paths.

`a.preferences(name)` reads an agent's config preference overrides as `{values, revision}` for user, search-path and built-in agents. `a.updatePreferences(name, patch, {ifMatch: revision})` writes sparse overrides for unshadowed built-in agents only (409 for user/search-path agents, stale revisions, or YAML anchors/aliases along the edited path) and returns the new `{values, revision}`. Supported flat keys are `provider`, `model`, `max_turns` (1–10000), `search`, `tools_enabled`, `tools_disabled`, `mcp` (`[]` disables default MCP servers) and `spawn_allowed_agents`; `null` clears one key while preserving unrelated config, comments and policy fields (`allowed_models`, `shell_allow`, `shell_auto_run`). Updates apply on subsequent requests, idle session rebuilds and child spawns without weakening in-memory policies.

### Skill files

`ui.skills` likewise edits real skills, including scripts, in `~/.config/term-llm/skills`. Other user-scope skills are read-only (409) and `create` can shadow them. Project skills are excluded.

```js
const s = ui.skills;
const draft = { 'SKILL.md': text };
const { valid, error } = await s.validate(draft);
const { instructions } = await s.preview(draft, 'main.go'); // expanded $ARGUMENTS
const { files } = await s.files('go-lint');
const old = files.find((f) => f.path === 'SKILL.md').revision;
await s.update('go-lint', draft, { ifMatch: { 'SKILL.md': old } });
```

`catalog()` lists each skill directory (`name`) with `source`, `editable` and invocation metadata such as `modelInvocable`, or `error` for malformed skills, which remain readable and repairable. `files(name)` lists the bundle recursively with file revisions and a bundle `revision`. `update` requires `ifMatch` for every changed path. `rename(name, newName, {revision})` and `remove(name, {revision})` require that bundle revision; rename also rewrites a matching frontmatter `name`. Saves and drafts allow 16 MiB per file and 5,000 entries, and reject a `SKILL.md` over 1 MiB, unclosed, unloadable or mismatching its directory. Previews run no scripts or MCP servers. New chats see changes; running ones aren't interrupted.

### Text generation

```js
const { text, model } = await ui.ai.generate({
  instructions: 'Draft a SKILL.md. Reply with the file only.',
  input: request,
  signal: controller.signal
});
```

One turn on the configured fast model, without tools, chat history or retries; `model` reports which. Limits: instructions 32 KiB, input 256 KiB, `maxOutputTokens` 8,192 (default 2,048), two concurrent requests, two minutes. Truncated output fails (422). Errors omit provider details (see the server log). Treat output as untrusted; review drafts before saving.

### Native memory fragments

`ui.memory` uses the server's configured `memory.db`, scoped to one agent across projects, without an extension database grant.

```js
const agent = 'ada';
const { items, nextCursor } = await ui.memory.list({ agent, prefix: 'fragments/' });
const matches = await ui.memory.search({ agent, query: 'retry policy' });
const key = { agent, path: 'fragments/projects/retries.md' };
const note = await ui.memory.read(key);
if (note.sources[0]) await ui.sessions.open(note.sources[0].sessionId);
// On Save, using the revision captured when editing started:
if (note.editable) await ui.memory.update({ ...key, content: draft, ifMatch: note.revision });
```

Pass `nextCursor` back as `cursor`. Lists contain metadata, not bodies. Lists and searches default to 25 results, up to 100. Search returns bounded plain-text excerpts and scores from local full-text search; it skips protected bodies. Browsing doesn't initialize or migrate stores, bump access counts, or call models; missing or incompatible stores return `unavailable`.

`create({agent, path, content})` can initialize a store and returns `{path, revision}`. Updates return the new revision. On conflict (409), retain drafts and reload; never retry blindly.

After the user confirms, `await ui.memory.delete({...key, ifMatch: note.revision})` removes one fragment with its index entries, embeddings and source links, returning `{path}`. It doesn't erase source conversations or regenerate `recent.md`.

Writes accept up to 8,192 UTF-8 bytes. Excluded paths stay hidden; redacted, incomplete and oversized fragments can't be edited or deleted. `contentOmitted` means no safe complete body could be returned. The 20 newest recorded sources (`sourcesTruncated` signals omissions) describe origin, not version history. Message ranges are half-open, not UI anchors. Some source chats may be unavailable. Treat returned text as untrusted.

### Sidebar session metadata

Ordinary, pinned, project and search rows expose `data-session-id` and, when known, `data-session-agent` (recorded agent, not delegate or default). Drafts expose neither. Treat values as text, never HTML. Keep secrets out of names.

### Jobs inspector

`ui.jobs.list({limit?, offset?})` and `runs({jobId?, limit?, offset?})` return `{items, total}` (default 50, maximum 200). `read(id)` returns a schedule with optional `lastRun` and `nextRunAt`, not runner configuration.

`definition(id)` fetches a sensitive, read-only preview: `program.command` and `args`, or `llm.instructions`, plus working directory, timeout, concurrency, retry and misfire policies. Omits environment, session and notification settings, `system_message`, `read_dir`, `write_dir`, `search`, `max_output_tokens` and `model_policy`. Check `redacted` and `truncated`; detection is heuristic. Never save previews as definitions.

`run(runId)` reads one attempt. Render `response`, `stdout`, `stderr`, `error` as sensitive text (64 KiB each). `outputTruncated`/`outputUnavailable` describe previews; `truncated` describes execution. Refresh only open active attempts. Local `sessionId` supports `ui.sessions.open(sessionId)`.

```js
const { program, llm } = await ui.jobs.definition(job.id);
preview.textContent = program?.command ?? llm?.instructions;
```

When `canControl` is true, `pause(id)` and `resume(id)` affect future cron starts only. `runNow(id)` queues enabled cron/manual jobs without rescheduling. Pass the expected name second. One-offs, queued agent assignments and Hub delegations are excluded. Conflicts return 409. After ambiguous failures check history; never replay.

Split hosts: `--jobs-server` overrides `TERM_LLM_JOBS_SERVER` for owner previews and controls. `TERM_LLM_JOBS_DEFINITIONS` and `TERM_LLM_JOBS_CONTROL` are deprecated and ignored, even when `0`.

## Server-side SQLite

For a searchable prompt collection, add `database: true` to a JavaScript manifest. Create `database/migrations/001_prompts.sql`:

```sql
CREATE VIRTUAL TABLE prompts USING fts5(body);
```

In `database/queries.sql`, name each operation:

```sql
-- name: recent :many
SELECT rowid, body FROM prompts ORDER BY rowid DESC LIMIT 10;

-- name: search :many
SELECT rowid, body FROM prompts WHERE prompts MATCH :q ORDER BY rank, rowid LIMIT 20;

-- name: save :exec
INSERT INTO prompts(body) VALUES(:body);
```

Inside `activate(ui)`, call by name, never with SQL:

```js
const stop = ui.db.watch('recent', {}, ({ rows }) => render(rows), console.error);
// In a click handler:
await ui.db.execute('save', { body: 'Check Postgres plans' });
const { rows, truncated } = await ui.db.query('search', { q: 'postgres' });
// Call stop() on teardown.
```

- `:many` reads one query; `:one` additionally rejects multiple rows. Both return `{rows, truncated}`. Use distinct column names. Page in SQL with a deterministic order. Results stop at 500 rows or 1 MiB of row JSON; oversized first rows fail. Large integers return as strings; BLOB results aren't supported.
- `:exec` commits up to 32 writes together, returning `{changes}`. Never retry uncertain writes automatically. Bind exactly the named JSON scalars (64 parameters, 256 KiB request). Use strings outside JavaScript's safe integer range.
- `watch` returns an unsubscribe function. Within one activation, identical watches share a read and an immutable result. The first read runs immediately. Commits, including from other browsers, trigger refreshes in 100 ms windows. No polling. Reconnecting checks the revision before rereading. Reload stale tabs after extension changes.

By default every commit refreshes every watch for this extension. To narrow updates, put matching `-- scope:` lines directly below the operation headers:

```sql
-- name: roster :many
-- scope: rosters :project
SELECT agent, avatar FROM roster WHERE project=:project ORDER BY agent;

-- name: avatar :exec
-- scope: rosters :project
UPDATE roster SET avatar=:avatar WHERE project=:project AND agent=:agent;
```

Use consistent text or integer IDs. `-- scope: rosters` covers all projects in that group. An unscoped operation on either side matches everything. Scopes are promises, not inferred dependencies: include trigger effects and leave cross-group operations unscoped. Missed revisions force a full refresh.

**SQL runs on the server.** Review before approving. For local or edited SQL, run `term-llm extensions approve-db <id>` interactively, then rescan. Approval binds the directory, ID and SQL content. SQL isn't served as an asset. All authenticated clients can call enabled operations. Restrictions on functions, schema changes and attached databases aren't a sandbox.

Keep SQL under 64 KiB. Number immutable migrations consecutively (`001_name.sql`, `002_name.sql`). First use applies pending migrations and validates operations in one transaction. Migrations run without foreign-key cascades so table rebuilds preserve children. The host checks foreign keys before committing; normal writes enforce them. Changed history and older code targeting a newer schema fail closed. Check Settings and rescan after fixing errors. Operations have a two-second deadline; initialization gets ten.

One server owns each database under `$XDG_DATA_HOME/term-llm/extension-data/<store>/ext-<id>.sqlite3` (default data home `~/.local/share`). Data is shared per session store and ID, survives uninstall, and counts toward a 16,384-page limit. Reusing an ID reuses its data. Upgrades save one `.previous` backup. To reset or restore, stop the server, move the database and sidecars aside and optionally copy a matching backup into place. Restoring loses later edits.

## Recovery

Open **`?safe-mode=1`** in a fresh tab to skip extension CSS and JavaScript. Safe mode persists across chats in that tab until you exit, even after repairing or disabling extensions in Settings.

To disable extensions server-wide, restart with `--disable-extensions`, or set `enabled: []` in the active `extensions.yaml` and restart without `--extensions`.

**Extensions aren't sandboxed.** They can read conversations and act as you. Safe mode repairs UI breakage, not data leaks, requests or persistent changes. CSP restricts destinations, not access between extensions and the app.

## Content-Security-Policy

`term-llm serve web` gives the web UI page a Content-Security-Policy limiting where page scripts (including extensions and any injected script) can send data or load resources from:

```text
default-src 'self'; script-src 'self' 'wasm-unsafe-eval' blob: 'sha256-…'; style-src 'self' 'unsafe-inline' <style origins>;
img-src 'self' data: blob: <img origins>; font-src 'self' data: <font origins>;
connect-src 'self' <connect origins>; media-src 'self' data: blob:; worker-src 'self';
frame-src 'self'; manifest-src 'self'; object-src 'none'; base-uri 'self';
form-action 'self'; frame-ancestors 'self'; report-uri <base>/v1/csp-report
```

Inline bootstrap scripts are allowed by hash, not with `'unsafe-inline'`. `blob:` in `script-src` exists only for the live-voice audio worklet, built from a `blob:` URL; it lets page script run code it constructed itself, of little use to an attacker who can already run script. `'wasm-unsafe-eval'` lets the `/shell` terminal compile its WebAssembly core; it does not permit `eval` of JavaScript. Styles keep `'unsafe-inline'` because the startup screen, math and code highlighting use inline styles. Same-origin WebSockets and server-sent events are covered by `'self'`.

External images and media in model replies (`![](https://…)`) and remote `image_url` inputs from API clients shown in the transcript are **not** allowed by default: loading a remote image is the usual way a prompt-injected reply leaks conversation data, so the policy reports it (and blocks it when enforced). The stock UI loads no other remote images; it bundles icons and serves uploads, generated images and media itself. To allow a trusted image host, declare it in an extension's `img` permission.

Set the mode with `serve.csp` in `config.yaml` or `--csp`:

| Mode | Behaviour |
| --- | --- |
| `report-only` (default) | Sends the policy as `Content-Security-Policy-Report-Only`. Nothing new is blocked; the browser reports what would have been. |
| `enforce` | Sends the policy as `Content-Security-Policy`. Undeclared requests are blocked. |
| `off` | Sends no page policy. |

In every mode `frame-src 'self'` stays enforced, so chat HTML previews cannot frame other sites.

Browsers post violation reports without an auth header, so `<base>/v1/csp-report` accepts unauthenticated POSTs, but only reports about a page below the base path on the request's own host or the `--public-url` host (behind a reverse proxy that rewrites `Host`, set `--public-url`), limits bodies to 16 KiB, and rate limits each client address with a small global cap on top; each report in a batch counts against the limit. Client addresses honour `X-Forwarded-For` only from `--passkey-trusted-proxy` peers. Only the directive, blocked origin and source file path are kept, in a small in-memory list; document URLs, query strings and code samples are discarded and report bodies never logged. Requests from scripts under `extensions/<generation>/<id>/` are attributed to that extension; Settings → Extensions shows its recent "would be blocked" (or "blocked") requests. Treat these as hints: anyone who can reach the server could post fake ones.

Through a Hub, the Hub rewrites the node's `report-uri` onto the node mount and hashes the scripts it creates or rewrites. Reports then pass the Hub's own authentication (reports sent without the Hub session cookie are dropped), and the node also accepts reports about the Hub's public host and node mount.

**Upgrade the Hub before switching nodes to `enforce`.** An older Hub rewrites the node's UI-prefix script and injects its own context script without adding their hashes, so an enforcing node opened through it blocks both and open-via-hub breaks. Report-only nodes keep working, but an older Hub doesn't rebase `report-uri`, so their reports are lost.

To roll out, run the default `report-only` with your usual extensions, check Settings → Extensions for warnings, add missing `permissions`, then set `serve.csp: enforce`.

## Source inspection and cache

The specialist has two opt-in tools:

- `ui_extensions`: current directory/config/flag provenance and reload, plus browser-loaded context when available.
- `ui_get_source`: list, bounded read, or approved extraction of stock readable source; `target: compiled` exposes the exact shipped HTML/CSS/JS. Installed extension files are inspected with the ordinary file tools using paths from status.

Releases embed a compressed readable-source archive, extracted on demand, never sent to ordinary browsers or dumped wholesale into model context. Inspection excludes HTML with injected credentials.

Otherwise, the resolver tries published source (latest stable for development builds, nearest suitable release at/below the running version otherwise), then compiled assets. Check provenance: older source may differ.

New releases publish:

```text
https://github.com/term-llm/term-llm/releases/download/vX.Y.Z/term-llm-ui-source.tar.gz
https://github.com/term-llm/term-llm/releases/download/vX.Y.Z/checksums.txt
```

Downloads are checksum-verified and cached under `$XDG_CACHE_HOME/term-llm/ui-source/` (default `~/.cache/term-llm/ui-source/`). Release metadata has a 24-hour freshness window; verified archives are content-addressed beneath `releases/<tag>/<sha256>/`. References are decompressed lazily in memory; explicit tool extraction writes a new approved workspace directory. Deleting the cache is safe. Offline/rate-limited requests use cached or compiled references. Older releases without the new artifact are skipped.

## Clean-room smoke test

From a source checkout:

```sh
bash scripts/extensions_smoke.sh
```

This builds the app and tests Dracula, a JavaScript clock, Settings, agent editing and safe-mode repair in an isolated workspace without user credentials. Desktop/mobile Chromium screenshots go under `.cache/extensions-smoke/`. Runs use the debug provider, not a live model.
