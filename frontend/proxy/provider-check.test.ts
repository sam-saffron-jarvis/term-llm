import { afterEach, expect, it, vi } from 'vitest';
import { fireEvent, getByRole } from '@testing-library/preact';
import { ProxyAPIError, ProxyClient } from '../src/api/proxy-client';
import { confirmConnection, renderCheckResult } from './provider-check';

afterEach(() => {
  document.body.replaceChildren();
  vi.restoreAllMocks();
});

it('renders compact success and failure outcomes with optional details and actions', () => {
  const output = document.createElement('div');
  output.setAttribute('role', 'status');
  document.body.append(output);

  renderCheckResult(
    output,
    {
      ok: true,
      status: 200,
      models: 7,
      sample: ['gpt-4.1', 'o4-mini'],
      latency_ms: 210,
      message: 'Connected — 7 models available',
    },
    { detail: 'Model listing only.' },
  );
  expect(output).toHaveAttribute('data-state', 'ok');
  expect(output).toHaveTextContent('✓ Connected — 7 models available');
  expect(output).toHaveTextContent('HTTP 200 · 210 ms');
  expect(output).toHaveTextContent('gpt-4.1, o4-mini, …');
  expect(output).toHaveTextContent('Model listing only.');

  const review = vi.fn();
  renderCheckResult(
    output,
    { ok: false, status: 401, message: 'Rejected (HTTP 401)' },
    { action: { label: 'Review connection', onClick: review } },
  );
  expect(output).toHaveAttribute('data-state', 'failed');
  expect(output).toHaveTextContent('✗ Rejected (HTTP 401)');
  expect(output.textContent?.match(/HTTP 401/g)).toHaveLength(1);
  fireEvent.click(getByRole(output, 'button', { name: 'Review connection' }));
  expect(review).toHaveBeenCalledOnce();
});

it('confirmConnection swallows request errors', async () => {
  const api = new ProxyClient(vi.fn());
  vi.spyOn(api, 'testProvider').mockRejectedValue(new ProxyAPIError(404, 'Provider not found'));
  await expect(confirmConnection('copilot', api)).resolves.toBeUndefined();
});

it('posts to the provider test endpoint with optional test options', async () => {
  const fetcher = vi
    .fn<typeof fetch>()
    .mockResolvedValueOnce(Response.json({ csrf: 'csrf' }))
    .mockResolvedValueOnce(Response.json({ ok: true, message: 'Connected' }))
    .mockResolvedValueOnce(Response.json({ ok: true, message: 'Search completed' }));
  const api = new ProxyClient(fetcher);
  await api.login('admin');
  await api.testProvider('a/b');
  expect(fetcher.mock.calls[1]).toEqual([
    '/_proxy/api/providers/a%2Fb/test',
    expect.objectContaining({ method: 'POST', body: '{}' }),
  ]);
  await api.testProvider('brave', { input: 'Go programming language' });
  expect(fetcher.mock.calls[2]).toEqual([
    '/_proxy/api/providers/brave/test',
    expect.objectContaining({
      method: 'POST',
      body: JSON.stringify({ input: 'Go programming language' }),
    }),
  ]);
});
