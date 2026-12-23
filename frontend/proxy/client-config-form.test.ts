import { afterEach, describe, expect, it, vi } from 'vitest';
import { fireEvent, getByLabelText, getByRole, within } from '@testing-library/preact';
import type {
  ProxyClientConfigSchema,
  ProxyProviderClientConfig,
  ProxyState,
} from '../src/api/proxy-client';
import type { UIContext } from './dom';
import type { ProviderGroup } from './provider-groups';
import { clientConfigForm } from './client-config-form';

function makeSchema(): ProxyClientConfigSchema {
  return {
    fields: [
      { path: 'type', scope: 'provider', kind: 'enum', category: 'Provider', primary: true },
      { path: 'model', scope: 'provider', kind: 'string', category: 'Provider', primary: true },
      {
        path: 'context_window',
        scope: 'provider',
        kind: 'int',
        category: 'Provider',
        primary: true,
        min: 0,
      },
      {
        path: 'max_output_tokens',
        scope: 'provider',
        kind: 'int',
        category: 'Provider',
        primary: true,
        min: 0,
      },
      {
        path: 'headers',
        scope: 'provider',
        kind: 'string_map',
        category: 'Headers',
        primary: true,
        proxy_only: true,
      },
      {
        path: 'stall_guard.enabled',
        scope: 'provider',
        kind: 'bool',
        category: 'Stall guard',
        primary: true,
        tristate: true,
      },
      {
        path: 'stall_guard.shadow',
        scope: 'provider',
        kind: 'bool',
        category: 'Stall guard',
        primary: true,
        tristate: true,
      },
      {
        path: 'stall_guard.threshold',
        scope: 'provider',
        kind: 'number',
        category: 'Stall guard',
        primary: true,
        min: 0,
        max: 1,
      },
      {
        path: 'stall_guard.max_nudges',
        scope: 'provider',
        kind: 'int',
        category: 'Stall guard',
        primary: true,
        min: 1,
        max: 3,
      },
      {
        path: 'vllm_thinking_param',
        scope: 'provider',
        kind: 'string',
        category: 'Reasoning',
      },
      { path: 'fast_model', scope: 'provider', kind: 'string', category: 'Models & routing' },
      {
        path: 'allowed_models',
        scope: 'provider',
        kind: 'string_list',
        category: 'Models & routing',
      },
      { path: 'model_map', scope: 'provider', kind: 'string_map', category: 'Models & routing' },
      { path: 'vision_via', scope: 'provider', kind: 'string', category: 'Models & routing' },
      {
        path: 'reasoning',
        scope: 'provider',
        kind: 'enum',
        category: 'Reasoning',
        values: ['auto', 'enabled', 'disabled'],
      },
      {
        path: 'thinking_summaries',
        scope: 'provider',
        kind: 'bool',
        category: 'Reasoning',
        tristate: true,
      },
      {
        path: 'responses.multi_agent.enabled',
        scope: 'provider',
        kind: 'bool',
        category: 'Responses',
      },
      {
        path: 'responses.prompt_cache.mode',
        scope: 'provider',
        kind: 'string',
        category: 'Responses',
      },
      {
        path: 'responses.prompt_cache.ttl',
        scope: 'provider',
        kind: 'string',
        category: 'Responses',
      },
      {
        path: 'min_p',
        scope: 'provider',
        kind: 'number',
        category: 'Sampling & local models',
        min: 0,
        max: 1,
      },
      { path: 'id', scope: 'model', kind: 'string', category: 'Model', primary: true },
      { path: 'alias', scope: 'model', kind: 'string', category: 'Model', primary: true },
      {
        path: 'reasoning_efforts',
        scope: 'model',
        kind: 'string_list',
        category: 'Model',
        primary: true,
      },
      {
        path: 'default_reasoning_effort',
        scope: 'model',
        kind: 'string',
        category: 'Model',
        primary: true,
      },
      {
        path: 'stall_guard.enabled',
        scope: 'model',
        kind: 'bool',
        category: 'Stall guard',
        primary: true,
        tristate: true,
      },
      {
        path: 'context_window',
        scope: 'model',
        kind: 'int',
        category: 'Model',
        min: 0,
      },
      {
        path: 'max_output_tokens',
        scope: 'model',
        kind: 'int',
        category: 'Model',
        min: 0,
      },
      { path: 'thinking_param', scope: 'model', kind: 'string', category: 'Model' },
      {
        path: 'parse_reasoning',
        scope: 'model',
        kind: 'bool',
        category: 'Model',
        tristate: true,
      },
      {
        path: 'include_reasoning',
        scope: 'model',
        kind: 'bool',
        category: 'Model',
        tristate: true,
      },
      { path: 'vision_via', scope: 'model', kind: 'string', category: 'Model' },
    ],
    limits: { models: 256, reasoning_efforts: 32, headers: 32 },
    effort_suggestions: ['none', 'minimal', 'low', 'medium', 'high', 'xhigh', 'max'],
    provider_types: ['vllm', 'openai', 'anthropic', 'openrouter', 'claude-bin', 'grok-bin'],
    own_loop_types: ['claude-bin', 'grok-bin', 'agy-bin'],
  };
}

function makeFixture(): ProxyProviderClientConfig {
  return {
    type: 'vllm',
    model: 'CDCK/MoM',
    models: [
      {
        id: 'CDCK/MoM',
        alias: 'qwen-flash-next',
        reasoning_efforts: ['none', 'low', 'medium', 'xhigh'],
        default_reasoning_effort: 'xhigh',
      },
    ],
    context_window: 300000,
    max_output_tokens: 30000,
    vllm_thinking_param: 'enable_thinking',
    headers: {
      'X-Discourse-AI-Site': 'sam',
    },
  };
}

function makeStateAndGroup(): { state: ProxyState; group: ProviderGroup } {
  const route = {
    name: 'cdck',
    provider: 'cdck',
    profile: 'vllm',
    serves: [],
    local_prefix: '/cdck/',
    upstream: 'https://vllm.example.invalid',
    enabled: true,
    allow_insecure_http: false,
    caller_auth: { header: 'Authorization', prefix: 'Bearer ' },
    set_headers: {},
  };
  const classifyRoute = {
    ...route,
    name: 'typesafe',
    provider: 'typesafe',
    profile: 'typesafe',
    serves: ['classify: typesafe'],
    local_prefix: '/typesafe/',
  };
  const state: ProxyState = {
    auth: 'bearer',
    mode: 'ui',
    revision: 1,
    defaults: { classify: 'typesafe' },
    routes: [route, classifyRoute],
    providers: [
      {
        id: 'cdck',
        label: 'Discourse AI',
        family: 'inference',
        status: 'green',
        reason: '',
        routes: ['cdck'],
      },
    ],
    secrets: [],
    callers: [
      {
        id: 'c1',
        name: 'laptop',
        created: 1,
        revoked: false,
        grants: ['cdck', 'typesafe'],
        created_by: '',
        external_id: '',
      },
    ],
    admin_keys: [],
    csrf: 'csrf',
  };
  const group: ProviderGroup = {
    id: 'cdck',
    label: 'Discourse AI',
    family: 'inference',
    status: 'green',
    reason: '',
    routes: [route],
  };
  return { state, group };
}

function makeContext(): { context: UIContext; announce: ReturnType<typeof vi.fn> } {
  const announce = vi.fn();
  const context: UIContext = {
    run: async (fn) => {
      await fn();
      return true;
    },
    refresh: vi.fn().mockResolvedValue(undefined),
    announce,
    toast: vi.fn(),
    navigate: vi.fn(),
    protectToken: vi.fn(),
  };
  return { context, announce };
}

afterEach(() => {
  document.body.innerHTML = '';
  vi.restoreAllMocks();
});

describe('clientConfigForm', () => {
  it('shows model_map on Bedrock routes without overwriting picker metadata', () => {
    const { state, group } = makeStateAndGroup();
    group.routes[0].profile = 'bedrock';
    const { context } = makeContext();
    const arn = 'arn:aws:bedrock:us-west-2:123456789012:application-inference-profile/example';
    const config: ProxyProviderClientConfig = {
      model: 'dev-sonnet',
      models: [{ id: 'dev-sonnet', context_window: 200000 }],
      model_map: { 'dev-sonnet': arn },
    };
    const handle = clientConfigForm({
      config,
      schema: makeSchema(),
      state,
      group,
      context,
      changed: vi.fn(),
    });
    document.body.append(handle.element);
    const view = within(handle.element);
    expect(view.getByLabelText('Model ID or ARN 1')).toHaveValue(arn);
    expect(handle.element.querySelector('.cc-advanced')).not.toHaveTextContent('model_map');
    fireEvent.click(view.getByRole('button', { name: '+ Add model mapping' }));
    fireEvent.input(view.getByLabelText('Model name 2'), { target: { value: 'dev-sonnet' } });
    fireEvent.input(view.getByLabelText('Model ID or ARN 2'), {
      target: { value: 'us.anthropic.claude-haiku-4-5-20251001-v1:0' },
    });
    expect(handle.validate()).toBe(false);
    expect(view.getByLabelText('Model name 2')).toHaveFocus();
    fireEvent.input(view.getByLabelText('Model name 2'), { target: { value: 'dev-haiku' } });
    expect(handle.validate()).toBe(true);
    expect(config.model_map).toEqual({
      'dev-sonnet': arn,
      'dev-haiku': 'us.anthropic.claude-haiku-4-5-20251001-v1:0',
    });
    expect(config.models).toEqual([{ id: 'dev-sonnet', context_window: 200000 }]);
    expect(config.model).toBe('dev-sonnet');
  });

  it('renders CDCK/MoM acceptance fixture accurately without mutating config on load', () => {
    const config = makeFixture();
    const snapshot = JSON.stringify(config);
    const { state, group } = makeStateAndGroup();
    const { context } = makeContext();
    const changed = vi.fn();

    const handle = clientConfigForm({
      config,
      schema: makeSchema(),
      state,
      group,
      context,
      changed,
    });
    document.body.append(handle.element);

    expect(handle.element.tagName).toBe('DIV');
    expect(handle.element.querySelector('form')).toBeNull();
    expect(changed).not.toHaveBeenCalled();
    expect(JSON.stringify(config)).toBe(snapshot);

    const basics = handle.element.querySelector('.cc-basics') as HTMLElement;
    expect((within(basics).getByLabelText('Provider type') as HTMLSelectElement).value).toBe(
      'vllm',
    );
    expect((within(basics).getByLabelText('Default model') as HTMLInputElement).value).toBe(
      'CDCK/MoM',
    );
    expect((within(basics).getByLabelText('Context window') as HTMLInputElement).value).toBe(
      '300000',
    );
    expect((within(basics).getByLabelText('Max output tokens') as HTMLInputElement).value).toBe(
      '30000',
    );
    expect(
      (getByLabelText(handle.element, 'vLLM thinking parameter') as HTMLInputElement).value,
    ).toBe('enable_thinking');

    const modelSummary = handle.element.querySelector('.cc-model > summary');
    expect(modelSummary?.textContent).toContain('qwen-flash-next');
    expect(modelSummary?.textContent).toContain('CDCK/MoM');
    expect(modelSummary?.textContent).toContain('Default');

    const chips = [...handle.element.querySelectorAll('.cc-chip')].map((chip) =>
      chip.firstChild?.textContent?.trim(),
    );
    expect(chips).toEqual(['none', 'low', 'medium', 'xhigh']);
    expect((getByLabelText(handle.element, 'Default effort') as HTMLSelectElement).value).toBe(
      'xhigh',
    );

    expect(handle.element.textContent).toContain('Proxy only');
    const headerName = getByLabelText(handle.element, 'Header name 1') as HTMLInputElement;
    const headerValue = getByLabelText(handle.element, 'Literal value 1') as HTMLInputElement;
    expect(headerName.value).toBe('X-Discourse-AI-Site');
    expect(headerValue.value).toBe('sam');

    const guardTag = handle.element.querySelector('.cc-guard .cc-tag');
    expect(guardTag?.textContent).toBe('Off');

    const advancedDetails = handle.element.querySelector<HTMLDetailsElement>('.cc-advanced');
    expect(advancedDetails?.open).toBe(false);
    expect(advancedDetails?.querySelector('.provider-tab-count')?.textContent).toBe('0');

    expect(handle.validate()).toBe(true);
    expect(JSON.stringify(config)).toBe(snapshot);
  });

  it('preserves unknown fields and unknown provider type across visual edits', () => {
    const config = {
      type: 'custom-future-provider',
      model: 'my-model',
      future_provider_flag: 'keep-me',
      responses: {
        future_nested: 42,
      },
    } as unknown as ProxyProviderClientConfig;

    const { state, group } = makeStateAndGroup();
    const { context } = makeContext();
    const changed = vi.fn();

    const handle = clientConfigForm({
      config,
      schema: makeSchema(),
      state,
      group,
      context,
      changed,
    });
    document.body.append(handle.element);

    const typeSelect = getByLabelText(handle.element, 'Provider type') as HTMLSelectElement;
    expect(typeSelect.value).toBe('custom-future-provider');

    const contextInput = getByLabelText(handle.element, 'Context window') as HTMLInputElement;
    fireEvent.input(contextInput, { target: { value: '128000' } });

    expect(changed).toHaveBeenCalledTimes(1);
    expect(config.context_window).toBe(128000);
    expect((config as Record<string, unknown>).future_provider_flag).toBe('keep-me');
    expect(
      ((config as Record<string, unknown>).responses as Record<string, unknown>).future_nested,
    ).toBe(42);
  });

  it('moves vllm_thinking_param between defaults and advanced when provider type changes', () => {
    const config: ProxyProviderClientConfig = { type: 'openai' };
    const { state, group } = makeStateAndGroup();
    const { context } = makeContext();
    const changed = vi.fn();

    const handle = clientConfigForm({
      config,
      schema: makeSchema(),
      state,
      group,
      context,
      changed,
    });
    document.body.append(handle.element);

    expect(handle.element.querySelector('input[name="vllm_thinking_param"]')).toBeNull();
    expect(handle.element.querySelector('.cc-catalog')?.textContent).toContain(
      'vllm_thinking_param',
    );

    const typeSelect = getByLabelText(handle.element, 'Provider type') as HTMLSelectElement;
    fireEvent.change(typeSelect, { target: { value: 'vllm' } });

    const vllmInput = getByLabelText(handle.element, 'vLLM thinking parameter') as HTMLInputElement;
    expect(vllmInput).toBeTruthy();
    expect(handle.element.querySelector('.cc-catalog')?.textContent).not.toContain(
      'vllm_thinking_param',
    );

    fireEvent.input(vllmInput, { target: { value: 'thinking' } });
    expect(config.vllm_thinking_param).toBe('thinking');

    // Because vllm_thinking_param is set, switching away from vllm keeps it visible in defaults.
    fireEvent.change(typeSelect, { target: { value: 'openai' } });
    expect(getByLabelText(handle.element, 'vLLM thinking parameter')).toBeTruthy();

    // Clearing it and switching type returns it to Advanced.
    fireEvent.input(vllmInput, { target: { value: '' } });
    expect(config.vllm_thinking_param).toBeUndefined();
    fireEvent.change(typeSelect, { target: { value: 'anthropic' } });
    expect(handle.element.querySelector('input[name="vllm_thinking_param"]')).toBeNull();
    expect(handle.element.querySelector('.cc-catalog')?.textContent).toContain(
      'vllm_thinking_param',
    );
  });

  it('searches, adds, edits, and prunes nested advanced settings', () => {
    const config: ProxyProviderClientConfig = {};
    const { state, group } = makeStateAndGroup();
    const { context } = makeContext();
    const changed = vi.fn();

    const handle = clientConfigForm({
      config,
      schema: makeSchema(),
      state,
      group,
      context,
      changed,
    });
    document.body.append(handle.element);

    const search = getByLabelText(handle.element, 'Find a setting') as HTMLInputElement;
    fireEvent.input(search, { target: { value: 'prompt cache' } });

    const addTtlBtn = getByRole(handle.element, 'button', { name: '+ responses.prompt_cache.ttl' });
    fireEvent.click(addTtlBtn);

    const ttlInput = getByLabelText(
      handle.element,
      'responses.prompt_cache.ttl',
    ) as HTMLInputElement;
    expect(document.activeElement).toBe(ttlInput);

    fireEvent.input(ttlInput, { target: { value: '24h' } });
    expect(config.responses?.prompt_cache?.ttl).toBe('24h');

    fireEvent.click(
      getByRole(handle.element, 'button', { name: 'Remove responses.prompt_cache.ttl' }),
    );
    expect(config.responses).toBeUndefined();
    expect(document.activeElement).toBe(search);
  });

  it('keeps unfinished header rows and invalid numbers across remounts without committing them', () => {
    const config = makeFixture();
    const original = structuredClone(config);
    const { state, group } = makeStateAndGroup();
    const { context } = makeContext();
    const mount = () =>
      clientConfigForm({ config, schema: makeSchema(), state, group, context, changed: vi.fn() });
    const { element } = mount();
    fireEvent.click(getByRole(element, 'button', { name: '+ Add header' }));
    fireEvent.input(getByLabelText(element, 'Literal value 2'), { target: { value: 'draft' } });
    fireEvent.input(element.querySelector('.cc-basics input[name=context_window]')!, {
      target: { value: '-10' },
    });
    expect(config).toEqual(original);
    const next = mount();
    expect(next.validate()).toBe(false);
    const number = next.element.querySelector<HTMLInputElement>(
      '.cc-basics input[name=context_window]',
    )!;
    expect(number.value).toBe('-10');
    fireEvent.input(number, { target: { value: '300000' } });
    expect(next.validate()).toBe(false);
    fireEvent.input(getByLabelText(next.element, 'Header name 2'), { target: { value: 'X-Site' } });
    expect(next.validate()).toBe(true);
    expect(config.headers?.['X-Site']).toBe('draft');
  });

  it('validate() blocks invalid numbers, duplicate headers, and opens collapsed stall guard on error', () => {
    const config = makeFixture();
    const { state, group } = makeStateAndGroup();
    const { context, announce } = makeContext();
    const changed = vi.fn();

    const handle = clientConfigForm({
      config,
      schema: makeSchema(),
      state,
      group,
      context,
      changed,
    });
    document.body.append(handle.element);

    // 1. Add duplicate header (case-insensitive)
    fireEvent.click(getByRole(handle.element, 'button', { name: '+ Add header' }));
    const dupHeaderName = getByLabelText(handle.element, 'Header name 2') as HTMLInputElement;
    fireEvent.input(dupHeaderName, { target: { value: 'x-discourse-ai-site' } });

    expect(handle.validate()).toBe(false);
    expect(handle.element.querySelector('.cc-error')?.textContent).toContain('Duplicate header');
    expect(announce).toHaveBeenCalled();
    expect(document.activeElement).toBe(dupHeaderName);

    // Fix by removing duplicate row
    fireEvent.click(
      getByRole(handle.element, 'button', { name: 'Remove header x-discourse-ai-site' }),
    );
    expect(handle.validate()).toBe(true);

    // 2. Enter invalid stall guard threshold, collapse panel, then validate() should re-open and focus
    const guardSection = handle.element.querySelector('.cc-guard') as HTMLElement;
    const toggleBtn = within(guardSection).getByRole('button', { name: 'Configure' });
    fireEvent.click(toggleBtn);
    const thresholdInput = getByLabelText(guardSection, 'Completion threshold') as HTMLInputElement;
    fireEvent.input(thresholdInput, { target: { value: '1.8' } });
    fireEvent.click(within(guardSection).getByRole('button', { name: 'Done' }));
    expect((guardSection.querySelector('.cc-guard-panel') as HTMLElement).hidden).toBe(true);

    expect(handle.validate()).toBe(false);
    expect((guardSection.querySelector('.cc-guard-panel') as HTMLElement).hidden).toBe(false);
    expect(document.activeElement).toBe(thresholdInput);
    expect(handle.element.querySelector('.cc-error')?.textContent).toContain('at most 1');
  });

  it('handles zero-model free-text default model and syncs model list with stall guard', () => {
    const config: ProxyProviderClientConfig = { model: 'custom/free-text-model' };
    const { state, group } = makeStateAndGroup();
    const { context } = makeContext();
    const changed = vi.fn();

    const handle = clientConfigForm({
      config,
      schema: makeSchema(),
      state,
      group,
      context,
      changed,
    });
    document.body.append(handle.element);

    expect(handle.element.textContent).toContain('No model list supplied');
    expect(handle.validate()).toBe(true);
    expect(config.model).toBe('custom/free-text-model');

    fireEvent.click(getByRole(handle.element, 'button', { name: '+ Add model' }));
    const idInput = getByLabelText(handle.element, 'Model ID') as HTMLInputElement;
    fireEvent.input(idInput, { target: { value: 'added-model' } });

    const guardSection = handle.element.querySelector('.cc-guard') as HTMLElement;
    expect(guardSection.textContent).toContain('added-model');
  });
});
