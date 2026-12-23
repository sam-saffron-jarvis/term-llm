import './client-config.css';
import { el, field, input, select } from './dom';
import { bedrockMappings } from './bedrock';
import { renderAdvancedSection } from './client-config-form-advanced';
import { createNumberControl } from './client-config-form-controls';
import { renderHeadersSection } from './client-config-form-headers';
import { renderModelsSection } from './client-config-form-models';
import { renderStallGuardSection } from './client-config-form-stall-guard';
import {
  asRecord,
  findSchemaField,
  getPath,
  nextUniqueId,
  safeDeleteOwn,
  safeSetOwn,
  type ClientConfigFormHandle,
  type ClientConfigFormOptions,
  type ValidationIssue,
} from './client-config-form-types';

export type { ClientConfigFormHandle, ClientConfigFormOptions };

const VLLM_THINKING_SUGGESTIONS = ['enable_thinking', 'thinking'] as const;

function openAncestorDisclosures(root: HTMLElement, target: HTMLElement | undefined): void {
  let cursor: HTMLElement | null = target ?? null;
  while (cursor && cursor !== root) {
    if (cursor instanceof HTMLDetailsElement) {
      cursor.open = true;
    }
    cursor = cursor.parentElement;
  }
}

export function clientConfigForm(opts: ClientConfigFormOptions): ClientConfigFormHandle {
  const { config, schema, state, group, context } = opts;
  const record = asRecord(config);

  const root = el('div');
  root.className = 'cc-form';

  const errorBanner = el('p');
  errorBanner.className = 'cc-error';
  errorBanner.setAttribute('role', 'alert');
  errorBanner.setAttribute('aria-live', 'assertive');

  function clearError(): void {
    errorBanner.textContent = '';
  }

  function reportInlineError(message: string): void {
    errorBanner.textContent = message;
  }

  function handleChanged(): void {
    clearError();
    opts.changed();
  }

  // Provider defaults: type, default model, context_window, max_output_tokens
  const initialType = typeof config.type === 'string' ? config.type : '';
  const typeOptions: [string, string][] = [
    ['', 'From route'],
    ...schema.provider_types.map((value): [string, string] => [value, value]),
  ];
  if (initialType && !schema.provider_types.includes(initialType)) {
    typeOptions.push([initialType, initialType]);
  }
  const typeSelect = select(typeOptions, initialType);
  typeSelect.name = 'type';

  const modelSuggestionsId = nextUniqueId('cc-model-suggestions');
  const modelDatalist = el('datalist');
  modelDatalist.id = modelSuggestionsId;

  const defaultModelInput = input(typeof config.model === 'string' ? config.model : '', 'text');
  defaultModelInput.name = 'model';
  defaultModelInput.spellcheck = false;
  defaultModelInput.placeholder = 'Provider default';
  defaultModelInput.setAttribute('list', modelSuggestionsId);

  function refreshModelSuggestions(): void {
    const names = new Set<string>(mappings ? Object.keys(config.model_map ?? {}) : []);
    for (const entry of config.models ?? []) {
      if (typeof entry === 'string') {
        if (entry.trim()) names.add(entry.trim());
      } else {
        if (typeof entry.id === 'string' && entry.id.trim()) names.add(entry.id.trim());
        if (typeof entry.alias === 'string' && entry.alias.trim()) names.add(entry.alias.trim());
      }
    }
    modelDatalist.replaceChildren(...[...names].map((value) => el('option', value)));
  }

  const contextFieldSpec = findSchemaField(schema, 'provider', 'context_window');
  const maxOutputFieldSpec = findSchemaField(schema, 'provider', 'max_output_tokens');

  const contextControl = createNumberControl({
    draft: config,
    label: 'Context window',
    name: 'context_window',
    kind: 'int',
    value: config.context_window,
    placeholder: 'Auto',
    min: contextFieldSpec?.min ?? 0,
    max: contextFieldSpec?.max,
    onWrite: (value) => {
      if (value === undefined) delete config.context_window;
      else config.context_window = value;
      modelsSection.syncProviderPlaceholders();
    },
    onChange: handleChanged,
  });

  const maxOutputControl = createNumberControl({
    draft: config,
    label: 'Max output tokens',
    name: 'max_output_tokens',
    kind: 'int',
    value: config.max_output_tokens,
    placeholder: 'Auto',
    min: maxOutputFieldSpec?.min ?? 0,
    max: maxOutputFieldSpec?.max,
    onWrite: (value) => {
      if (value === undefined) delete config.max_output_tokens;
      else config.max_output_tokens = value;
      modelsSection.syncProviderPlaceholders();
    },
    onChange: handleChanged,
  });

  const typeField = field('Provider type', typeSelect);
  typeField.title = 'type';
  const defaultModelField = field('Default model', defaultModelInput);
  defaultModelField.title = 'model';
  const contextField = field('Context window', contextControl.input);
  contextField.title = 'context_window';
  const maxOutputField = field('Max output tokens', maxOutputControl.input);
  maxOutputField.title = 'max_output_tokens';

  const basicsGrid = el('div', typeField, defaultModelField, contextField, maxOutputField);
  basicsGrid.className = 'cc-basics';

  // Conditional vllm_thinking_param row in Provider defaults
  let vllmShownInDefaults =
    config.type === 'vllm' || getPath(record, 'vllm_thinking_param') !== undefined;

  const vllmSuggestionsId = nextUniqueId('cc-vllm-thinking');
  const vllmDatalist = el('datalist');
  vllmDatalist.id = vllmSuggestionsId;
  for (const suggestion of VLLM_THINKING_SUGGESTIONS) {
    vllmDatalist.append(el('option', suggestion));
  }

  const specificsContainer = el('div');
  specificsContainer.className = 'cc-specifics';

  function renderSpecifics(): void {
    specificsContainer.replaceChildren();
    if (!vllmShownInDefaults) return;

    const currentValue = getPath(record, 'vllm_thinking_param');
    const vllmInput = input(typeof currentValue === 'string' ? currentValue : '', 'text');
    vllmInput.id = nextUniqueId('cc-vllm-input');
    vllmInput.name = 'vllm_thinking_param';
    vllmInput.placeholder = 'Auto';
    vllmInput.spellcheck = false;
    vllmInput.setAttribute('list', vllmSuggestionsId);
    vllmInput.addEventListener('input', () => {
      const next = vllmInput.value.trim();
      if (next === '') safeDeleteOwn(record, 'vllm_thinking_param');
      else safeSetOwn(record, 'vllm_thinking_param', next);
      handleChanged();
    });

    const vllmLabel = el('label', 'vLLM thinking parameter');
    vllmLabel.htmlFor = vllmInput.id;
    const keyCode = el('code', 'vllm_thinking_param');
    keyCode.className = 'cc-key';

    const row = el('div', vllmLabel, vllmInput, keyCode);
    row.className = 'cc-inline';
    specificsContainer.append(row);
  }

  // Child sections
  const modelsSection = renderModelsSection({
    config,
    schema,
    context,
    changed: handleChanged,
    onModelsChanged: () => {
      refreshModelSuggestions();
      stallGuardSection.syncModels();
    },
    onDefaultModelChanged: (nextModel) => {
      defaultModelInput.value = nextModel;
    },
    reportInlineError,
  });

  const headersSection = renderHeadersSection({
    config,
    schema,
    context,
    changed: handleChanged,
    reportInlineError,
  });

  const stallGuardSection = renderStallGuardSection({
    config,
    schema,
    state,
    group,
    context,
    changed: handleChanged,
  });

  // Promote model_map for Bedrock routes even when the type is inherited.
  const mapField = group.routes.some((route) => route.profile === 'bedrock')
    ? findSchemaField(schema, 'provider', 'model_map')
    : undefined;
  const mappings = mapField
    ? bedrockMappings(config, () => {
        refreshModelSuggestions();
        handleChanged();
      })
    : undefined;
  const advancedSection = renderAdvancedSection({
    config,
    schema: mapField
      ? { ...schema, fields: schema.fields.filter((item) => item !== mapField) }
      : schema,
    isVllmInDefaults: () => vllmShownInDefaults,
    changed: handleChanged,
  });

  typeSelect.addEventListener('change', () => {
    if (!typeSelect.value) delete config.type;
    else config.type = typeSelect.value;

    const shouldShowVllm =
      config.type === 'vllm' || getPath(record, 'vllm_thinking_param') !== undefined;
    if (shouldShowVllm !== vllmShownInDefaults) {
      vllmShownInDefaults = shouldShowVllm;
      renderSpecifics();
      advancedSection.syncVllmVisibility();
    }
    stallGuardSection.syncProviderType();
    handleChanged();
  });

  defaultModelInput.addEventListener('input', () => {
    const next = defaultModelInput.value.trim();
    if (next === '') delete config.model;
    else config.model = next;
    modelsSection.syncDefaultModel();
    handleChanged();
  });

  refreshModelSuggestions();
  renderSpecifics();

  root.append(
    basicsGrid,
    specificsContainer,
    ...(mappings ? [mappings.element] : []),
    modelsSection.element,
    headersSection.element,
    stallGuardSection.element,
    advancedSection.element,
    errorBanner,
    modelDatalist,
    vllmDatalist,
  );

  function validate(): boolean {
    const checks: Array<() => ValidationIssue | null> = [
      contextControl.validate,
      maxOutputControl.validate,
      ...(mappings ? [mappings.validate] : []),
      modelsSection.validate,
      headersSection.validate,
      stallGuardSection.validate,
      advancedSection.validate,
    ];

    for (const checkFn of checks) {
      const issue = checkFn();
      if (issue) {
        openAncestorDisclosures(root, issue.focusTarget);
        reportInlineError(issue.message);
        context.announce(issue.message);
        issue.focusTarget?.focus();
        issue.focusTarget?.scrollIntoView?.({ block: 'nearest' });
        return false;
      }
    }

    clearError();
    return true;
  }

  return {
    element: root,
    validate,
  };
}
