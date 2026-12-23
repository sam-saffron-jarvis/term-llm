# Pin agent files per conversation with `include_once`

Status: proposed

## Decision

Ship a general agent option and a separate compatibility rule for the old
`contain` defaults. Keep `memory update-recent` writing a fresh file. A new
conversation should see the latest version; a resumed conversation should not
have to replay its entire history just because that file changed.

```yaml
include: ["soul.md", "memory/palace.md"]
include_once: ["memory/recent.md"]
```

`include` contributes to the refreshable system prompt. `include_once` contributes
one durable developer message, independent of `time_grounding`. It is not a
per-turn reminder or a cache of file contents in the agent registry.

### Why change the reader?

- `internal/agents/agent.go` (`LoadFromDir`) appends `include` files to the
  prompt before expansion. On an owning resume, `RefreshSessionInputs` updates
  the stored system row and invalidates provider state when inputs change
  (`internal/session/sqlite_session_inputs.go`). This is correct for real edits
  to instructions and tools. Do not freeze the whole prompt or parse old prompt
  strings to extract the previous `recent.md`.
- The stock job runs every ten minutes. It can replace `recent.md` when there
  is new activity, including in ongoing chats. This is not necessarily a miss
  every ten minutes: a warm web runtime can reuse its selected inputs. A new
  process resolving the changed prompt exposes the problem.
- The guarantee is **prefix stability when only snapshot files change**, not a
  guaranteed cache hit. In particular, the stock agent also enables
  `memory.insights_expansion` and `mine-sessions --insights`.
  `internal/app/serve/session.go` still appends those insights to the system
  prompt. Changing insights, other prompt inputs, tools or explicit agent edits
  can independently invalidate continuation. Treat insights as a separate decision.

## Getting the fix to deployed containers

`internal/contain/images/agent/entrypoint.sh` seeds the persistent volume once.
`contain rebuild` refreshes image assets and recreates the container, not the
live `agent.yaml`. The persisted `bootstrap/scripts/update.sh` can also install
a new binary and restart services **without running a new entrypoint**. Patching
that script in the image does not update old copies. Updating only the host CLI
or restarting an old binary cannot deliver the fix.

| Option | Result for an existing volume |
| --- | --- |
| Change the seed and document a manual edit | No automatic adoption. Useful for custom agents. |
| Patch recognized YAML in the image entrypoint | Reaches rebuilt images, not binary-only updates. There is a managed web-service precedent, but agent YAML is user-owned. |
| Make every `memory/recent.md` special | Reaches unrelated installations and silently overrides intentional `include` choices. Reject. |
| Recognize old `contain` defaults in the running binary, without writing YAML | Reaches both upgrade paths; requires a visible, narrowly defined compatibility exception. **Recommended.** |

### Compatibility contract

Before `LoadFromDir` reads **any** listed file, derive the effective lists in a
small, isolated compatibility helper. Apply only if all of these hold:

1. This is the user-registry agent in the normal user agents directory named
   by the container's nonempty `AGENT_NAME`, with a regular `.seed-bootstrapped`
   sentinel in that config root. Match the directory/lookup key, not YAML `name`.
   Do not hard-code the home directory: the oldest images used `/root`.
2. The YAML omits `include_once`. An explicit list always wins;
   `include_once: []` deliberately keeps the old live include. Test presence,
   not length. `yaml.v3` distinguishes an omitted slice from `[]` when reading
   but `omitempty` drops both when writing. Preserve the original source on
   edit/export; if re-encoding a typed definition, use a presence-aware field
   like `WebAgentPickerConfig.Common` in `internal/config/web.go`.
3. The parsed, ordered `include` list exactly matches one of the shipped lists:
   `[soul.md, memory/recent.md]` (original seed, `b9bb8197`) or
   `[soul.md, memory/palace.md, memory/recent.md]` (`1c53aa3f` onward).

Move only the final entry to effective `include_once`. Do not add a palace to an
older agent. Ignore unrelated changes such as model, tools or personality.
Never write the YAML, memory, scripts, jobs or sentinel. No migration in the
memory writer, no new database schema and no changes to general refresh policy.
Keep container detection out of the snapshot and provider code.

The sentinel proves first boot, **not** stock provenance: `/seed` also sets it.
A custom seed with the same lists is indistinguishable and gets the same
read-only default. Show effective paths and whether compatibility was applied
in `term-llm agents show <name>` without reading snapshot bodies. Document the
empty-list opt-out and the two-line explicit migration above for custom lists.
If even this narrow behavior change is unacceptable, use an opt-in, backed-up
`doctor` repair instead and accept that untouched volumes will not migrate.

Ship runtime support first. Use the explicit YAML above in the managed seed
once the installed binary supports it. An image can install a pinned
`TERM_LLM_VERSION` independently of the host. Older loaders silently ignore the
new key: fall back to the old include list when seeding a managed image with an
unsupported binary. Never put the path in both lists or rewrite a custom seed.
Existing old YAML remains usable on downgrade; explicitly migrated YAML needs
the reverse edit before running an old binary. Update the guides for agents,
memory and agent containers, the scaffold in `internal/agents/registry.go` and
the managed memory instructions together.

## Capture and replay contract

- Add `IncludeOnce []string` (`yaml:"include_once,omitempty"`). In `Validate`,
  reject nonlocal paths, duplicates within `include_once`, and overlap with
  `include` after path cleaning, including `./` aliases. Share the include
  containment check. The current absolute-prefix check is lexical; use a
  rooted read (e.g. `os.OpenRoot`) to prevent snapshot symlinks escaping
  `SourcePath`. Never fall back to the workspace or CWD for an absent or
  synthetic source directory.
- Pass the resolved `agents.Reference(agent)`, source directory and paths, not
  file contents, through settings. The reference can be a path, not a display
  name. `include_once` itself never contributes to the system prompt. Explicit
  `{{file:...}}` references elsewhere are still live; remove those separately.
  Respect callers that explicitly suppress agent files (including a user
  replacing the agent prompt with `--system-message`): do not newly disclose
  memory in those calls. Forwarding an already resolved prompt to a borrowed
  runner is not an override. Neither case deletes previously committed history.
- The turn owner checks **active** history for that reference before any
  snapshot-file I/O, after selecting the session and before committing new
  user input. Read only on a new conversational turn, not metadata access,
  agent listing, provider retries, tool steps, compaction or continuation of a
  suspended turn.
  Resuming a session **with new input** is a new turn. In-memory conversations
  use their own history; unrelated stateless requests do not share a capture.
- Capture readable, nonblank UTF-8 text files in configured order. Skip missing
  or blank files quietly. Warn on other read errors without logging contents;
  continue with the rest. If none qualify, add nothing and retry on the next
  eligible opening. The stock `recent.md` starts empty. **First nonempty bundle
  wins**: after partial success, never fill in missing files, refresh, or append
  another bundle for the same reference, even if its file list changes.
- Construct one `core.RoleDeveloper` message with exactly two parts:
  `core.PartAgentSnapshot` (`"agent_snapshot"`, `Text` = resolved reference)
  and `core.PartText` with this format:

  ```text
  Agent context captured at <time>. This is a snapshot and does not update during the conversation; read the files for current state.

  ## <configured relative path>
  <literal contents>
  ```

  Reuse the conversation-start time formatter including zone and offset, using
  **capture time**, not session creation time. Separate sections with `\n\n`;
  do not trim nonblank bodies, interpolate variables or expand `{{file:...}}`.
  The marker is persistence metadata. Never send it or its reference to a
  provider. Do not infer markers from text or accept them from untrusted input.

### Opening order and ownership

Plan the new opening rows **once**; use the same messages for persistence and
provider history. Return the newly created row (or none), not just a search of
combined history that could re-save an old row. Use the owner's existing turn
lease, batch, failure and recovery rules. A failed uncommitted opening must not
leave an in-memory pin; a retry after a committed opening reuses it.

- Fresh opening with a capture: system → platform → snapshot → conversation
  start → user, omitting absent components. Keep skill instructions attached
  to their user message. Without a capture, preserve existing surface ordering.
- Existing history: keep the old prefix, append any new platform transition,
  then the snapshot as part of the **new** user opening. Never splice it before
  prior turns, move an existing start marker, or invent a start time on resume.
  A legacy system include can cause one expected prefix change when the owner
  refreshes it away. No history backfill, archive scan or string surgery.
- For an added snapshot propagate `IncludeDeveloperInContinuation` through the
  actual dispatch path, including `internal/run.Request` where the runner
  rebuilds `core.Request`. Do not clear another reason for setting the flag.
  Full replay includes the row once; live continuation sends the newly unsent
  block, not a repeated copy of the snapshot on every turn.

Keep marker construction, recognition, lookup, insertion/carry and removal in
`internal/llm/agent_snapshot.go`. Share one lazy capture decision across owners;
keep filesystem policy in `internal/agents`. Do not make an engine that borrows
an already prepared opening capture again, even if all files were empty.

| Owner | Integration points and traps |
| --- | --- |
| Ask | `prepareAskConversation` and `initializeAskPersistence`: persist the delta even when resuming. Do not reuse the start-time `!resuming` guard. |
| TUI | `planTurnOpening`: use the active slice, not all scrollback. Today start is queued before platform; order a snapshot-bearing opening explicitly. |
| Web / ordinary runner | `prepareRunHistory`: distinguish base history from new input. `commitIdleContext` in `serve_idle_context.go` can bypass it and commit the opening atomically with a cut; handle **first capture** there too. |
| Jobs / children | Normal runs share the runtime; `runProgressive` has separate assembly and writes. Check the child's own history, never the parent's. Preserve isolated no-memory paths such as commit recovery. |
| Telegram | `prepareRequestHistory`, `persistTurnStart`, reconcile, reload and compacted `activeHistory` must agree. Same-session reload preserves the row. A new session importing a previous chat tail must exclude old snapshots before budgeting/counting carryover. Never capture while resuming an in-flight engine request. |

## Boundaries

- The snapshot row's ID, sequence and parts stay fixed on ordinary resumes.
  `session.ApplyCompaction` appends a **new active segment**. Carry the original
  marker and text verbatim into it, once per reference, after platform and
  before start/summary. Do not require the same SQLite ID across compaction or
  count archived copies as duplicates. Branches inherit the snapshot only if
  their copied history contains it. A fresh history/reset captures anew.
- Wire carry hooks through `engine.CompactionEnv`, `internal/llm/compaction.go`,
  `PreparedCompactionContext`, brief reconstruction, extractive compaction and
  `IdleCompactionResult`. Exclude snapshots from summary inputs, excerpts and
  raw suffix selection. **Cached inline compaction** (`compaction_inline.go`)
  asks for a brief against the live prefix: keep that prefix intact, instruct
  the model not to repeat the snapshot, and reconstruct from the saved parts,
  never the brief. Provider-native compaction leaves the local transcript
  untouched; term-llm cannot guarantee what the provider retains internally.
- A model or platform switch is not an agent switch. Do not add new ways to
  change agents. Where a rebind retains history, only project the active
  reference's snapshot, even if the target has none. Preserve other agents'
  rows locally so A → B → A can reuse A's original capture. Do not reuse a
  continuation containing a foreign snapshot. Use the earliest valid row per
  reference when carrying a mixed history.
- Handover creates a **new session**. Strip all source snapshots from target
  history, including file, script, light and model-generated paths. On confirmed
  target construction, capture for the target before the synthetic briefing
  turn, not during preview. Preserve the existing target time-grounding policy.
  A source-side native briefing fork already knows the source conversation;
  excluding the row from the target is not a guarantee of redacted prose.
- Strip the marker without mutating saved parts in both paths through
  `engine/request.go`; check direct helper calls that bypass main projection
  (notably handover replay and side questions). Exclude it in
  `session/recall/projection.go`. Preserve normal hidden developer-row behavior.

## Acceptance tests

1. Use a real ask opening and temporary SQLite store, change the file, then
   resume three times with fresh process input coordinators and edits. Reuse
   the fake Anthropic HTTP capture and prefix comparison from
   `internal/llm/anthropic_prefix_test.go` **and** the real owner flow in
   `internal/app/ask/resume_context_test.go`. The engine's JSON round trip alone
   does not exercise prompt refresh. Compare tools, system and all prior messages
   ignoring only `cache_control`; assert original text once, no marker or leaked
   reference, identical row ID/sequence/parts. A new session sees the latest file.
2. Repeat for warm and restarted web and TUI, with platform and time both on.
   Check a cross-surface resume, idle-cut first capture, a resumed child,
   progressive runs, Telegram reload versus rollover and a continuation provider.
3. Upgrade both historical seeds against populated old sessions. Allow just the
   initial prompt transition, then require stable prefixes. Test the compatibility
   gates, customized tools, altered lists, explicit `[]`, both home layouts,
   pinned older binary, repeated loads and unchanged on-disk bytes.
4. Cover empty → populated, missing, read errors, partial success, literal
   templates, path aliases/escape/symlinks, and a read counter proving no reads
   after capture. Verify failed opening/retry, no-op agents and unchanged live
   `include` refresh as controls.
5. Compact twice through each local path and reload. Check exact parts, one
   active copy, no excerpt duplication and unchanged archive. Exercise branches,
   agent switches and handovers to targets with and without snapshots.

No changes to job cadence, `update-recent` byte budgets, cache lifetimes,
per-request logging, or automatic refresh of previously captured context.
