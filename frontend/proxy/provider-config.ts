import type {
  ProxyClient,
  ProxyClientStallGuard,
  ProxyProviderClientConfig,
  ProxyState,
} from '../src/api/proxy-client';
import { hasStallGuardValues } from './client-config-draft';
import { clientConfigEditor } from './client-config-editor';
import { clientConfigReadonly } from './client-config-readonly';
import { el, type UIContext } from './dom';
import type { ProviderGroup } from './provider-groups';

function stallGuardMode(guard?: ProxyClientStallGuard): 'off' | 'shadow' | 'on' {
  if (!guard?.enabled) return 'off';
  return guard.shadow ? 'shadow' : 'on';
}

function stallGuardSummary(config: ProxyProviderClientConfig): string | undefined {
  const modelOverrides = (config.models ?? []).filter(
    (entry) =>
      typeof entry === 'object' && entry !== null && hasStallGuardValues(entry.stall_guard),
  ).length;
  const hasProviderGuard = hasStallGuardValues(config.stall_guard);
  if (!hasProviderGuard && !modelOverrides) return undefined;
  const mode = stallGuardMode(config.stall_guard);
  if (modelOverrides > 0) {
    return `stall guard ${mode} (${modelOverrides} ${modelOverrides === 1 ? 'override' : 'overrides'})`;
  }
  return `stall guard ${mode}`;
}

export function providerConfigSummary(config?: ProxyProviderClientConfig): string {
  if (!config) return 'None configured.';
  const parts: string[] = [];
  if (config.type) parts.push(config.type);
  if (config.model) parts.push(config.model);
  if (config.models?.length) {
    parts.push(`${config.models.length} ${config.models.length === 1 ? 'model' : 'models'}`);
  }
  if (config.context_window) parts.push(`${config.context_window.toLocaleString()} ctx`);
  if (config.vision_via) parts.push(`vision via ${config.vision_via}`);
  const headerCount = config.headers ? Object.keys(config.headers).length : 0;
  if (headerCount > 0) {
    parts.push(`${headerCount} ${headerCount === 1 ? 'header' : 'headers'}`);
  }
  const guard = stallGuardSummary(config);
  if (guard) parts.push(guard);
  return parts.length ? parts.join(' · ') : 'Configured.';
}

export interface ProviderConfigSectionHandle {
  element: HTMLElement;
  activate: () => void;
}

export function createProviderConfigSection(
  group: ProviderGroup,
  state: ProxyState,
  api: ProxyClient,
  context: UIContext,
  readonly: boolean,
): ProviderConfigSectionHandle {
  const summary = el('p', providerConfigSummary(group.config));
  summary.className = 'provider-config-summary';
  const purpose = el(
    'p',
    'Approved term-llm clients pick up saved settings on their next discovery.',
  );
  purpose.className = 'provider-note';
  const section = el('div', el('h3', 'Client config (term-llm)'), summary, purpose);
  section.className = 'provider-config provider-section';

  if (readonly) {
    if (group.config || group.config_yaml) {
      section.append(clientConfigReadonly(group));
    }
    return { element: section, activate() {} };
  }

  const editor = clientConfigEditor({
    group,
    state,
    api,
    context,
    onSummaryChange(next) {
      summary.textContent = providerConfigSummary(next);
    },
  });
  section.append(editor.element);
  return { element: section, activate: editor.activate };
}
