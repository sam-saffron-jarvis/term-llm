import { signal } from '@preact/signals';
import type { AppConfig } from '../app/config';

export interface WebExtension {
  id: string;
  title: string;
  description: string;
  css?: string;
  js?: string;
  database?: boolean;
  /** An SVG sprite whose symbols replace UI icons by name. */
  icons?: string;
  icon_symbols?: string[];
  /** External origins added to the page Content-Security-Policy while enabled. */
  permissions?: ExtensionPermissions;
  error?: string;
}
export interface ExtensionPermissions {
  connect?: string[];
  img?: string[];
  font?: string[];
  style?: string[];
}
/** A distinct request the page policy blocked or would block (report-only). */
export interface CSPViolation {
  directive: string;
  blocked: string;
  source_path?: string;
  extension?: string;
  disposition?: string;
  count: number;
  last_seen: string;
}
export interface ExtensionStatus {
  directory: string;
  enabled: string[];
  entries: WebExtension[];
  errors: string[];
  generation: string;
  activation_generation?: string;
  source: string;
  disabled: boolean;
  config_revision: string;
  config_path: string;
  csp?: { mode: 'report-only' | 'enforce' | 'off'; violations: CSPViolation[] };
  /** Install records for extensions installed from GitHub, keyed by ID. */
  installed?: Record<string, InstalledExtension>;
  installed_error?: string;
  /** Set by a change that succeeded with a caveat. */
  warning?: string;
}

export interface InstalledExtension {
  source: string;
  commit: string;
  has_js: boolean;
  previous_commit?: string;
}

export interface ExtensionFinding {
  rule: string;
  label: string;
  severity: 'high' | 'medium' | 'low';
  file: string;
  line: number;
  excerpt: string;
}

export interface ExtensionConcern {
  severity: string;
  file: string;
  line: number;
  what: string;
}

/** A downloaded, checked install or update waiting for approval. */
export interface ExtensionPlan {
  plan_id?: string;
  id: string;
  title?: string;
  description?: string;
  source: string;
  commit: string;
  current_commit?: string;
  official: boolean;
  has_js: boolean;
  adds_js: boolean;
  /** Hosts added to the page policy while enabled. */
  permissions?: ExtensionPermissions;
  /** For updates, the declared hosts the installed copy lacks. */
  added_permissions?: ExtensionPermissions;
  up_to_date: boolean;
  file_count: number;
  size: number;
  changes?: { added: string[]; changed: string[]; removed: string[]; dropped: string[] };
  findings: ExtensionFinding[];
  review_recommended: boolean;
  reviewed: boolean;
  review?: {
    model: string;
    summary: string;
    concerns: ExtensionConcern[];
    incomplete: boolean;
    omitted?: string[];
  };
  review_error?: string;
  review_unavailable: boolean;
  risky: boolean;
}

// Only the recovery override is browser-local. Enabled extensions belong to the server.
export const extensionRuntime = {
  safeMode: signal(false),
  loaded: signal<string[]>([]),
  generation: signal(''),
  errors: signal<string[]>([]),
  /** The first load finished: every enabled extension activated or failed. */
  settled: signal(false),
};
let recoveryKey = '';
export function initializeExtensionRecovery(config: AppConfig): boolean {
  recoveryKey = `term-llm:safe-mode:${config.hub?.nodeId || ''}:${config.prefix}`;
  let safe = new URL(location.href).searchParams.get('safe-mode') === '1';
  try {
    safe ||= sessionStorage.getItem(recoveryKey) === '1';
    if (safe) sessionStorage.setItem(recoveryKey, '1');
  } catch {
    /* The URL remains the fallback when storage is unavailable. */
  }
  extensionRuntime.safeMode.value = safe;
  return safe;
}
export function recoveryURL(): string {
  const url = new URL(location.href);
  url.searchParams.set('safe-mode', '1');
  return url.href;
}
export function exitExtensionRecovery(): void {
  try {
    sessionStorage.removeItem(recoveryKey);
  } catch {
    /* URL fallback. */
  }
  const url = new URL(location.href);
  url.searchParams.delete('safe-mode');
  location.assign(url.href);
}

export function reportExtensionError(id: string, error: unknown): void {
  const message = `${id}: ${String(error)}`;
  const errors = extensionRuntime.errors.peek();
  if (!errors.includes(message)) extensionRuntime.errors.value = [...errors, message];
}
