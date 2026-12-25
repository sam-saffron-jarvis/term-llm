import { afterEach, expect, it, vi } from 'vitest';
import { fireEvent, getByLabelText, getByRole, waitFor } from '@testing-library/preact';
import {
  ProxyClient,
  type ProxyAdminRoute,
  type ProxyClientConfigSchema,
  type ProxyState,
} from '../src/api/proxy-client';
import type { UIContext } from './dom';
import { providerAccess } from './provider-access';
import { createProviderConfigSection, providerConfigSummary } from './provider-config';
import type { ProviderGroup } from './provider-groups';
import { routeForm } from './route-form';

const deepseekRoute: ProxyAdminRoute = {
  serves: [],
  profile: '',
  provider: 'cdck_deepseek',
  name: 'cdck_deepseek',
  local_prefix: '/cdck_deepseek/',
  upstream: 'https://snorlax1b.dub2.discourse.cloud:34567/v1',
  enabled: true,
  allow_insecure_http: false,
  caller_auth: { header: 'Authorization', prefix: 'Bearer ' },
  set_headers: {},
  billing: 'local',
};

const minimalSchema: ProxyClientConfigSchema = {
  fields: [
    { path: 'type', scope: 'provider', kind: 'enum', category: 'Defaults', primary: true },
    { path: 'model', scope: 'provider', kind: 'string', category: 'Defaults', primary: true },
  ],
  limits: { models: 256, reasoning_efforts: 32, headers: 32 },
  effort_suggestions: ['none', 'low', 'medium', 'high', 'xhigh'],
  provider_types: ['vllm', 'openai'],
  own_loop_types: ['claude-bin'],
};

function baseState(overrides: Partial<ProxyState> = {}): ProxyState {
  return {
    defaults: null,
    auth: 'bearer',
    mode: 'ui',
    revision: 4,
    routes: [deepseekRoute],
    providers: [
      {
        family: 'inference',
        status: 'green',
        reason: '',
        id: 'cdck_deepseek',
        label: 'cdck_deepseek',
        routes: ['cdck_deepseek'],
      },
    ],
    secrets: [],
    callers: [],
    admin_keys: [],
    csrf: 'csrf-token',
    ...overrides,
  };
}

function uiContext(): {
  context: UIContext;
  refresh: ReturnType<typeof vi.fn>;
  announce: ReturnType<typeof vi.fn>;
} {
  const refresh = vi.fn().mockResolvedValue(undefined);
  const announce = vi.fn();
  const context: UIContext = {
    async run(action) {
      await action();
      return true;
    },
    refresh,
    toast: vi.fn(),
    announce,
    navigate: vi.fn(),
    protectToken: vi.fn(),
  };
  return { context, refresh, announce };
}

afterEach(() => {
  document.body.innerHTML = '';
  vi.restoreAllMocks();
});

it('summarizes configured provider metadata including headers and stall guard', () => {
  expect(providerConfigSummary(undefined)).toBe('None configured.');
  expect(
    providerConfigSummary({
      type: 'vllm',
      model: 'deepseek-ai/DeepSeek-V4-Flash',
      context_window: 200000,
      vision_via: 'cdck_qwen',
      models: [{ id: 'deepseek-ai/DeepSeek-V4-Flash', alias: 'deepseek-v4-flash' }],
      headers: { 'X-Discourse-AI-Site': 'sam' },
      stall_guard: { enabled: true, shadow: true },
    }),
  ).toBe(
    'vllm · deepseek-ai/DeepSeek-V4-Flash · 1 model · 200,000 ctx · vision via cdck_qwen · 1 header · stall guard shadow',
  );
  expect(
    providerConfigSummary({
      type: 'vllm',
      models: [{ id: 'a', stall_guard: { enabled: true } }],
    }),
  ).toBe('vllm · 1 model · stall guard off (1 override)');
});

it('cleans pasted YAML in YAML mode and saves provider client config without dropping grants', async () => {
  const api = new ProxyClient(vi.fn() as unknown as typeof fetch);
  vi.spyOn(api, 'providerConfigSchema').mockResolvedValue(minimalSchema);
  vi.spyOn(api, 'validateProviderConfig').mockResolvedValue({
    config: {},
    config_yaml: '',
    advertised: null,
    advertised_yaml: '',
  });
  const parseSpy = vi.spyOn(api, 'parseProviderConfig').mockResolvedValue({
    name: 'cdck_deepseek',
    upstream: 'https://snorlax1b.dub2.discourse.cloud:34567/v1',
    config: {
      type: 'vllm',
      model: 'deepseek-ai/DeepSeek-V4-Flash',
      vision_via: 'cdck_qwen',
      stall_guard: { enabled: true, shadow: true },
    },
    config_yaml:
      'type: vllm\nmodel: deepseek-ai/DeepSeek-V4-Flash\nvision_via: cdck_qwen\nstall_guard:\n  enabled: true\n  shadow: true',
    stripped: ['api_key', 'base_url', 'enabled'],
  });
  const saveSpy = vi.spyOn(api, 'updateProviderConfig').mockResolvedValue({
    revision: 5,
    config: { type: 'vllm', model: 'deepseek-ai/DeepSeek-V4-Flash', vision_via: 'cdck_qwen' },
    config_yaml:
      'type: vllm\nmodel: deepseek-ai/DeepSeek-V4-Flash\nvision_via: cdck_qwen\nstall_guard:\n  enabled: true\n  shadow: true',
  });
  const { context, refresh } = uiContext();
  const group: ProviderGroup = {
    family: 'inference',
    status: 'green',
    reason: '',
    id: 'cdck_deepseek',
    label: 'cdck_deepseek',
    routes: [deepseekRoute],
  };

  const { element: section, activate } = createProviderConfigSection(
    group,
    baseState(),
    api,
    context,
    false,
  );
  activate();
  document.body.append(section);

  await waitFor(() => expect(section.querySelector('.cc-form')).not.toBeNull());
  fireEvent.click(getByRole(section, 'button', { name: 'YAML' }));
  await waitFor(() =>
    expect(getByLabelText(section, 'Provider YAML')).toBeInstanceOf(HTMLTextAreaElement),
  );

  const textarea = getByLabelText(section, 'Provider YAML') as HTMLTextAreaElement;
  fireEvent.input(textarea, {
    target: { value: 'cdck_deepseek:\n  enabled: false\n  type: vllm\n  api_key: $(op-cache)\n' },
  });
  fireEvent.click(getByRole(section, 'button', { name: 'Clean pasted YAML' }));

  await waitFor(() => expect(parseSpy).toHaveBeenCalledTimes(1));
  expect(textarea.value).toContain('vision_via: cdck_qwen');
  expect(section.textContent).toContain('Stripped local-only fields: api_key, base_url, enabled');
  expect(section.textContent).toContain(
    'Stall guard settings were kept and will be offered to compatible approved clients.',
  );

  fireEvent.click(getByRole(section, 'button', { name: 'Save client config' }));
  await waitFor(() =>
    expect(saveSpy).toHaveBeenCalledWith(
      4,
      'cdck_deepseek',
      'type: vllm\nmodel: deepseek-ai/DeepSeek-V4-Flash\nvision_via: cdck_qwen\nstall_guard:\n  enabled: true\n  shadow: true',
    ),
  );
  expect(refresh).toHaveBeenCalledWith('route:cdck_deepseek');
});

it('renders static read-only view without interactive controls or extra API requests', () => {
  const api = new ProxyClient(vi.fn() as unknown as typeof fetch);
  const schemaSpy = vi.spyOn(api, 'providerConfigSchema');
  const validateSpy = vi.spyOn(api, 'validateProviderConfig');
  const { context } = uiContext();
  const group: ProviderGroup = {
    family: 'inference',
    status: 'green',
    reason: '',
    id: 'cdck_deepseek',
    label: 'cdck_deepseek',
    routes: [deepseekRoute],
    config: {
      type: 'vllm',
      model: 'CDCK/MoM',
      context_window: 300000,
      max_output_tokens: 30000,
      models: [
        {
          id: 'CDCK/MoM',
          alias: 'qwen-flash-next',
          reasoning_efforts: ['none', 'low', 'medium', 'xhigh'],
          default_reasoning_effort: 'xhigh',
          stall_guard: { enabled: true, threshold: 0.35 },
        },
      ],
      headers: { 'X-Discourse-AI-Site': 'secret-free-value' },
      stall_guard: { enabled: true, shadow: true },
    },
    config_yaml: 'type: vllm\nmodel: CDCK/MoM',
  };

  const { element: section, activate } = createProviderConfigSection(
    group,
    baseState({ mode: 'file' }),
    api,
    context,
    true,
  );
  activate();
  document.body.append(section);

  expect(schemaSpy).not.toHaveBeenCalled();
  expect(validateSpy).not.toHaveBeenCalled();
  expect(section.querySelectorAll('button, input, select, textarea')).toHaveLength(0);
  expect(section.querySelector('table')?.textContent).toContain('qwen-flash-next');
  expect(section.querySelector('table')?.textContent).toContain('none, low, medium, xhigh');
  expect(section.querySelector('table')?.textContent).toContain('300,000 ctx / 30,000 out');
  expect(section.textContent).toContain('Proxy only');
  expect(section.textContent).toContain('X-Discourse-AI-Site');
  expect(section.textContent).not.toContain('secret-free-value');
  expect(section.textContent).toContain('Provider mode: Shadow');
  expect(section.textContent).toContain('qwen-flash-next: On · threshold 0.35');
  expect(section.querySelector('pre code')?.textContent).toBe('type: vllm\nmodel: CDCK/MoM');
});

it('imports pasted term-llm YAML in routeForm and submits provider_config_yaml atomically', async () => {
  const api = new ProxyClient(vi.fn() as unknown as typeof fetch);
  vi.spyOn(api, 'parseProviderConfig').mockResolvedValue({
    name: 'cdck_deepseek',
    upstream: 'https://snorlax1b.dub2.discourse.cloud:34567/v1',
    config: { type: 'vllm', model: 'deepseek-ai/DeepSeek-V4-Flash' },
    config_yaml: 'type: vllm\nmodel: deepseek-ai/DeepSeek-V4-Flash',
    stripped: ['api_key', 'base_url', 'enabled'],
  });
  const configSpy = vi.spyOn(api, 'config').mockResolvedValue(undefined);
  const { context } = uiContext();
  const emptyState = baseState({ routes: [], providers: [] });

  const form = routeForm(emptyState, api, context, vi.fn());
  document.body.append(form);

  const yamlArea = getByLabelText(form, 'Provider YAML (optional)') as HTMLTextAreaElement;
  fireEvent.input(yamlArea, {
    target: {
      value:
        'cdck_deepseek:\n  type: vllm\n  base_url: https://snorlax1b.dub2.discourse.cloud:34567/v1\n',
    },
  });
  fireEvent.click(getByRole(form, 'button', { name: 'Import pasted term-llm YAML' }));

  await waitFor(() =>
    expect((getByLabelText(form, 'Name') as HTMLInputElement).value).toBe('cdck_deepseek'),
  );
  expect((getByLabelText(form, 'Local prefix') as HTMLInputElement).value).toBe('/cdck_deepseek/');
  expect((getByLabelText(form, 'Upstream base URL') as HTMLInputElement).value).toBe(
    'https://snorlax1b.dub2.discourse.cloud:34567/v1',
  );

  fireEvent.click(getByRole(form, 'button', { name: 'Save route' }));
  await waitFor(() => expect(configSpy).toHaveBeenCalledTimes(1));
  expect(configSpy).toHaveBeenCalledWith(
    emptyState,
    expect.arrayContaining([expect.objectContaining({ name: 'cdck_deepseek' })]),
    { cdck_deepseek: { label: 'cdck_deepseek' } },
    { cdck_deepseek: 'type: vllm\nmodel: deepseek-ai/DeepSeek-V4-Flash' },
  );
});

it('shows term-llm discovery snippet and vision_via hint when creating a client for a configured provider', async () => {
  const api = new ProxyClient(vi.fn() as unknown as typeof fetch);
  vi.spyOn(api, 'createProviderCaller').mockResolvedValue({
    caller: {
      id: 'c1',
      name: 'laptop',
      created: Date.now(),
      revoked: false,
      grants: ['cdck_deepseek'],
      created_by: '',
      external_id: '',
    },
    token: 'scoped-client-token-0123456789',
  });
  const { context } = uiContext();
  const group: ProviderGroup = {
    family: 'inference',
    status: 'green',
    reason: '',
    id: 'cdck_deepseek',
    label: 'cdck_deepseek',
    routes: [deepseekRoute],
    config: {
      type: 'vllm',
      model: 'deepseek-ai/DeepSeek-V4-Flash',
      vision_via: 'cdck_qwen',
    },
  };

  const view = providerAccess(group, baseState(), api, context);
  document.body.append(view);

  fireEvent.input(getByLabelText(view, 'Client name'), { target: { value: 'laptop' } });
  fireEvent.click(getByRole(view, 'button', { name: 'Create client' }));

  await waitFor(() =>
    expect(view.querySelector('pre code')?.textContent).not.toContain('providers:'),
  );
  expect(view.textContent).toContain('routes vision via cdck_qwen');
});
