import { pendingFields, type MapRowState } from './client-config-pending';
import { check, el, field, input, select } from './dom';
import {
  deletePath,
  getPath,
  isPlainObject,
  makeRemoveButton,
  makeSmallButton,
  nextUniqueId,
  ownKeys,
  safeSetOwn,
  setPath,
  type DynamicRecord,
  type ProxyClientConfigField,
  type ValidationIssue,
} from './client-config-form-types';

export interface ControlHandle {
  element: HTMLElement;
  validate: () => ValidationIssue | null;
  syncPlaceholder?: (placeholder: string) => void;
}

export interface SchemaControlOptions {
  draft?: object;
  path?: string;
  field: ProxyClientConfigField;
  label: string;
  read: () => unknown;
  write: (value: unknown) => void;
  placeholder?: string;
  emptyOptionLabel?: string;
  onChange: () => void;
}

export function validateNumberInput(
  control: HTMLInputElement,
  label: string,
  kind: 'int' | 'number',
  min?: number,
  max?: number,
): ValidationIssue | null {
  if (control.disabled) return null;
  if (control.validity.badInput || control.validity.customError) {
    return { message: `Enter a valid number for ${label}.`, focusTarget: control };
  }
  const raw = control.value.trim();
  if (raw === '') return null;
  const parsed = Number(raw);
  if (!Number.isFinite(parsed)) {
    return { message: `Enter a valid number for ${label}.`, focusTarget: control };
  }
  if (kind === 'int' && !Number.isSafeInteger(parsed)) {
    return { message: `${label} must be a whole number.`, focusTarget: control };
  }
  if (min !== undefined && parsed < min) {
    return { message: `${label} must be at least ${min}.`, focusTarget: control };
  }
  if (max !== undefined && parsed > max) {
    return { message: `${label} must be at most ${max}.`, focusTarget: control };
  }
  return null;
}

export function createNumberControl(opts: {
  draft?: object;
  path?: string;
  label: string;
  name: string;
  kind: 'int' | 'number';
  value: unknown;
  placeholder: string;
  min?: number;
  max?: number;
  disabled?: boolean;
  ariaLabel?: string;
  onWrite: (value: number | undefined) => void;
  onChange: () => void;
}): {
  input: HTMLInputElement;
  validate: () => ValidationIssue | null;
} {
  const textValue =
    typeof opts.value === 'number' && Number.isFinite(opts.value) ? String(opts.value) : '';
  const key = opts.path ?? opts.name;
  const pending = opts.draft && pendingFields(opts.draft);
  const raw = pending?.get(key);
  const node = input(typeof raw === 'string' ? raw : textValue, 'number');
  if (typeof raw === 'string') {
    node.setAttribute('aria-invalid', 'true');
    // A browser hides the text of a partial number (e.g. '-'). Require a
    // correction rather than treating the remounted, empty input as a clear.
    if (raw === '') node.setCustomValidity('Enter a valid number.');
  }
  node.name = opts.name;
  node.placeholder = opts.placeholder;
  node.step = opts.kind === 'int' ? '1' : 'any';
  if (opts.min !== undefined) node.min = String(opts.min);
  if (opts.max !== undefined) node.max = String(opts.max);
  if (opts.disabled) node.disabled = true;
  if (opts.ariaLabel) node.setAttribute('aria-label', opts.ariaLabel);

  const validate = () => validateNumberInput(node, opts.label, opts.kind, opts.min, opts.max);

  node.addEventListener('input', () => {
    node.setCustomValidity('');
    const issue = validate();
    if (issue) {
      pending?.set(key, node.value);
      node.setAttribute('aria-invalid', 'true');
      opts.onChange();
      return;
    }
    pending?.delete(key);
    node.removeAttribute('aria-invalid');
    const raw = node.value.trim();
    opts.onWrite(raw === '' ? undefined : Number(raw));
    opts.onChange();
  });

  return { input: node, validate };
}

export interface MapEditorOptions {
  draft?: object;
  path?: string;
  label: string;
  initial: DynamicRecord | undefined;
  keyPlaceholder: string;
  valuePlaceholder: string;
  addLabel: string;
  removeLabelPrefix: string;
  emptyKeyMessage?: string;
  /** Require and trim values, showing this message for a blank entry. */
  requiredValueMessage?: string;
  duplicateKeyMessage?: (key: string) => string;
  caseInsensitiveKeys?: boolean;
  maxEntries?: number;
  onLimitExceeded?: (limit: number) => void;
  onWrite: (next: Record<string, string> | undefined) => void;
  onChange: () => void;
}

export interface MapEditorHandle {
  element: HTMLElement;
  addButton: HTMLButtonElement;
  validate: () => ValidationIssue | null;
  rowCount: () => number;
}

export function createKeyValueEditor(opts: MapEditorOptions): MapEditorHandle {
  const pending = opts.draft && pendingFields(opts.draft);
  const path = opts.path ?? opts.label;
  const saved = pending?.get(path);
  const rows: MapRowState[] = Array.isArray(saved) ? structuredClone(saved) : [];
  if (!rows.length && isPlainObject(opts.initial)) {
    for (const key of ownKeys(opts.initial)) {
      const rawValue = opts.initial[key];
      rows.push({ key, value: typeof rawValue === 'string' ? rawValue : String(rawValue ?? '') });
    }
  }

  const container = el('div');
  container.className = 'cc-map-rows';

  let rowInputs: Array<{ keyInput: HTMLInputElement; valueInput: HTMLInputElement }> = [];

  function normalizeKey(raw: string): string {
    const trimmed = raw.trim();
    return opts.caseInsensitiveKeys ? trimmed.toLowerCase() : trimmed;
  }

  function validateRows(): ValidationIssue | null {
    const seen = new Map<string, number>();
    let firstIssue: ValidationIssue | null = null;
    for (let i = 0; i < rows.length; i++) {
      const pair = rows[i];
      const controls = rowInputs[i];
      const trimmedKey = pair.key.trim();
      const norm = normalizeKey(pair.key);
      let rowInvalid = false;

      if (!trimmedKey) {
        rowInvalid = true;
        if (!firstIssue) {
          firstIssue = {
            message:
              opts.emptyKeyMessage ?? `Enter a key for ${opts.label} or remove the empty row.`,
            focusTarget: controls?.keyInput,
          };
        }
      } else if (seen.has(norm)) {
        rowInvalid = true;
        if (!firstIssue) {
          firstIssue = {
            message: opts.duplicateKeyMessage
              ? opts.duplicateKeyMessage(trimmedKey)
              : `Duplicate key "${trimmedKey}" in ${opts.label}.`,
            focusTarget: controls?.keyInput,
          };
        }
      } else {
        seen.set(norm, i);
      }

      if (opts.requiredValueMessage && !pair.value.trim()) {
        controls?.valueInput.setAttribute('aria-invalid', 'true');
        firstIssue ??= { message: opts.requiredValueMessage, focusTarget: controls?.valueInput };
      } else controls?.valueInput.removeAttribute('aria-invalid');
      if (controls) {
        if (rowInvalid) controls.keyInput.setAttribute('aria-invalid', 'true');
        else controls.keyInput.removeAttribute('aria-invalid');
      }
    }
    if (firstIssue) pending?.set(path, rows);
    else pending?.delete(path);
    return firstIssue;
  }

  function syncToConfig(): void {
    if (validateRows()) return;
    const next: Record<string, string> = {};
    for (const pair of rows) {
      const trimmedKey = pair.key.trim();
      safeSetOwn(next, trimmedKey, opts.requiredValueMessage ? pair.value.trim() : pair.value);
    }
    opts.onWrite(rows.length ? next : undefined);
  }

  const addButton = makeSmallButton(opts.addLabel, () => {
    if (opts.maxEntries !== undefined && rows.length >= opts.maxEntries) {
      opts.onLimitExceeded?.(opts.maxEntries);
      return;
    }
    rows.push({ key: '', value: '' });
    draw();
    opts.onChange();
    rowInputs[rowInputs.length - 1]?.keyInput.focus();
  });

  function draw(): void {
    container.replaceChildren();
    rowInputs = [];
    rows.forEach((pair, index) => {
      const keyInput = input(pair.key);
      keyInput.placeholder = opts.keyPlaceholder;
      keyInput.spellcheck = false;
      keyInput.setAttribute('aria-label', `${opts.keyPlaceholder} ${index + 1}`);

      const valueInput = input(pair.value);
      valueInput.placeholder = opts.valuePlaceholder;
      valueInput.spellcheck = false;
      valueInput.setAttribute('aria-label', `${opts.valuePlaceholder} ${index + 1}`);

      const removeBtn = makeRemoveButton(
        `${opts.removeLabelPrefix} ${pair.key.trim() || index + 1}`,
        () => {
          rows.splice(index, 1);
          draw();
          syncToConfig();
          opts.onChange();
          addButton.focus();
        },
      );

      keyInput.addEventListener('input', () => {
        pair.key = keyInput.value;
        removeBtn.setAttribute(
          'aria-label',
          `${opts.removeLabelPrefix} ${pair.key.trim() || index + 1}`,
        );
        removeBtn.title = removeBtn.getAttribute('aria-label') ?? '';
        syncToConfig();
        opts.onChange();
      });

      valueInput.addEventListener('input', () => {
        pair.value = valueInput.value;
        syncToConfig();
        opts.onChange();
      });

      const line = el('div', keyInput, valueInput, removeBtn);
      line.className = 'cc-header-line';
      container.append(line);
      rowInputs.push({ keyInput, valueInput });
    });
    validateRows();
  }

  draw();

  return {
    element: container,
    addButton,
    validate: validateRows,
    rowCount: () => rows.length,
  };
}

export function renderSchemaControl(opts: SchemaControlOptions): ControlHandle {
  const { field: spec, label, read, write, onChange } = opts;
  const emptyLabel = opts.emptyOptionLabel ?? 'Default';
  const placeholder = opts.placeholder ?? 'Not set';
  const current = read();

  if (spec.kind === 'bool') {
    if (spec.tristate) {
      const initial = current === true ? 'true' : current === false ? 'false' : '';
      const node = select(
        [
          ['', emptyLabel],
          ['true', 'On'],
          ['false', 'Off'],
        ],
        initial,
      );
      node.name = spec.path;
      node.addEventListener('change', () => {
        write(node.value === '' ? undefined : node.value === 'true');
        onChange();
      });
      const wrapped = field(label, node);
      wrapped.title = spec.path;
      return {
        element: wrapped,
        validate: () => null,
        syncPlaceholder: (nextLabel) => {
          const first = node.options[0];
          if (first) first.textContent = nextLabel;
        },
      };
    }

    const [checkLabel, checkbox] = check(label, current === true);
    checkbox.name = spec.path;
    checkbox.addEventListener('change', () => {
      write(checkbox.checked ? true : undefined);
      onChange();
    });
    const wrapper = el('div', checkLabel);
    wrapper.className = 'field cc-check-field';
    wrapper.title = spec.path;
    return { element: wrapper, validate: () => null };
  }

  if (spec.kind === 'enum') {
    const initial = typeof current === 'string' ? current : '';
    const values = [...(spec.values ?? [])];
    if (initial && !values.includes(initial)) {
      values.push(initial);
    }
    const node = select(
      [['', emptyLabel], ...values.map((v): [string, string] => [v, v])],
      initial,
    );
    node.name = spec.path;
    node.addEventListener('change', () => {
      write(node.value === '' ? undefined : node.value);
      onChange();
    });
    const wrapped = field(label, node);
    wrapped.title = spec.path;
    return {
      element: wrapped,
      validate: () => null,
      syncPlaceholder: (nextLabel) => {
        const first = node.options[0];
        if (first) first.textContent = nextLabel;
      },
    };
  }

  if (spec.kind === 'int' || spec.kind === 'number') {
    const num = createNumberControl({
      draft: opts.draft,
      path: opts.path,
      label,
      name: spec.path,
      kind: spec.kind,
      value: current,
      placeholder,
      min: spec.min,
      max: spec.max,
      onWrite: write,
      onChange,
    });
    const wrapped = field(label, num.input);
    wrapped.title = spec.path;
    return {
      element: wrapped,
      validate: num.validate,
      syncPlaceholder: (nextPlaceholder) => {
        num.input.placeholder = nextPlaceholder;
      },
    };
  }

  if (spec.kind === 'string_list') {
    const textarea = el('textarea');
    textarea.name = spec.path;
    textarea.rows = 3;
    textarea.spellcheck = false;
    textarea.placeholder = 'One entry per line';
    textarea.value = Array.isArray(current)
      ? current.filter((item): item is string => typeof item === 'string').join('\n')
      : '';
    textarea.addEventListener('input', () => {
      const lines = textarea.value
        .split(/\r?\n/)
        .map((line) => line.trim())
        .filter(Boolean);
      write(lines.length > 0 ? lines : undefined);
      onChange();
    });
    const wrapped = field(label, textarea);
    wrapped.title = spec.path;
    return { element: wrapped, validate: () => null };
  }

  if (spec.kind === 'string_map') {
    const groupId = nextUniqueId('cc-map-label');
    const caption = el('span', label);
    caption.className = 'cc-label';
    caption.id = groupId;

    const editor = createKeyValueEditor({
      draft: opts.draft,
      path: opts.path ?? spec.path,
      label,
      initial: isPlainObject(current) ? current : undefined,
      keyPlaceholder: 'Key',
      valuePlaceholder: 'Value',
      addLabel: '+ Add entry',
      removeLabelPrefix: `Remove ${label} entry`,
      caseInsensitiveKeys: false,
      onWrite: write,
      onChange,
    });

    const box = el('div', editor.element, editor.addButton);
    box.className = 'cc-map-editor';
    box.setAttribute('role', 'group');
    box.setAttribute('aria-labelledby', groupId);

    const wrapper = el('div', caption, box);
    wrapper.className = 'field';
    wrapper.title = spec.path;
    return { element: wrapper, validate: editor.validate };
  }

  const textInput = input(typeof current === 'string' ? current : '', 'text');
  textInput.name = spec.path;
  textInput.spellcheck = false;
  textInput.placeholder = placeholder;
  textInput.addEventListener('input', () => {
    const next = textInput.value.trim();
    write(next || undefined);
    onChange();
  });
  const wrapped = field(label, textInput);
  wrapped.title = spec.path;
  return {
    element: wrapped,
    validate: () => null,
    syncPlaceholder: (nextPlaceholder) => {
      textInput.placeholder = nextPlaceholder;
    },
  };
}

export function bindRecordSchemaControl(
  target: DynamicRecord,
  spec: ProxyClientConfigField,
  label: string,
  onChange: () => void,
  placeholder?: string,
  emptyOptionLabel?: string,
): ControlHandle {
  return renderSchemaControl({
    draft: target,
    field: spec,
    label,
    read: () => getPath(target, spec.path),
    write: (value) => {
      if (value === undefined) deletePath(target, spec.path);
      else setPath(target, spec.path, value);
    },
    placeholder,
    emptyOptionLabel,
    onChange,
  });
}
