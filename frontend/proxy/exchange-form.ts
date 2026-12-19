import {
  ProxyAPIError,
  type ProxyClient,
  type ProxyExchange,
  type ProxySecret,
  type ProxyState,
} from '../src/api/proxy-client';
import { actions, button, el, field, input, select, type UIContext } from './dom';
import { exchangeGlyph, exchangeIcon } from './exchange-icons';
import {
  affectedClientsForExchange,
  DEFAULT_LIFETIME_SECONDS,
  EXCHANGE_TEMPLATES,
  exchangeConfigEqual,
  exchangeScopeInfo,
  findSecret,
  isStructuredSecret,
  normalizeEmbeddedOrigin,
  pickDefaultIssuerField,
  pickDefaultKeyField,
  pickDefaultKidField,
  pickInitialSecret,
  relaysUsingExchange,
  secretFormatLabel,
  structuredSecrets,
  validateExchangeDraft,
  type ExchangeDraftInput,
  type ExchangeTemplate,
  type IssuerSource,
  type ValidationField,
} from './exchange-model';
import { confirmAffectedClients, renderExchangeTestResult } from './exchange-trace';
import { slugPattern } from './provider-name';
import './exchanges.css';

export interface ExchangeFormOptions {
  state: ProxyState;
  api: ProxyClient;
  context: UIContext;
  mode: 'create' | 'edit';
  existingName?: string;
  existingConfig?: Extract<ProxyExchange, { type: 'oauth2_jwt_bearer' }>;
  template?: ExchangeTemplate;
  lockedOrigin?: string;
  embedded?: boolean;
  onSaved: (name: string, changed: boolean) => void | Promise<void>;
  onCancel?: () => void;
  onDirtyChange?: (dirty: boolean) => void;
}

function setOptions(
  control: HTMLSelectElement,
  options: [string, string][],
  selected: string,
): void {
  control.replaceChildren();
  for (const [value, label] of options) {
    const option = el('option', label);
    option.value = value;
    control.append(option);
  }
  control.value = options.some(([value]) => value === selected)
    ? selected
    : (options[0]?.[0] ?? '');
}

function gridRow(...children: HTMLElement[]): HTMLDivElement {
  const row = el('div', ...children);
  row.className = 'exchange-grid';
  return row;
}

export function exchangeForm(options: ExchangeFormOptions): HTMLFormElement {
  const { state, api, context, mode, existingName, existingConfig, embedded } = options;
  const adding = mode === 'create';
  const readonly = state.mode === 'file';
  const template = options.template ?? EXCHANGE_TEMPLATES[2];
  // Refresh credentials are structured JSON too, but cannot sign JWTs.
  const eligible = structuredSecrets(state).filter(
    (secret) => secret.format === 'pem' || secret.key_fields?.length,
  );
  const initialSecret = adding
    ? pickInitialSecret(eligible, template)
    : findSecret(state, existingConfig?.secret ?? '');
  const scopeInfo = existingConfig ? exchangeScopeInfo(existingConfig) : null;

  const openSecrets = () => {
    if (embedded) options.onCancel?.();
    context.navigate('Secrets');
  };

  const nameControl = input(adding ? '' : (existingName ?? ''));
  nameControl.readOnly = !adding;
  nameControl.maxLength = 64;
  nameControl.pattern = slugPattern;
  if (adding) nameControl.placeholder = template.namePlaceholder;

  const secretOptions: [string, string][] = eligible.map((secret) => [
    secret.name,
    `${secret.name} · ${secretFormatLabel(secret.format)}`,
  ]);
  if (
    !adding &&
    existingConfig?.secret &&
    !secretOptions.some(([value]) => value === existingConfig.secret)
  ) {
    secretOptions.unshift([existingConfig.secret, `${existingConfig.secret} (unavailable)`]);
  }
  if (!secretOptions.length) {
    secretOptions.push(['', 'No JSON or PEM secrets stored']);
  }
  const secretControl = select(
    secretOptions,
    adding ? (initialSecret?.name ?? '') : (existingConfig?.secret ?? ''),
  );
  secretControl.disabled = !eligible.length && adding;

  const tokenURLControl = input(
    adding ? template.tokenUrl : (existingConfig?.token_url ?? ''),
    'url',
  );
  tokenURLControl.placeholder = template.tokenUrlPlaceholder;

  const originControl = input(
    adding ? (options.lockedOrigin ?? '') : (existingConfig?.allowed_origin ?? ''),
    'url',
  );
  originControl.placeholder = template.originPlaceholder;
  originControl.readOnly = Boolean(options.lockedOrigin);

  const scopeControl = el('textarea');
  scopeControl.className = 'exchange-scope-input';
  scopeControl.rows = 2;
  scopeControl.value = adding ? '' : (scopeInfo?.value ?? '');
  scopeControl.placeholder = template.scopePlaceholder;

  const keyFieldControl = select([], '');
  const kidFieldControl = select([['', 'None']], '');
  const issuerFieldControl = select([], '');

  const initialIssuerSource: IssuerSource = adding
    ? template.issuerSource === 'field' &&
      initialSecret?.format === 'json' &&
      Boolean(initialSecret.public_fields?.length)
      ? 'field'
      : 'literal'
    : existingConfig?.claims.iss_field
      ? 'field'
      : 'literal';

  const issuerSourceControl = select(
    [
      ['field', 'JSON field'],
      ['literal', 'Literal value'],
    ],
    initialIssuerSource,
  );
  const issuerTextControl = input(adding ? '' : (existingConfig?.claims.iss ?? ''));
  issuerTextControl.placeholder = template.issuerPlaceholder;

  const audControl = input(adding ? template.audience : (existingConfig?.claims.aud ?? ''));
  audControl.placeholder = template.audiencePlaceholder;

  const subControl = input(adding ? '' : (existingConfig?.claims.sub ?? ''));
  subControl.placeholder = template.subjectPlaceholder;

  const scopePlacementControl = select(
    [
      ['form', 'Token request form'],
      ['claim', 'Signed JWT claim'],
    ],
    adding ? template.scopePlacement : (scopeInfo?.placement ?? 'form'),
  );
  const ttlControl = input(
    String(
      adding
        ? template.lifetimeSeconds
        : (existingConfig?.assertion_lifetime_seconds ?? DEFAULT_LIFETIME_SECONDS),
    ),
    'number',
  );
  ttlControl.min = '1';
  ttlControl.max = '3600';

  for (const control of [
    scopeControl,
    tokenURLControl,
    originControl,
    audControl,
    issuerTextControl,
    subControl,
  ]) {
    control.spellcheck = false;
    control.autocapitalize = 'off';
  }

  let previousTokenURL = tokenURLControl.value;
  tokenURLControl.addEventListener('input', () => {
    if (audControl.value === previousTokenURL) audControl.value = tokenURLControl.value;
    previousTokenURL = tokenURLControl.value;
  });

  const secretInfo = el('div');
  secretInfo.className = 'exchange-secret-meta';
  const noSecretsNotice = el('div');
  noSecretsNotice.className = 'exchange-box';
  if (!eligible.length) {
    const goSecrets = button('Open Secrets', openSecrets);
    goSecrets.className = 'primary';
    const note = el(
      'p',
      'No JSON or PEM signing secrets are stored yet. Store a service account JSON or RSA PEM private key in Secrets before creating an exchange.',
    );
    note.className = 'provider-note';
    noSecretsNotice.append(el('strong', 'Signing secret required'), note, actions(goSecrets));
  }
  noSecretsNotice.hidden = eligible.length > 0;

  const keyFieldsRow = gridRow(
    field('Private key field', keyFieldControl),
    field('Key ID field (kid)', kidFieldControl),
  );
  const issuerSourceField = field('Issuer source', issuerSourceControl);
  const issuerTextField = field('Issuer (iss)', issuerTextControl);
  const issuerPickField = field('Issuer field (iss)', issuerFieldControl);

  const summary = el('summary');
  const advNote = el(
    'p',
    'The proxy sets iat and exp. The token endpoint determines access token expiry.',
  );
  advNote.className = 'provider-note';
  const advanced = el(
    'details',
    summary,
    keyFieldsRow,
    gridRow(issuerSourceField, issuerTextField, issuerPickField),
    field('Audience (aud)', audControl),
    field(
      'Subject (sub)',
      subControl,
      'May impersonate a user. Leave blank unless the grant requires a subject.',
    ),
    gridRow(
      field('Scope placement', scopePlacementControl),
      field('Assertion lifetime (seconds)', ttlControl),
    ),
    advNote,
  );
  advanced.className = 'exchange-advanced';

  const errorText = el('p');
  errorText.className = 'exchange-error';
  errorText.setAttribute('role', 'alert');
  errorText.hidden = true;

  const testResult = el('div');
  testResult.className = 'exchange-test-out';
  testResult.setAttribute('aria-live', 'polite');

  function syncSecretFields(
    secret: ProxySecret | undefined,
    preferred: { key?: string; kid?: string; iss?: string; userSwitched?: boolean } = {},
  ) {
    const isJSON = secret?.format === 'json';
    const keyFields = secret?.key_fields ?? [];
    const publicFields = secret?.public_fields ?? [];

    keyFieldsRow.hidden = !isJSON;
    if (isJSON) {
      const keepMissing = !preferred.userSwitched;
      const keyOpts: [string, string][] = keyFields.map((name) => [name, name]);
      if (keepMissing && preferred.key && !keyFields.includes(preferred.key)) {
        keyOpts.unshift([preferred.key, `${preferred.key} (missing)`]);
      }
      if (!keyOpts.length) keyOpts.push(['', 'No RSA private key fields detected']);
      setOptions(
        keyFieldControl,
        keyOpts,
        keepMissing && preferred.key
          ? preferred.key
          : pickDefaultKeyField(secret, template.preferredKeyField, preferred.key),
      );

      const kidOpts: [string, string][] = [
        ['', 'None'],
        ...publicFields.map((name): [string, string] => [name, name]),
      ];
      if (keepMissing && preferred.kid && !publicFields.includes(preferred.kid)) {
        kidOpts.push([preferred.kid, `${preferred.kid} (unavailable)`]);
      }
      setOptions(
        kidFieldControl,
        kidOpts,
        keepMissing && preferred.kid !== undefined
          ? preferred.kid
          : pickDefaultKidField(
              secret,
              adding ? template.preferredKidField : undefined,
              keepMissing ? preferred.kid : undefined,
            ),
      );

      const issOpts: [string, string][] = publicFields.map((name) => [name, name]);
      if (keepMissing && preferred.iss && !publicFields.includes(preferred.iss)) {
        issOpts.unshift([preferred.iss, `${preferred.iss} (unavailable)`]);
      }
      setOptions(
        issuerFieldControl,
        issOpts,
        keepMissing && preferred.iss
          ? preferred.iss
          : pickDefaultIssuerField(secret, template.preferredIssuerField, preferred.iss),
      );

      if (publicFields.length > 0) {
        issuerSourceField.hidden = false;
        if (preferred.userSwitched && !issuerTextControl.value.trim()) {
          issuerSourceControl.value = 'field';
        }
      } else {
        issuerSourceField.hidden = true;
        issuerSourceControl.value = 'literal';
        advanced.open = true;
      }
    } else {
      issuerSourceField.hidden = true;
      issuerSourceControl.value = 'literal';
      if (preferred.userSwitched) advanced.open = true;
    }

    const useField = isJSON && issuerSourceControl.value === 'field' && publicFields.length > 0;
    issuerPickField.hidden = !useField;
    issuerTextField.hidden = useField;
    summary.textContent = `Signing & JWT claims · RS256${useField && issuerFieldControl.value ? ` · ${issuerFieldControl.value}` : ''}`;

    const infoLabel = !secret
      ? 'Select a JSON or PEM signing secret.'
      : isJSON
        ? publicFields.length
          ? 'JSON · Only safe public metadata fields can be used in claims.'
          : 'JSON · No safe metadata fields detected; enter a literal issuer.'
        : secret.format === 'pem'
          ? 'PEM · Write-only RSA private key.'
          : 'Selected secret is not a JSON or PEM signing secret.';
    const infoLeft = el('div', exchangeIcon('lock', 14), el('small', infoLabel));
    infoLeft.className = 'exchange-inline';
    const infoRow = el('div', infoLeft);
    infoRow.className = 'exchange-flex';
    if (!readonly) {
      const manage = button('Add secret in Secrets', openSecrets);
      manage.className = 'exchange-link-btn';
      infoRow.append(manage);
    }
    secretInfo.replaceChildren(infoRow);
  }

  function updateSummaryOnly() {
    const secret = findSecret(state, secretControl.value);
    const useField =
      secret?.format === 'json' &&
      issuerSourceControl.value === 'field' &&
      Boolean(secret.public_fields?.length);
    issuerPickField.hidden = !useField;
    issuerTextField.hidden = useField;
    summary.textContent = `Signing & JWT claims · RS256${useField && issuerFieldControl.value ? ` · ${issuerFieldControl.value}` : ''}`;
  }

  syncSecretFields(findSecret(state, secretControl.value), {
    key: adding ? undefined : existingConfig?.signing.key_field,
    kid: adding ? undefined : (existingConfig?.signing.kid?.field ?? ''),
    iss: adding ? undefined : existingConfig?.claims.iss_field,
  });

  if (
    (adding &&
      (template.openAdvanced ||
        issuerSourceControl.value === 'literal' ||
        initialSecret?.format === 'pem')) ||
    (!adding && (issuerSourceControl.value === 'literal' || Boolean(existingConfig?.claims.sub)))
  ) {
    advanced.open = true;
  }

  secretControl.addEventListener('change', () => {
    syncSecretFields(findSecret(state, secretControl.value), {
      key: keyFieldControl.value || undefined,
      kid: kidFieldControl.value || undefined,
      iss: issuerFieldControl.value || undefined,
      userSwitched: true,
    });
  });
  issuerSourceControl.addEventListener('change', updateSummaryOnly);
  issuerFieldControl.addEventListener('change', updateSummaryOnly);

  function readDraft(): ExchangeDraftInput {
    return {
      name: nameControl.value,
      secret: secretControl.value,
      token_url: tokenURLControl.value,
      allowed_origin: originControl.value,
      key_field: keyFieldControl.value,
      kid_field: kidFieldControl.value,
      issuer_source: issuerSourceControl.value === 'field' ? 'field' : 'literal',
      iss: issuerTextControl.value,
      iss_field: issuerFieldControl.value,
      aud: audControl.value,
      sub: subControl.value,
      scope: scopeControl.value,
      scope_placement: scopePlacementControl.value === 'claim' ? 'claim' : 'form',
      ttl: ttlControl.value,
    };
  }

  const fieldControls: Record<ValidationField, HTMLElement> = {
    name: nameControl,
    secret: secretControl,
    token_url: tokenURLControl,
    allowed_origin: originControl,
    key_field: keyFieldControl,
    kid: kidFieldControl,
    iss: issuerTextControl,
    iss_field: issuerFieldControl,
    aud: audControl,
    ttl: ttlControl,
  };

  function showError(message: string, target?: ValidationField) {
    errorText.textContent = message;
    errorText.hidden = false;
    if (target) {
      const control = fieldControls[target];
      if (advanced.contains(control)) advanced.open = true;
      control.focus();
    }
  }

  function clearError() {
    errorText.textContent = '';
    errorText.hidden = true;
  }

  function validate() {
    clearError();
    const result = validateExchangeDraft(readDraft(), {
      state,
      adding,
      originalName: existingName,
    });
    if (!result.ok) {
      showError(result.message, result.field);
      return undefined;
    }
    return result;
  }

  function markChanged() {
    clearError();
    testResult.replaceChildren();
    if (!adding && existingConfig && options.onDirtyChange) {
      const checked = validateExchangeDraft(readDraft(), {
        state,
        adding: false,
        originalName: existingName,
      });
      options.onDirtyChange(!checked.ok || !exchangeConfigEqual(checked.config, existingConfig));
    }
  }

  const form = el('form');
  form.className = 'exchange-form';
  form.noValidate = true;
  form.addEventListener('input', markChanged);
  form.addEventListener('change', markChanged);

  const testButton = button('Test exchange', () => {
    if (readonly) return;
    const validated = validate();
    if (!validated) return;
    const pendingNotice = el('p', 'Testing exchange…');
    pendingNotice.className = 'provider-note';
    testResult.replaceChildren(pendingNotice);
    void context.run(async () => {
      try {
        const result = await api.testExchange(validated.config);
        if (!testResult.contains(pendingNotice)) return;
        testResult.replaceChildren(renderExchangeTestResult(validated.config, result));
      } catch (error) {
        if (!testResult.contains(pendingNotice)) return;
        if (error instanceof ProxyAPIError && error.status === 400) {
          testResult.replaceChildren(
            renderExchangeTestResult(validated.config, { ok: false, error: error.message }),
          );
          return;
        }
        testResult.replaceChildren();
        throw error;
      }
    }, testButton);
  });

  const saveButton = button(adding ? 'Create exchange' : 'Save changes');
  saveButton.type = 'submit';
  saveButton.className = 'primary';

  async function commitSave(name: string, config: ProxyExchange, changed: boolean) {
    await context.run(async () => {
      try {
        await api.saveExchange(state.revision, name, config);
      } catch (error) {
        if (error instanceof ProxyAPIError && error.status === 400) {
          showError(error.message);
          return;
        }
        if (error instanceof ProxyAPIError && error.status === 409 && !embedded) {
          try {
            await context.refresh();
          } catch {
            // Preserve the conflict message.
          }
        }
        throw error;
      }
      options.onDirtyChange?.(false);
      await options.onSaved(name, changed);
    }, form);
  }

  form.addEventListener('submit', (event) => {
    event.preventDefault();
    if (readonly) return;
    const validated = validate();
    if (!validated) return;
    const changed =
      adding ||
      !existingConfig ||
      !exchangeConfigEqual(validated.config, {
        ...existingConfig,
        assertion_lifetime_seconds: validated.config.assertion_lifetime_seconds,
      });
    if (!adding && changed && existingName) {
      const affected = affectedClientsForExchange(state, existingName);
      if (affected.uniqueClients.length) {
        confirmAffectedClients(form, affected, saveButton, () => {
          void commitSave(validated.name, validated.config, changed);
        });
        return;
      }
    }
    void commitSave(validated.name, validated.config, changed);
  });

  const footerActions = actions(...(readonly ? [] : [testButton, saveButton]));
  const footer = el('div');
  footer.className = 'exchange-foot';
  if (options.onCancel) {
    footer.append(button('Cancel', options.onCancel));
  } else {
    footer.append(el('span'));
  }
  footer.append(footerActions);

  const attachedCount =
    !adding && existingName ? relaysUsingExchange(state, existingName).length : 0;
  form.append(
    gridRow(field('Exchange name', nameControl), field('Signing secret', secretControl)),
    secretInfo,
    noSecretsNotice,
    field(
      'Token endpoint',
      tokenURLControl,
      'The proxy sends the signed JWT to this HTTPS endpoint.',
    ),
    field('OAuth scope', scopeControl, 'Separate multiple scopes with spaces.'),
    field(
      'Allowed upstream origin',
      originControl,
      options.lockedOrigin
        ? 'Fixed to this relay’s upstream origin.'
        : 'Only relays on this origin can use the access token.',
    ),
    advanced,
  );
  if (attachedCount) {
    const impactNote = el(
      'p',
      'Changing identity, scope or endpoints requires fresh client approval on attached relays.',
    );
    impactNote.className = 'provider-note';
    form.append(impactNote);
  }
  form.append(errorText, testResult, footer);

  // If the selected secret is missing or incompatible on edit, keep the warning visible.
  if (!adding && existingConfig && !isStructuredSecret(findSecret(state, existingConfig.secret))) {
    showError(`Signing secret ${existingConfig.secret} is missing or not a JSON/PEM secret.`);
  }

  return form;
}

export function exchangeTemplatePicker(options: {
  origin?: string;
  onSelect: (template: ExchangeTemplate) => void;
  onCancel?: () => void;
}): HTMLElement {
  const intro = el(
    'p',
    options.origin
      ? `This exchange will be restricted to ${options.origin}.`
      : 'Each option configures the same OAuth 2.0 JWT bearer grant. You can edit every mapping.',
  );
  intro.className = 'provider-note';

  const choices = EXCHANGE_TEMPLATES.map((template) => {
    const choice = button('', () => options.onSelect(template));
    choice.className = 'exchange-picker-btn';
    const source = el(
      'div',
      exchangeGlyph(template.id === 'custom' ? 'swap' : 'file'),
      el('div', el('b', template.label), el('small', template.description)),
    );
    source.className = 'exchange-source';
    choice.append(source, exchangeIcon('chevron', 16));
    return choice;
  });

  const panel = el('div', el('h2', 'Choose a starting point'), intro, ...choices);
  panel.className = 'exchange-picker';
  if (options.onCancel) {
    const foot = el('div', button('Cancel', options.onCancel));
    foot.className = 'exchange-foot';
    panel.append(foot);
  }
  return panel;
}

/**
 * Standalone inline creator for embedding inside the relay form (or a modal).
 * Invokes `onSaved(name)` after `api.saveExchange` succeeds; the caller handles
 * refreshing state so an in-progress relay form is not discarded.
 */
export function exchangeCreator(
  state: ProxyState,
  api: ProxyClient,
  context: UIContext,
  onSaved: (name: string) => void,
  onCancel: () => void,
  origin?: string,
): HTMLElement {
  const container = el('div');
  container.className = 'exchange-creator';

  if (state.mode === 'file') {
    const note = el(
      'p',
      'Exchanges are file-managed and read-only. Edit the configuration file and use Reload file to apply changes.',
    );
    note.className = 'provider-note';
    const foot = el('div', button('Cancel', onCancel));
    foot.className = 'exchange-foot';
    container.append(el('h2', 'New credential exchange'), note, foot);
    return container;
  }

  const lockedOrigin = normalizeEmbeddedOrigin(origin);

  function showPicker() {
    container.replaceChildren(
      exchangeTemplatePicker({
        origin: lockedOrigin,
        onSelect: showForm,
        onCancel,
      }),
    );
  }

  function showForm(template: ExchangeTemplate) {
    const back = button('Choose a different template', showPicker);
    back.className = 'exchange-link-btn';
    const header = el('div', el('h2', 'New credential exchange'), back);
    header.className = 'exchange-flex';
    const subtitle = el(
      'p',
      `OAuth 2.0 JWT bearer · ${template.label}${lockedOrigin ? ' · Origin fixed to this relay' : ''}`,
    );
    subtitle.className = 'provider-note';
    const form = exchangeForm({
      state,
      api,
      context,
      mode: 'create',
      template,
      lockedOrigin,
      embedded: true,
      onSaved: (name) => onSaved(name),
      onCancel,
    });
    container.replaceChildren(header, subtitle, form);
    form.querySelector<HTMLInputElement>('input')?.focus();
  }

  showPicker();
  return container;
}
