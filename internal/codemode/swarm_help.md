# swarm.run

`swarm` is available in eligible async `spawn_script` cells. `swarm.help(topic)` returns Markdown synchronously.

```js
const result = await swarm.run({
  agents: [{ agent: 'developer', prompt: 'Suggest one edge case to test.', count: 2 }],
});
return result;
```

- Each assignment takes a configured `agent` name and a nonblank `prompt` string, plus optional `name`, `count` (positive integer, default 1) and `model`. `name` (such as `b01`) replaces the default roster ID `w01`; use it instead of inventing names in prompts, because it is what peers' posts are matched against. Named assignments take no `count`. At most 128 members total. A per-assignment model overrides the run's `model`; omit both to use the agent's normal default.
- Optional run fields: `label`, `concurrency` (0–128; omitted or 0 adds no per-run cap), and `max_turns` (a per-member ceiling; omitted or 0 uses the normal grant). Host concurrency: {{host_limit}} swarm members at most, shared across runs. Ordinary children also use shared slots. A higher per-run value cannot raise the host limit. Members cannot spawn children.
- Omit `tools` for both board tools, pass a subset of `['board_read', 'board_post']`, or pass `[]` for no swarm tools. Alternatively pass inline `source` instead of `agents` and `tools`. No files, imports, config or permission grants in the plan. See `swarm.help('tools')` and `swarm.help('examples')`.
- Posting is optional. For coordination, ask workers to post concrete handoffs with `board_post` and read updates with `board_read`. A post that names a member is also delivered into that member's conversation at its next safe point, without interrupting it, so members need not poll. Do not wait for every peer: some may be queued. The session owner has read-only access to worker posts in web Activity while the runtime retains them. Do not post secrets.
- The receipt includes `{id, status, counts, members}`, with `counts.total` and counts by member status. When posting is enabled, `board_posts` counts successful worker posts (zero if none), excluding system messages. Members appear in assignment order. Each has a roster `id` (e.g. `w01`), `agent` and `status`, plus available `agent_id`, `handle`, `provider`, `model`, `output`, `error` or `result_pending`. Member failures still resolve to a receipt: `completed` if all completed, `partial` for mixed success, and `failed` if none completed. Invalid plans reject before launching any members.
- A successful script collects full results delivered to JavaScript, even if you do not print them. If `result_pending` is true, collect the full result (e.g. oversized text or media) with `wait_agent` and `{agent_ids: [member.agent_id], mode: 'collect'}`. Use the native ID, not `w01`.
- If the cell yields, use `wait_script` on the same cell ID. A yield is not a failure or cancellation. Waiting does not replay the call; a new `swarm.run` starts new work. An `outcome_unknown` error is not proof that no work started. Cancellation or cell failure does not undo effects already performed.
