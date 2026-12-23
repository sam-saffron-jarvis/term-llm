import type { ProxyProviderClientConfig } from '../src/api/proxy-client';
import { createKeyValueEditor } from './client-config-form-controls';
import { el, field } from './dom';

/** Keep model_map separate from the picker list: existing models can have their own overrides. */
export function bedrockMappings(
  config: ProxyProviderClientConfig,
  changed: () => void,
  creating = false,
) {
  const title = 'Bedrock model mappings';
  const editor = createKeyValueEditor({
    draft: config,
    path: 'model_map',
    label: title,
    initial: config.model_map,
    keyPlaceholder: 'Model name',
    valuePlaceholder: 'Model ID or ARN',
    addLabel: '+ Add model mapping',
    removeLabelPrefix: 'Remove model mapping',
    emptyKeyMessage: 'Enter a model name or remove the row.',
    requiredValueMessage: 'Enter a model ID or ARN.',
    duplicateKeyMessage: () => 'Model names must be unique.',
    onWrite(next) {
      if (next) config.model_map = next;
      else delete config.model_map;
    },
    onChange: changed,
  });
  const header = el('div', el('h3', title), editor.addButton);
  header.className = 'provider-section-header';
  const note = el(
    'p',
    'Map a name like dev-sonnet to a model ID or full inference profile ARN. ',
    creating
      ? 'Approved clients see these names in the model picker.'
      : 'To show a name in the picker, add it under Models too.',
  );
  note.className = 'provider-note';
  const element = el('div', header, editor.element, note);
  element.className = 'cc-section cc-bedrock';
  element.title = 'model_map';
  return { element, validate: editor.validate };
}

/** Seed picker models and defaults once, when the provider is first created. */
export function bedrockSetup() {
  const config: ProxyProviderClientConfig = {};
  const model = el('select');
  const fast = el('select');
  const defaults = el('div', field('Default model', model), field('Fast model', fast));
  defaults.className = 'cc-pair';
  defaults.hidden = true;
  const mappings = bedrockMappings(
    config,
    () => {
      const names = Object.keys(config.model_map ?? {});
      defaults.hidden = !names.length;
      for (const control of [model, fast]) {
        const previous = control.value;
        control.replaceChildren(...names.map((name) => new Option(name, name)));
        if (control === fast) control.prepend(new Option('Provider default', ''));
        if (names.includes(previous)) control.value = previous;
        else control.selectedIndex = 0;
      }
    },
    true,
  );
  mappings.element.append(defaults);
  return {
    element: mappings.element,
    client(region?: string): ProxyProviderClientConfig {
      const issue = mappings.validate();
      if (issue) {
        issue.focusTarget?.focus();
        throw new Error(issue.message);
      }
      if (!config.model_map) return { region };
      for (const [name, target] of Object.entries(config.model_map)) {
        const arnRegion = /^arn:[^:]+:bedrock:([^:]+):/.exec(target)?.[1];
        if (region && arnRegion && arnRegion !== region)
          throw new Error(
            `Use a ${region} ARN for ${name} or choose an AWS account in ${arnRegion}.`,
          );
      }
      return {
        region,
        model_map: config.model_map,
        models: Object.keys(config.model_map),
        model: model.value,
        ...(fast.value ? { fast_model: fast.value } : {}),
      };
    },
  };
}
