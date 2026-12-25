import type { ProxyClient, ProxyProviderCheck } from '../src/api/proxy-client';
import { button, el } from './dom';

export interface CheckResultRenderOptions {
  /** Optional secondary note below the primary status row. */
  detail?: string;
  /** Optional inline code target shown beside the status stamp (e.g. GET URL). */
  target?: string;
  /** Optional inline action button (e.g. "Review connection"). */
  action?: { label: string; onClick: () => void };
}

/** Renders a compact, scannable test result inside a status live region. */
export function renderCheckResult(
  output: HTMLElement,
  result: ProxyProviderCheck,
  options: CheckResultRenderOptions = {},
): void {
  output.dataset.state = result.ok ? 'ok' : 'failed';
  const headline = el('strong', `${result.ok ? '✓ ' : '✗ '}${result.message}`);
  headline.className = result.ok ? 'test-pass' : 'test-fail';
  const row = el('div', headline);
  row.className = 'actions';

  const metaParts: string[] = [];
  if (result.status && !result.message.includes(`HTTP ${result.status}`)) {
    metaParts.push(`HTTP ${result.status}`);
  }
  if (result.latency_ms !== undefined && result.latency_ms > 0) {
    metaParts.push(`${result.latency_ms} ms`);
  }
  if (metaParts.length) {
    const stamp = el('span', metaParts.join(' · '));
    stamp.className = 'provider-note';
    row.append(stamp);
  }
  if (options.target) {
    row.append(el('code', options.target));
  }

  const children: HTMLElement[] = [row];
  if (result.ok && result.sample?.length) {
    const more = (result.models ?? 0) > result.sample.length ? ', …' : '';
    const sample = el('p', `${result.sample.join(', ')}${more}`);
    sample.className = 'provider-note';
    children.push(sample);
  }
  if (options.detail) {
    const note = el('p', options.detail);
    note.className = 'provider-note';
    children.push(note);
  }
  if (options.action) {
    const link = button(options.action.label, options.action.onClick);
    const actionRow = el('p', link);
    actionRow.className = 'provider-note';
    children.push(actionRow);
  }
  output.replaceChildren(...children);
}

/** Best-effort test after a sign-in; never turns a successful sign-in into an error. */
export async function confirmConnection(
  provider: string,
  api: ProxyClient,
): Promise<ProxyProviderCheck | undefined> {
  try {
    return await api.testProvider(provider);
  } catch {
    return undefined;
  }
}
