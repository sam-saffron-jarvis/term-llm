import { expect, test } from '@playwright/test';
import { mkdir, readFile, writeFile } from 'node:fs/promises';
import path from 'node:path';

// Dedicated clean-room harness: no mocked HTTP responses or model credentials.
test('creates a Dracula workspace, manages extensions, and repairs a broken theme', async ({
  page,
  context,
}, testInfo) => {
  test.skip(!process.env.TERM_LLM_EXTENSION_DIR, 'Run scripts/extensions_smoke.sh');
  // Includes the activation poll, several document loads and a real debug run.
  test.setTimeout(60_000);
  const root = process.env.TERM_LLM_EXTENSION_DIR!;
  const configPath = process.env.TERM_LLM_EXTENSION_CONFIG!;
  const mainConfigPath = process.env.TERM_LLM_EXTENSION_MAIN_CONFIG!;
  const mainConfig = await readFile(mainConfigPath, 'utf8');
  const capture = async (name: string) => {
    if (process.env.TERM_LLM_E2E_ARTIFACTS === 'off') return;
    await page.screenshot({ path: testInfo.outputPath(name), fullPage: true });
  };
  const api = async (route: string, body?: unknown) => {
    const response =
      body === undefined
        ? await page.request.get(`admin/extensions/${route}`)
        : await page.request.post(`admin/extensions/${route}`, { data: body });
    expect(response.ok(), await response.text()).toBe(true);
    return response.json();
  };
  const initial = await api('status');
  await api('config', { enabled: [], revision: initial.config_revision });
  await page.goto('./');
  await expect(page.getByRole('textbox', { name: 'Message' })).toBeVisible();
  await capture('01-default.png');
  if (!(await page.locator('#settingsBtn').isVisible()))
    await page.getByRole('button', { name: 'Open sidebar' }).click();
  await page.locator('#settingsBtn').click();
  const settings = page.getByRole('dialog', { name: 'Settings' });
  const tabs = settings.getByRole('tab');
  await expect(tabs).toHaveCount(5);
  await expect(tabs).toHaveText([
    'Interface',
    'Providers',
    'Extensions',
    'Linked devices',
    'Connection',
  ]);
  if (testInfo.project.name === 'desktop')
    expect((await settings.boundingBox())!.width).toBeGreaterThan(700);
  await capture('01-settings-interface.png');
  await settings.getByRole('tab', { name: 'Extensions', exact: true }).click();
  await expect(settings.getByText('Dracula', { exact: true })).toBeVisible();
  expect(await settings.evaluate((element) => element.scrollWidth <= element.clientWidth)).toBe(
    true,
  );
  await capture('01-settings-extensions.png');
  await page.getByRole('button', { name: 'Close Settings', exact: true }).click();

  // Act like the extension builder: files were installed in the isolated extension root,
  // and it edits config directly, then requests a registry reload.
  const before = await readFile(configPath, 'utf8');
  expect(before).toContain('enabled: []');
  await writeFile(
    configPath,
    before.replace('enabled: []', 'enabled: [dracula, studio-clock, soft-icons]'),
  );
  // Arm the load wait before activation: the idle browser reloads asynchronously.
  // Reading the old document while that happens can destroy an evaluate context.
  const [, active] = await Promise.all([page.waitForEvent('load'), api('activate', {})]);
  expect(active.enabled).toEqual(['dracula', 'studio-clock', 'soft-icons']);
  // No manual refresh: verify the automatic reload applied the extensions.
  await expect(page.locator('html')).toHaveCSS('--bg', '#282a36');
  await expect(page.locator('.studio-clock')).toHaveCount(1);
  // Extension scripts draw app icons through ui.icon().
  await expect(page.locator('.studio-clock svg[data-icon="clock"] use')).toHaveAttribute(
    'href',
    /icons[^#]*\.svg#clock$/,
  );
  await expect(page.locator('#root')).toHaveCSS('background-color', 'rgb(40, 42, 54)');
  await expect(page.locator('#root')).toHaveCSS('color', 'rgb(248, 248, 242)');
  // soft-icons replaces send from its sprite and lightens every line icon.
  const send = page.getByRole('button', { name: 'Send message' }).locator('svg[data-icon="send"]');
  await expect(send).toBeVisible();
  const symbol = send.locator('use');
  await expect(symbol).toHaveAttribute(
    'href',
    new RegExp(`/extensions/${active.generation}/soft-icons/icons\\.svg#send$`),
  );
  await expect
    .poll(() => symbol.evaluate((use) => (use as SVGUseElement).getBBox().width))
    .toBeGreaterThan(0);
  await expect(page.locator('svg[data-icon="add"] use').first()).toHaveAttribute(
    'href',
    /dist\/assets\/icons-[\w-]+\.svg#add$/,
  );
  await expect(send).toHaveCSS('stroke-width', '1.5px');
  await page
    .getByRole('textbox', { name: 'Message' })
    .fill('My midnight workspace: calm colors, clear code, and a little room to think.');
  await capture('02-dracula.png');

  if (!(await page.locator('#settingsBtn').isVisible()))
    await page.getByRole('button', { name: 'Open sidebar' }).click();
  await page.locator('#settingsBtn').click();
  await page.getByRole('tab', { name: 'Extensions', exact: true }).click();
  const section = page.getByRole('region', { name: 'Extensions', exact: true });
  await expect(section.getByText('Dracula', { exact: true })).toBeVisible();
  await section.scrollIntoViewIfNeeded();
  await capture('03-interface-settings.png');
  await section.getByRole('button', { name: /Make UI Mine/ }).click();
  await expect(page.getByRole('textbox', { name: 'Message' })).toBeVisible();

  await page
    .getByRole('textbox', { name: 'Message' })
    .fill('Help me refine this midnight workspace.');
  const submission = page.waitForRequest(
    (request) => request.method() === 'POST' && request.url().endsWith('/v1/responses'),
  );
  await page.getByRole('button', { name: 'Send message' }).click();
  expect((await submission).postDataJSON().ui_context.loaded).toEqual([
    'dracula',
    'studio-clock',
    'soft-icons',
  ]);
  await expect(page.getByRole('heading', { name: 'Debug Provider Output' }).last()).toBeVisible();

  // Active service workers must never retain extension assets. An absent worker
  // also satisfies this boundary (for example, non-standalone iPhone mode).
  await page.evaluate(async () => {
    if ('serviceWorker' in navigator && (await navigator.serviceWorker.getRegistration())) {
      await navigator.serviceWorker.ready;
    }
  });
  await page.reload();
  await expect(page.locator('.studio-clock')).toHaveCount(1);
  const cached = await page.evaluate(async () => {
    const names = await caches.keys();
    const urls = await Promise.all(
      names.map(async (name) => (await (await caches.open(name)).keys()).map((r) => r.url)),
    );
    return urls.flat().filter((url) => url.includes('/extensions/'));
  });
  expect(cached).toEqual([]);

  // Editing does not mutate a live snapshot; reload creates a new generation.
  const cssPath = path.join(root, 'dracula', 'style.css');
  const original = await readFile(cssPath, 'utf8');
  try {
    await writeFile(cssPath, original + '\n#root { display: none !important; }\n');
    const asset = await page.request.get(`extensions/${active.generation}/dracula/style.css`, {
      timeout: 10_000,
    });
    await expect(asset).toBeOK();
    expect(await asset.text()).toBe(original);
    const broken = await api('reload', {});
    expect(broken.generation).not.toBe(active.generation);
  } finally {
    // The broken generation owns a snapshot; the next project must not inherit
    // the edited file even if the request or snapshot assertion fails.
    await writeFile(cssPath, original);
  }
  await page.reload();
  await expect(page.locator('#root')).toBeHidden();

  const recovery = await context.newPage();
  const extensionRequests: string[] = [];
  recovery.on('request', (request) => {
    if (/\/extensions\/[a-f0-9]{20}\//.test(request.url())) extensionRequests.push(request.url());
  });
  await recovery.goto('./?safe-mode=1');
  await expect(recovery.getByRole('textbox', { name: 'Message' })).toBeVisible();
  if (!(await recovery.locator('#settingsBtn').isVisible()))
    await recovery.getByRole('button', { name: 'Open sidebar' }).click();
  await recovery.locator('#settingsBtn').click();
  await recovery.getByRole('tab', { name: 'Extensions', exact: true }).click();
  await expect(recovery.getByText('Safe mode is on', { exact: true })).toBeVisible();
  expect(extensionRequests).toEqual([]);
  await recovery.getByRole('button', { name: 'Disable all', exact: true }).click();
  await recovery.getByRole('button', { name: 'Save configuration', exact: true }).click();
  await expect.poll(async () => (await api('status')).enabled).toEqual([]);
  await Promise.all([
    recovery.waitForEvent('load'),
    recovery.getByRole('button', { name: 'Exit safe mode and reload' }).click(),
  ]);
  await expect(recovery).not.toHaveURL(/safe-mode/);
  await expect(recovery.getByRole('textbox', { name: 'Message' })).toBeVisible();
  await expect(recovery.locator('.studio-clock')).toHaveCount(0);
  await api('reload', {});
  await recovery.close();
  expect(await readFile(mainConfigPath, 'utf8')).toBe(mainConfig);
});

// The catalog, extension host, native picker and turn admission must agree in
// the *same page*. Restarting the server after create would mask a stale list.
test('an extension creates, selects and edits a native agent without reloading', async ({
  page,
}, testInfo) => {
  test.skip(!process.env.TERM_LLM_EXTENSION_DIR, 'Run scripts/extensions_smoke.sh');
  const root = process.env.TERM_LLM_EXTENSION_DIR!;
  const name = `ada-${testInfo.project.name}`;
  const dir = path.join(root, name);
  await mkdir(dir, { recursive: true });
  await writeFile(
    path.join(dir, 'extension.yaml'),
    'title: Agent test\nformat_version: 1\njs: main.js\n',
  );
  await writeFile(
    path.join(dir, 'main.js'),
    `export function activate(ui) {
      const name = '${name}';
      const button = document.createElement('button');
      button.textContent = 'Create native agent';
      button.onclick = async () => {
        const a = ui.agents;
        await a.create(name, {
          'agent.yaml': 'name: ' + name + '\\ntools: {enabled: [glob]}\\n',
          'system.md': '{{file:prompts/voice.md}}',
          'prompts/voice.md': 'Be concise.'
        });
        if (!a.list().includes(name)) throw Error('Stale agent list');
        const id = await ui.sessions.create({agent: name});
        await ui.sessions.open(id);
        const key = 'prompts/voice.md';
        const { revision } = await a.read(name, key);
        await a.update(name, { [key]: 'Be precise.' }, { ifMatch: { [key]: revision } });
        button.textContent = (await a.read(name, key)).content;
      };
      ui.mount.append(button);
    }`,
  );
  const config = process.env.TERM_LLM_EXTENSION_CONFIG!;
  const previous = await readFile(config, 'utf8');
  const reload = async (yaml: string) => {
    await writeFile(config, yaml);
    await expect(await page.request.post('admin/extensions/reload', { data: {} })).toBeOK();
  };
  try {
    await reload(`enabled: [${name}]\n`);
    await page.goto('./?new=1');
    await page.getByRole('button', { name: 'Create native agent' }).dispatchEvent('click');
    await expect(page.getByRole('button', { name: 'Be precise.' })).toBeAttached();
    await page.getByRole('textbox', { name: 'Message' }).fill('Hello Ada');
    await page.getByRole('button', { name: 'Send message' }).click();
    await expect(page.getByRole('heading', { name: 'Debug Provider Output' }).last()).toBeVisible();
    const agent = path.join(root, '..', 'agents', name);
    expect(await readFile(path.join(agent, 'prompts/voice.md'), 'utf8')).toBe('Be precise.');
    expect(await readFile(path.join(agent, 'system.md'), 'utf8')).toBe('{{file:prompts/voice.md}}');
  } finally {
    await reload(previous);
  }
});

// Real registry, loader and viewer; deterministic session history instead of a provider.
test.describe('Tool decorations', () => {
  test.use({ serviceWorkers: 'block' });
  test('viewed images decorate collapsed cards without splitting tool groups', async ({ page }) => {
    test.skip(!process.env.TERM_LLM_EXTENSION_DIR, 'Run scripts/extensions_smoke.sh');
    const root = process.env.TERM_LLM_EXTENSION_DIR!;
    const dir = path.join(root, 'test-decoration');
    await mkdir(dir, { recursive: true });
    await writeFile(
      path.join(dir, 'extension.yaml'),
      'title: Test decoration\nformat_version: 1\njs: main.js\n',
    );
    await writeFile(
      path.join(dir, 'main.js'),
      `export function activate(ui) {
      ui.transcript.registerToolGroupDecoration(({element,tools,expanded}) => {
        if (!expanded) for (const tool of tools) {
          for (const image of tool.images) element.append(image.createButton());
        }
      });
    }`,
    );
    const config = process.env.TERM_LLM_EXTENSION_CONFIG!;
    const previous = await readFile(config, 'utf8');
    const reload = async (yaml: string) => {
      await writeFile(config, yaml);
      await expect(await page.request.post('admin/extensions/reload', { data: {} })).toBeOK();
    };
    const id = 'decoration-fixture';
    const session = {
      id,
      number: 1,
      title: 'Image inspection',
      mode: 'chat',
      origin: 'web',
      created_at: 1700000000,
      last_message_at: 1700000001,
    };
    const media = (n: number) => `/studio/media/${String(n).padStart(32, '0')}.png`;
    const calls = ['shell', 'view_image', 'view_image', 'read_file'].map((tool_name, i) => ({
      tool_name,
      tool_call_id: `call-${i}`,
    }));
    let single = false;

    await page.route('**/v1/**', (route) => {
      const url = new URL(route.request().url());
      const selected = single ? calls.slice(1, 2) : calls;
      const messages = [
        {
          id: 1,
          sequence: 0,
          role: 'user',
          parts: [{ type: 'text', text: 'Inspect the images.' }],
        },
        {
          id: 2,
          sequence: 1,
          role: 'assistant',
          parts: selected.map((call) => ({ type: 'tool_call', ...call })),
        },
        {
          id: 3,
          sequence: 2,
          role: 'tool',
          parts: selected.map((call) => ({
            type: 'tool_result',
            ...call,
            result: 'Done',
            ...(call.tool_call_id === 'call-1'
              ? { content_parts: [{ type: 'image', url: media(1) }], images: [media(3)] }
              : call.tool_call_id === 'call-2'
                ? { images: [media(2)] }
                : {}),
          })),
        },
        {
          id: 4,
          sequence: 3,
          role: 'assistant',
          parts: [{ type: 'text', text: 'Both images checked.' }],
        },
      ];
      const json = (value: unknown) => route.fulfill({ json: value });
      if (url.pathname.endsWith('/sidebar'))
        return json({ sessions: [session], recent_sessions: [session] });
      if (url.pathname.endsWith('/sessions/status')) return json({ sessions: [] });
      if (url.pathname.endsWith('/sessions'))
        return json({ selected_session: session, selected_transcript: { bodies: { messages } } });
      if (url.pathname.endsWith('/state')) return json({ session });
      if (url.pathname.endsWith('/transcript')) return json({ messages });
      return route.continue();
    });
    await page.route('**/studio/media/*.png', (route) =>
      route.fulfill({ path: '../internal/serveui/static/icon-512.png', contentType: 'image/png' }),
    );
    try {
      await reload('enabled: [test-decoration]\n');
      await page.goto(`./chat/${id}`);
      const group = page.locator('.tool-group-card');
      const previews = group.locator('[data-extension-slot="test-decoration"] img');
      await expect(group).toHaveCount(1);
      await expect(previews).toHaveCount(2);
      await expect(previews.first()).toHaveAttribute('src', media(1));
      await expect
        .poll(() => previews.first().evaluate((img: HTMLImageElement) => img.naturalWidth))
        .toBeGreaterThan(0);

      await previews.first().click();
      const viewer = page.getByRole('dialog', { name: 'Media preview' });
      await viewer.getByLabel('Next media').click();
      await expect(viewer.locator('.lightbox-position')).toHaveText('2 / 2');
      await expect(viewer.getByLabel('Comment', { exact: true })).toBeVisible();
      await expect(viewer.getByLabel('Mark up image')).toBeVisible();
      await viewer.getByRole('button', { name: 'Close', exact: true }).click();
      const toggle = group.locator('.tool-group-toggle');
      await toggle.click();
      await expect(previews).toHaveCount(0);
      await expect(group.locator('.tool-toggle')).toHaveCount(4);
      await group.locator('.tool-toggle').nth(1).click();
      await expect(group.locator('.tool-details img')).toBeVisible();
      await toggle.click();
      await expect(previews).toHaveCount(2);
      await previews.last().click();
      await expect(viewer.locator('.lightbox-position')).toHaveText('2 / 2');
      await page.reload();
      await expect(previews).toHaveCount(2);
      single = true;
      await page.reload();
      await expect(
        page.locator('.tool-card [data-extension-slot="test-decoration"] img'),
      ).toHaveCount(1);
      await page.locator('.tool-toggle').click();
      await expect(page.locator('[data-extension-slot="test-decoration"] img')).toHaveCount(0);
      await expect(page.locator('.tool-details img')).toBeVisible();
      await page.goto(`./chat/${id}?safe-mode=1`);
      await expect(page.locator('.tool-toggle')).toBeVisible();
      await expect(page.locator('[data-extension-slot="test-decoration"] img')).toHaveCount(0);
    } finally {
      await reload(previous);
    }
  });
});
