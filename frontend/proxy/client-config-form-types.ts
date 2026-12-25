import type {
  ProxyClientConfigField,
  ProxyClientConfigSchema,
  ProxyClientStallGuard,
  ProxyProviderClientConfig,
  ProxyProviderClientModel,
  ProxyProviderClientModelObject,
  ProxyState,
} from '../src/api/proxy-client';
import type { UIContext } from './dom';
import type { ProviderGroup } from './provider-groups';

export type { ProxyClientConfigField, ProxyClientConfigSchema, ProxyClientStallGuard };

export interface ClientConfigFormOptions {
  config: ProxyProviderClientConfig;
  schema: ProxyClientConfigSchema;
  state: ProxyState;
  group: ProviderGroup;
  context: UIContext;
  changed: () => void;
}

export interface ClientConfigFormHandle {
  element: HTMLElement;
  validate: () => boolean;
}

export interface ValidationIssue {
  message: string;
  focusTarget?: HTMLElement;
}

export type DynamicRecord = Record<string, unknown>;

export type ModelEntryObject = ProxyProviderClientModelObject & DynamicRecord;

const UNSAFE_PATH_SEGMENTS = new Set(['__proto__', 'constructor', 'prototype']);

let uniqueSequence = 0;

export function nextUniqueId(prefix: string): string {
  uniqueSequence += 1;
  return `${prefix}-${uniqueSequence}`;
}

export function isPlainObject(value: unknown): value is DynamicRecord {
  if (typeof value !== 'object' || value === null || Array.isArray(value)) return false;
  const proto = Object.getPrototypeOf(value) as unknown;
  return proto === Object.prototype || proto === null;
}

export function asRecord(value: ProxyProviderClientConfig): DynamicRecord {
  return value as unknown as DynamicRecord;
}

export function safeSetOwn(target: DynamicRecord, key: string, value: unknown): void {
  Object.defineProperty(target, key, {
    value,
    writable: true,
    enumerable: true,
    configurable: true,
  });
}

export function safeDeleteOwn(target: DynamicRecord, key: string): void {
  if (Object.hasOwn(target, key)) {
    delete target[key];
  }
}

export function ownKeys(target: DynamicRecord): string[] {
  return Object.keys(target);
}

function splitSchemaPath(path: string): string[] | null {
  const parts = path.split('.');
  if (!parts.length) return null;
  for (const part of parts) {
    if (!part || UNSAFE_PATH_SEGMENTS.has(part)) return null;
  }
  return parts;
}

export function getPath(root: DynamicRecord, path: string): unknown {
  const parts = splitSchemaPath(path);
  if (!parts) return undefined;
  let current: unknown = root;
  for (const part of parts) {
    if (!isPlainObject(current) || !Object.hasOwn(current, part)) return undefined;
    current = current[part];
  }
  return current;
}

export function setPath(root: DynamicRecord, path: string, value: unknown): void {
  if (value === undefined) {
    deletePath(root, path);
    return;
  }
  const parts = splitSchemaPath(path);
  if (!parts) return;
  let current = root;
  for (let i = 0; i < parts.length - 1; i++) {
    const part = parts[i];
    const next = Object.hasOwn(current, part) ? current[part] : undefined;
    if (isPlainObject(next)) {
      current = next;
    } else {
      const created: DynamicRecord = {};
      safeSetOwn(current, part, created);
      current = created;
    }
  }
  safeSetOwn(current, parts[parts.length - 1], value);
}

export function deletePath(root: DynamicRecord, path: string): void {
  const parts = splitSchemaPath(path);
  if (!parts) return;
  const parents: Array<{ obj: DynamicRecord; key: string }> = [];
  let current: DynamicRecord = root;
  for (let i = 0; i < parts.length - 1; i++) {
    const part = parts[i];
    if (!Object.hasOwn(current, part)) return;
    const next = current[part];
    if (!isPlainObject(next)) return;
    parents.push({ obj: current, key: part });
    current = next;
  }
  safeDeleteOwn(current, parts[parts.length - 1]);
  for (let i = parents.length - 1; i >= 0; i--) {
    const { obj, key } = parents[i];
    const child = obj[key];
    if (isPlainObject(child) && ownKeys(child).length === 0) {
      safeDeleteOwn(obj, key);
    }
  }
}

export function titleCaseField(path: string): string {
  const cleaned = path.replaceAll('_', ' ').replaceAll('.', ' › ');
  return cleaned
    .replace(/^./, (ch) => ch.toUpperCase())
    .replace(/\bvllm\b/gi, 'vLLM')
    .replace(/\burl\b/gi, 'URL')
    .replace(/\bmime\b/gi, 'MIME')
    .replace(/\bttl\b/gi, 'TTL')
    .replace(/\bid\b/gi, 'ID');
}

export function readModelEntry(entry: ProxyProviderClientModel): ModelEntryObject {
  if (typeof entry === 'string') return { id: entry };
  return entry as ModelEntryObject;
}

export function modelDisplayName(entry: ProxyProviderClientModel): string {
  if (typeof entry === 'string') return entry.trim() || 'New model';
  const alias = typeof entry.alias === 'string' ? entry.alias.trim() : '';
  const id = typeof entry.id === 'string' ? entry.id.trim() : '';
  return alias || id || 'New model';
}

export function ensureModelObject(
  config: ProxyProviderClientConfig,
  index: number,
): ModelEntryObject {
  const list = config.models;
  if (!Array.isArray(list) || index < 0 || index >= list.length) {
    return {};
  }
  const existing = list[index];
  if (typeof existing === 'string') {
    const converted: ModelEntryObject = existing ? { id: existing } : {};
    list[index] = converted;
    return converted;
  }
  return existing as ModelEntryObject;
}

export function getStallGuard(target: DynamicRecord): ProxyClientStallGuard | undefined {
  const raw = Object.hasOwn(target, 'stall_guard') ? target.stall_guard : undefined;
  return isPlainObject(raw) ? (raw as ProxyClientStallGuard) : undefined;
}

export function pruneEmptyStallGuard(target: DynamicRecord): void {
  const sg = getStallGuard(target);
  if (sg && ownKeys(sg as DynamicRecord).length === 0) {
    safeDeleteOwn(target, 'stall_guard');
  }
}

export function findSchemaField(
  schema: ProxyClientConfigSchema,
  scope: 'provider' | 'model',
  path: string,
): ProxyClientConfigField | undefined {
  return schema.fields.find((item) => item.scope === scope && item.path === path);
}

export function makeSmallButton(text: string, onClick: () => void): HTMLButtonElement {
  const node = document.createElement('button');
  node.type = 'button';
  node.textContent = text;
  node.className = 'cc-small';
  node.addEventListener('click', onClick);
  return node;
}

export function makeRemoveButton(ariaLabel: string, onClick: () => void): HTMLButtonElement {
  const node = document.createElement('button');
  node.type = 'button';
  node.textContent = '×';
  node.className = 'cc-remove';
  node.title = ariaLabel;
  node.setAttribute('aria-label', ariaLabel);
  node.addEventListener('click', onClick);
  return node;
}
