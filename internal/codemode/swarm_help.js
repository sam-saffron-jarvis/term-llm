(topic = '') => {
  switch (topic) {
    case '':
      return `# swarm.run

\`swarm\` is available in eligible async \`spawn_script\` cells. \`swarm.help(topic)\` returns Markdown synchronously.

\`\`\`js
const result = await swarm.run({
  agents: [{ agent: 'developer', prompt: 'Suggest one edge case to test.', count: 2 }],
});
return result;
\`\`\`

- Each assignment takes a configured \`agent\` name and a nonblank \`prompt\` string, plus optional \`count\` (positive integer, default 1) and \`model\`. At most 128 members total. A per-assignment model overrides the run's \`model\`; omit both to use the agent's normal default.
- Optional run fields: \`label\`, \`concurrency\` (0–128; omitted or 0 adds no per-run cap), and \`max_turns\` (a per-member ceiling; omitted or 0 uses the normal grant). The host still enforces its own child slots and permissions. Members cannot spawn children.
- Omit \`tools\` for both board tools, pass a subset of \`['board_read', 'board_post']\`, or pass \`[]\` for no swarm tools. Alternatively pass inline \`source\` instead of \`agents\` and \`tools\`. No files, imports, config or permission grants in the plan. See \`swarm.help('tools')\` and \`swarm.help('examples')\`.
- The receipt is \`{id, status, counts, members}\`, with \`counts.total\` and counts by member status. Members appear in assignment order. Each has a roster \`id\` (e.g. \`w01\`), \`agent\` and \`status\`, plus available \`agent_id\`, \`handle\`, \`provider\`, \`model\`, \`output\`, \`error\` or \`result_pending\`. Member failures still resolve to a receipt: \`completed\` if all completed, \`partial\` for mixed success, and \`failed\` if none completed. Invalid plans reject before launching any members.
- A successful script collects full results delivered to JavaScript, even if you do not print them. If \`result_pending\` is true, collect the full result (e.g. oversized text or media) with \`wait_agent\` and \`{agent_ids: [member.agent_id], mode: 'collect'}\`. Use the native ID, not \`w01\`.
- If the cell yields, use \`wait_script\` on the same cell ID. A yield is not a failure or cancellation. Waiting does not replay the call; a new \`swarm.run\` starts new work. An \`outcome_unknown\` error is not proof that no work started. Cancellation or cell failure does not undo effects already performed.
`;
    case 'tools':
      return `# Swarm tools

For custom tools, pass a self-contained inline ES module as \`source\` (up to 64 KiB), not a path and not alongside top-level \`agents\` or \`tools\`. The module must \`export default { agents, tools }\`. It cannot import modules or call parent host tools. Declare built-in board tools by name and custom tools as objects with \`name\`, \`description\`, an object JSON Schema in \`parameters\`, and \`execute(args, ctx)\` returning a JSON value.

\`\`\`js
return await swarm.run({ source: \`
export default {
  agents: [{ agent: 'developer', prompt: 'Call bump_counter once and report the result.', count: 2 }],
  tools: [{
    name: 'bump_counter',
    description: 'Increment the shared counter by one.',
    parameters: { type: 'object', properties: {}, additionalProperties: false },
    execute(args, ctx) {
      ctx.state.count = (ctx.state.count ?? 0) + 1;
      return { member: ctx.id, count: ctx.state.count };
    },
  }],
};
\` });
\`\`\`

\`ctx.id\` is the member's roster ID. Each tool call evaluates the module in a fresh cell, so module globals do not persist. Calls are serialized and successful calls carry forward JSON in \`ctx.state\`, shared by the custom tools and members of that run only.
`;
    case 'examples':
      return `# Swarm examples

Map distinct questions to member prompts; mix agent names or model overrides in the same array. Model overrides use an enabled \`provider:model\` selector, including a reasoning suffix when the provider supports it. The selector below is illustrative: use one admitted by your host or omit \`model\`.

\`\`\`js
const questions = [
  { agent: 'developer', question: 'Which inputs should be rejected?' },
  { agent: 'developer', question: 'Which error paths should be tested?', model: 'chatgpt:gpt-6.2-sol-medium' },
];
return await swarm.run({
  agents: questions.map(({ question, ...assignment }) => ({ ...assignment, prompt: question })),
  concurrency: 2,
  tools: [],
});
\`\`\`
`;
    default:
      throw new Error("Unknown swarm help topic; use swarm.help(), swarm.help('tools'), or swarm.help('examples').");
  }
}
