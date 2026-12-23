import type { ProxyPreset, ProxyRoute, ProxyState } from '../src/api/proxy-client';
import { button, card, el, registerViewCleanup } from './dom';
import { providerFamilies } from './provider-groups';

const mcpChoice: ProxyPreset = {
  id: 'mcp',
  label: 'Remote MCP server',
  family: 'mcp',
  upstream: '',
  auth: { header: 'Authorization', prefix: 'Bearer ' },
  note: 'Connect by URL',
};

const relayChoice: ProxyPreset = {
  id: 'relay',
  label: 'Relay to an HTTPS API',
  family: 'relay',
  upstream: '',
  auth: { header: 'Authorization', prefix: 'Bearer ' },
  note: 'Hold a key for any service. Clients get their own revocable token; the proxy swaps it for your key on the way to one fixed host, for the requests you allow.',
};

const featured = ['claude-bin', 'chatgpt'];

export const embeddingModelHint =
  'Clients use this model unless they set their own. Changing it later means stored vectors must be rebuilt.';

/** A blank profile has no default endpoint, so the operator must supply the root. */
export function presetUpstreamHint(preset: ProxyPreset): string {
  if (preset.account_kind === 'aws-sigv4')
    return 'The AWS account’s region fills in this URL. Do not append a path or ARN.';
  if (preset.named_embedding)
    return 'Include the version prefix, such as https://tei.example.com/v1, but not /embeddings. srv:// URLs work too.';
  if (preset.family !== 'classification' || preset.upstream) return '';
  return 'Enter the full Workers AI run root (ending in /ai/run) or AI Gateway Workers AI root (ending in /workers-ai), with the account and gateway IDs filled in. Do not append the model path.';
}

export function matchRoutePreset(route: ProxyRoute, state: ProxyState): ProxyPreset | undefined {
  return state.presets?.find((preset) => preset.id === route.profile);
}

function inferenceGroup(preset: ProxyPreset): string {
  if (preset.billing === 'plan') return 'Subscriptions';
  if (preset.billing === 'local' || ['vllm', 'openai-compatible'].includes(preset.id))
    return 'Self-hosted';
  return 'API keys';
}

const hints: Record<string, string> = {
  'claude-bin': 'Sign in once, then add devices',
  'agy-bin': 'Personal subscriptions only · Sign in once on Linux',
  chatgpt: 'Includes dictation, embeddings and live',
  gemini: 'Includes Live',
  'opencode-go': 'Chat, Messages and Gemini',
  bedrock: 'AWS keys and model ARNs',
  elevenlabs: 'Speech and music',
  flux: 'Images',
  mistral: 'Transcription',
  jina: 'Embeddings',
  voyage: 'Embeddings',
  'openai-embeddings': 'TEI, vLLM or LiteLLM',
  typesafe: 'Jev classification',
  'openai-decisions': 'Separate from OpenAI chat',
  'cloudflare-clef': 'Workers AI or Gateway root',
};

function presetHint(preset: ProxyPreset): string {
  if (preset.family === 'relay' || preset.family === 'mcp') return preset.note ?? '';
  if (hints[preset.id]) return hints[preset.id];
  if (preset.family !== 'inference' || inferenceGroup(preset) !== 'Self-hosted') return '';
  return preset.upstream ? new URL(preset.upstream).host : 'Your server URL';
}

const marks: Record<string, string> = {
  chatgpt: 'GP',
  openai: 'OA',
  openrouter: 'OR',
  gemini: 'GE',
  'openai-compatible': '{}',
  'openai-embeddings': '{}',
  elevenlabs: '11',
  typesafe: 'TS',
  'openai-decisions': 'OD',
  'cloudflare-clef': 'CF',
  mcp: 'MC',
  relay: 'RT',
};

function initials(label: string): string {
  const words = label.split(/[\s-]+/).filter(Boolean);
  return (words.length > 1 ? words[0][0] + words[1][0] : label.slice(0, 2)).toUpperCase();
}

export interface RoutePresetPickerOptions {
  initialQuery?: string;
  onQueryChange?: (query: string) => void;
}

let familySequence = 0;

export function routePresetPicker(
  presets: ProxyPreset[],
  choose: (preset?: ProxyPreset) => void,
  close: () => void,
  options: RoutePresetPickerOptions = {},
): HTMLElement {
  // Companions are created with their parent, never chosen on their own.
  const companions = new Set(presets.flatMap((preset) => preset.companions ?? []));
  const offered = [...presets, mcpChoice, relayChoice]
    .filter((preset) => !companions.has(preset.id))
    .map((preset, index) => ({ preset, rank: featured.indexOf(preset.id) >>> 0, index }))
    .sort((a, b) => a.rank - b.rank || a.index - b.index)
    .map(({ preset }) => preset);

  const search = el('input');
  search.type = 'search';
  search.className = 'route-picker-search';
  search.placeholder = 'Search providers';
  search.setAttribute('aria-label', 'Search providers');
  search.autocomplete = 'off';
  search.value = options.initialQuery ?? '';

  const compactMedia =
    typeof window.matchMedia === 'function' ? window.matchMedia('(max-width: 739px)') : undefined;

  interface ChoiceEntry {
    node: HTMLButtonElement;
    text: string;
  }
  interface FamilyEntry {
    section: HTMLElement;
    body: HTMLElement;
    toggle: HTMLButtonElement;
    count: HTMLSpanElement;
    subgroups: { node: HTMLElement; choices: ChoiceEntry[] }[];
    open: boolean;
  }

  const allChoices: ChoiceEntry[] = [];
  const families: FamilyEntry[] = [];

  function choicesFor(candidates: ProxyPreset[], familyTitle: string, title?: string) {
    const entries: ChoiceEntry[] = candidates.map((preset) => {
      const { label } = preset;
      const mark = el('span', marks[preset.id] ?? initials(label));
      mark.className = 'route-preset-mark';
      mark.setAttribute('aria-hidden', 'true');
      const name = el('span', label);
      name.className = 'route-preset-name';
      const control = button('', () => choose(preset));
      control.className = 'route-preset-choice';
      control.setAttribute('aria-label', label);
      const hint = presetHint(preset);
      if (hint) control.title = hint;
      control.append(mark, name);
      if (hint) {
        const description = el('small', hint);
        control.append(description);
        if (preset.family === 'relay') {
          description.id = 'route-relay-preset-description';
          control.setAttribute('aria-describedby', description.id);
          control.classList.add('route-preset-relay');
        }
      }
      const extraTerms =
        preset.family === 'mcp' ? 'model context protocol oauth streamable http url' : '';
      const entry: ChoiceEntry = {
        node: control,
        text: `${familyTitle} ${label} ${preset.id} ${hint} ${extraTerms}`.toLowerCase(),
      };
      allChoices.push(entry);
      return entry;
    });
    if (!entries.length) return undefined;
    const node = el(
      'div',
      ...(title ? [el('h4', title)] : []),
      ...entries.map((entry) => entry.node),
    );
    node.className = 'route-preset-group';
    return { node, choices: entries };
  }

  for (const [family, title] of providerFamilies) {
    const candidates = offered.filter((preset) => preset.family === family);
    if (!candidates.length) continue;
    const rawGroups =
      family === 'inference'
        ? ['Subscriptions', 'API keys', 'Self-hosted'].map((group) =>
            choicesFor(
              candidates.filter((preset) => inferenceGroup(preset) === group),
              title,
              group,
            ),
          )
        : [choicesFor(candidates, title)];
    const subgroups = rawGroups.filter((group): group is NonNullable<typeof group> => !!group);
    if (!subgroups.length) continue;

    const bodyId = `route-preset-family-body-${++familySequence}`;
    const heading = el('h3', title);
    const count = el('span');
    count.className = 'route-preset-family-count';
    const chevron = el('span', '›');
    chevron.className = 'route-preset-family-chevron';
    chevron.setAttribute('aria-hidden', 'true');
    const toggle = button('', () => {
      entry.open = toggle.getAttribute('aria-expanded') !== 'true';
      if (search.value.trim()) {
        body.hidden = !entry.open;
        toggle.setAttribute('aria-expanded', String(entry.open));
      } else {
        applySearch();
      }
    });
    toggle.className = 'route-preset-family-toggle';
    toggle.setAttribute('aria-controls', bodyId);
    toggle.append(el('span', title), count, chevron);

    const body = el('div', ...subgroups.map((group) => group.node));
    body.className = 'route-preset-family-body';
    body.id = bodyId;

    const section = el('section', heading, toggle, body);
    section.className = 'route-preset-family';
    section.dataset.family = family;
    section.setAttribute('aria-label', title);

    const entry: FamilyEntry = {
      section,
      body,
      toggle,
      count,
      subgroups,
      open: family === 'mcp',
    };
    families.push(entry);
  }

  const grid = el('div', ...families.map((entry) => entry.section));
  grid.className = 'route-preset-groups';

  const matchesStatus = el('div');
  matchesStatus.className = 'visually-hidden';
  matchesStatus.setAttribute('role', 'status');

  const clearSearch = button('Clear search', () => {
    search.value = '';
    options.onQueryChange?.('');
    applySearch();
    search.focus();
  });
  clearSearch.className = 'route-preset-clear';
  const empty = el(
    'p',
    'No matching providers. Use a custom endpoint instead or ',
    clearSearch,
    '.',
  );
  empty.className = 'route-preset-empty';
  empty.hidden = true;

  function layoutFamilies() {
    const visible = families.filter((entry) => !entry.section.hidden);
    grid.classList.toggle('single', visible.length === 1);
    const compact = compactMedia?.matches ?? false;
    if (compact) {
      for (const entry of visible) entry.section.style.gridRowEnd = '';
      return;
    }
    const rowStep = 2;
    const rowGap = 14;
    const spans = visible.map((entry) => {
      const height = entry.section.getBoundingClientRect().height;
      return height > 0 ? Math.ceil((height + rowGap) / rowStep) : 0;
    });
    visible.forEach((entry, index) => {
      entry.section.style.gridRowEnd = spans[index] ? `span ${spans[index]}` : '';
    });
  }

  function applySearch() {
    const query = search.value.trim().toLowerCase();
    const compact = compactMedia?.matches ?? false;
    let totalMatches = 0;
    for (const family of families) {
      let count = 0;
      for (const group of family.subgroups) {
        let groupMatches = 0;
        for (const choice of group.choices) {
          const hidden = !!query && !choice.text.includes(query);
          choice.node.hidden = hidden;
          if (!hidden) groupMatches++;
        }
        group.node.hidden = groupMatches === 0;
        count += groupMatches;
      }
      family.section.hidden = count === 0;
      family.count.textContent = String(count);
      const expanded = !compact || !!query || family.open;
      family.body.hidden = !expanded;
      family.toggle.setAttribute('aria-expanded', String(expanded));
      totalMatches += count;
    }
    empty.hidden = totalMatches > 0;
    matchesStatus.textContent = query
      ? totalMatches
        ? `${totalMatches} matching ${totalMatches === 1 ? 'provider' : 'providers'}`
        : 'No matching providers'
      : '';
    layoutFamilies();
  }

  search.addEventListener('input', () => {
    options.onQueryChange?.(search.value);
    applySearch();
  });
  search.addEventListener('keydown', (event) => {
    if (event.key === 'Enter') {
      event.preventDefault();
      allChoices.find((choice) => !choice.node.hidden)?.node.click();
    } else if (event.key === 'Escape') {
      event.preventDefault();
      close();
    }
  });

  const custom = button('Custom endpoint', () => choose());
  custom.className = 'route-preset-custom';
  const footer = el('div', el('span', 'Not listed?'), custom);
  footer.className = 'route-picker-footer';
  const picker = card('Add a provider', matchesStatus, grid, empty, footer);
  picker.classList.add('route-picker');
  const heading = picker.querySelector('h2')!;
  const header = el('div');
  header.className = 'route-picker-header';
  heading.replaceWith(header);
  header.append(heading, search, button('Cancel', close));

  const observer =
    typeof ResizeObserver !== 'undefined'
      ? new ResizeObserver(() => {
          if (!grid.isConnected) {
            observer?.disconnect();
            return;
          }
          layoutFamilies();
        })
      : undefined;
  for (const family of families) observer?.observe(family.section);

  const onMediaChange = () => {
    if (!grid.isConnected) {
      compactMedia?.removeEventListener('change', onMediaChange);
      return;
    }
    applySearch();
  };
  compactMedia?.addEventListener('change', onMediaChange);

  registerViewCleanup(picker, () => {
    observer?.disconnect();
    compactMedia?.removeEventListener('change', onMediaChange);
  });

  applySearch();
  return picker;
}
