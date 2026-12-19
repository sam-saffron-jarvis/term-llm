import type { StatsChild } from '../api/endpoints';
import { displayLabel } from './display-label';
import { agentName as childAgentName, taskSummary } from './session-activity';
import type { AgentTargetSnapshot, ToolCall } from './types';

/** Children named by one lifecycle call, in the call's own order. */
export interface SubagentTarget {
  /** Canonical child session ID: the only link and lookup key. */
  sessionId: string;
  /** Point-in-time assignment from the call's receipt; current only while in flight. */
  label: string;
  handle: string;
  agentName: string;
  /** Existing safe short summary from the authorized child projection. */
  summary: string;
  model: string;
}

const MAX_TARGETS = 8;
export { displayLabel };

const LIFECYCLE = new Set(['spawn_agent', 'wait_agent', 'continue_agent', 'cancel_agent']);
const HANDLE = /^a[0-9abcdefghjkmnpqrstvwxyz]{4}$/;

function record(value: unknown): Record<string, unknown> | undefined {
  return value && typeof value === 'object' && !Array.isArray(value)
    ? (value as Record<string, unknown>)
    : undefined;
}

function parse(value: string | undefined): unknown {
  try {
    return JSON.parse(value || 'null');
  } catch {
    return null;
  }
}

function text(value: unknown): string {
  return typeof value === 'string' ? value.trim() : '';
}

function receiptRows(tool: ToolCall): Record<string, unknown>[] {
  const name = tool.name.toLowerCase();
  if (tool.agentTargets?.length)
    return tool.agentTargets.map((target) => ({
      agent_id: target.agentId,
      handle: target.handle,
      label: target.label,
      agent_name: target.agentName,
    }));
  const result = parse(tool.result);
  const rows = name === 'wait_agent' && Array.isArray(result) ? result : [result];
  return rows.flatMap((row) => {
    const item = record(row);
    return item && typeof (item.session_id || item.agent_id) === 'string' ? [item] : [];
  });
}

function requestedRefs(tool: ToolCall): string[] {
  const args = record(parse(tool.arguments));
  if (!args) return [];
  const refs = tool.name.toLowerCase() === 'wait_agent' ? args.agent_ids : [args.agent_id];
  return Array.isArray(refs) ? refs.filter((ref): ref is string => typeof ref === 'string') : [];
}

/**
 * Resolves the children a lifecycle call names. Completed calls use their own
 * receipt, so later relabels never repaint history. A call still in flight
 * maps exact IDs or handles through this parent's authorized child projection,
 * never through display text.
 */
export function subagentTargets(
  tool: ToolCall,
  children: StatsChild[],
  parentId: string,
): SubagentTarget[] {
  const name = tool.name.toLowerCase();
  if (!LIFECYCLE.has(name)) return [];
  const own = children.filter((child) => child.parent_session_id === parentId);
  const byId = new Map(own.map((child) => [child.session_id, child]));
  const targets: SubagentTarget[] = [];
  // Only a spawn may be pending: its assignment shows before the child exists.
  const add = (sessionId: string, receipt?: Record<string, unknown>, pending = false) => {
    if (sessionId ? targets.some((target) => target.sessionId === sessionId) : !pending) return;
    if (targets.length >= MAX_TARGETS) return;
    const child = byId.get(sessionId);
    const handle = text(receipt?.handle) || text(child?.handle);
    targets.push({
      sessionId,
      // Without a receipt, only a call still in flight may show the current label.
      label: displayLabel(receipt ? receipt.label : tool.status === 'running' ? child?.label : ''),
      handle: HANDLE.test(handle) ? handle : '',
      agentName: text(receipt?.agent_name) || (child ? childAgentName(child) : ''),
      summary: child ? taskSummary(child) : '',
      model: text(child?.model),
    });
  };
  if (name === 'spawn_agent') {
    const receipt = tool.subagent || record(parse(tool.result));
    const args = record(parse(tool.arguments));
    const sessionId =
      text(receipt?.childSessionId) ||
      text(receipt?.session_id) ||
      text(receipt?.agent_id) ||
      text(own.find((child) => child.parent_spawn_call_id === tool.id)?.session_id);
    // A spawn's label is its creation-time assignment, known before its receipt.
    add(
      sessionId,
      {
        label: receipt?.label ?? args?.label,
        handle: receipt?.handle,
        agent_name: receipt?.agentName || receipt?.agent_name || args?.agent_name,
      },
      true,
    );
    return targets;
  }
  if (tool.agentSessionIds?.length && !tool.agentTargets?.length) {
    tool.agentSessionIds.forEach((id) => add(id));
    return targets;
  }
  const rows = receiptRows(tool);
  if (rows.length) {
    rows.forEach((row) => add(text(row.session_id) || text(row.agent_id), row));
    return targets;
  }
  for (const ref of requestedRefs(tool)) {
    const child =
      byId.get(ref) || (HANDLE.test(ref) ? own.find((item) => item.handle === ref) : undefined);
    if (child) add(child.session_id);
  }
  return targets;
}

/**
 * Visible titles for one group: the assignment first, then the safe summary,
 * then the template. Repeated titles are legal; within a group they gain the
 * template or model when that tells every repeat apart, else an ordinal.
 * Identity is never implied by text.
 */
export function subagentTitles(targets: SubagentTarget[]): string[] {
  const base = targets.map(
    (target) => target.label || target.summary || target.agentName || 'Subagent',
  );
  return targets.map((target, index) => {
    const peers = targets.filter((_, other) => base[other] === base[index]);
    if (peers.length < 2) return base[index];
    for (const key of ['agentName', 'model'] as const) {
      const values = peers.map((peer) => peer[key]);
      if (
        values.every(Boolean) &&
        new Set(values).size === values.length &&
        target[key] !== base[index]
      )
        return `${base[index]} · ${target[key]}`;
    }
    return `${base[index]} (${peers.indexOf(target) + 1})`;
  });
}

/** Decodes the server's agent_targets projection; unknown shapes are dropped. */
export function agentTargetSnapshots(value: unknown): AgentTargetSnapshot[] {
  if (!Array.isArray(value)) return [];
  return value.flatMap((entry) => {
    const item = record(entry);
    const agentId = text(item?.agent_id);
    if (!item || !agentId) return [];
    const snapshot: AgentTargetSnapshot = { agentId };
    if (HANDLE.test(text(item.handle))) snapshot.handle = text(item.handle);
    if (displayLabel(item.label)) snapshot.label = displayLabel(item.label);
    if (text(item.agent_name)) snapshot.agentName = text(item.agent_name);
    if (Number.isSafeInteger(item.run_generation))
      snapshot.runGeneration = Number(item.run_generation);
    if (text(item.intervention_disposition))
      snapshot.interventionDisposition = text(item.intervention_disposition);
    return [snapshot];
  });
}
