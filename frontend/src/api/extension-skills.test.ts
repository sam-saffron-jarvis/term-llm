import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest';
import { AppStore } from '../stores/app-store';
import { testConfig } from '../stores/store-test-fixtures';
import { APIError } from './client';
import { extensionSkills } from './extension-skills';

let store: AppStore;

beforeEach(() => {
  localStorage.clear();
  store = new AppStore(testConfig);
});
afterEach(() => store.dispose());

const bodies = (spy: { mock: { calls: unknown[][] } }) =>
  spy.mock.calls.map(([path, init]) => [path, JSON.parse(String((init as RequestInit).body))]);

describe('extension skill files', () => {
  it('reads the catalog, recursive tree and strict text or bytes', async () => {
    const lint = { name: 'lint', source: 'user', editable: true, error: 'missing description' };
    const request = vi
      .spyOn(store.api, 'json')
      .mockResolvedValueOnce({ skills: [lint] })
      .mockResolvedValueOnce({ revision: 'tree', files: null })
      .mockResolvedValueOnce({ data: '/w==', revision: 'r', executable: true })
      .mockResolvedValueOnce({ data: '/w==', revision: 'r', executable: true });
    const ui = extensionSkills(store);
    expect(await ui.catalog()).toEqual([lint]);
    expect(await ui.files('lint')).toEqual({ revision: 'tree', files: [] });
    await expect(ui.read('lint', 'assets/x')).rejects.toThrow();
    expect(await ui.read('lint', 'assets/x', { encoding: 'bytes' })).toEqual({
      content: Uint8Array.of(255),
      revision: 'r',
      executable: true,
    });
    expect(bodies(request)).toEqual([
      ['/admin/skills/files', { op: 'catalog' }],
      ['/admin/skills/files', { op: 'files', name: 'lint' }],
      ['/admin/skills/files', { op: 'read', name: 'lint', path: 'assets/x' }],
      ['/admin/skills/files', { op: 'read', name: 'lint', path: 'assets/x' }],
    ]);
    expect(request.mock.calls[0]?.[2]).toMatchObject({ policy: 'mutation', auth: 'session' });
  });

  it('sends conditional mutations once and refreshes slash skills after commits', async () => {
    const receipt = { name: 'lint', revisions: { 'SKILL.md': 'next' } };
    const request = vi.spyOn(store.api, 'json').mockResolvedValue(receipt);
    const refresh = vi.spyOn(store, 'loadSkills').mockRejectedValue(new Error('offline'));
    const ui = extensionSkills(store);
    await expect(
      ui.create('lint', {
        'SKILL.md': '---\nname: lint\n---\n',
        'scripts/run.sh': { content: Uint8Array.of(0, 255), executable: true },
      }),
    ).resolves.toEqual(receipt);
    await ui.update(
      'lint',
      { 'notes.md': null, 'new.md': 'é' },
      {
        ifMatch: { 'notes.md': 'rev', 'new.md': null },
      },
    );
    await ui.rename('lint', 'linter', { revision: 'tree' });
    await ui.remove('linter', { revision: 'tree2' });
    expect(refresh).toHaveBeenCalledTimes(4);
    expect(bodies(request)).toEqual([
      [
        '/admin/skills/files',
        {
          op: 'create',
          name: 'lint',
          files: {
            'SKILL.md': { data: 'LS0tCm5hbWU6IGxpbnQKLS0tCg==' },
            'scripts/run.sh': { data: 'AP8=', executable: true },
          },
        },
      ],
      [
        '/admin/skills/files',
        {
          op: 'update',
          name: 'lint',
          files: { 'notes.md': null, 'new.md': { data: 'w6k=' } },
          ifMatch: { 'notes.md': 'rev', 'new.md': null },
        },
      ],
      ['/admin/skills/files', { op: 'rename', name: 'lint', newName: 'linter', revision: 'tree' }],
      ['/admin/skills/files', { op: 'remove', name: 'linter', revision: 'tree2' }],
    ]);
  });

  it('surfaces conflicts without retrying or refreshing', async () => {
    const conflict = new APIError('changed', 409);
    const request = vi.spyOn(store.api, 'json').mockRejectedValue(conflict);
    const refresh = vi.spyOn(store, 'loadSkills');
    await expect(
      extensionSkills(store).update(
        'lint',
        { 'SKILL.md': 'x' },
        { ifMatch: { 'SKILL.md': 'old' } },
      ),
    ).rejects.toBe(conflict);
    expect(request).toHaveBeenCalledOnce();
    expect(refresh).not.toHaveBeenCalled();
  });

  it('validates and previews drafts without refreshing', async () => {
    const request = vi
      .spyOn(store.api, 'json')
      .mockResolvedValueOnce({ valid: false, error: 'skill description is required' })
      .mockResolvedValueOnce({ skill: { name: 'lint' }, instructions: '# Skill: lint' });
    const refresh = vi.spyOn(store, 'loadSkills');
    const ui = extensionSkills(store);
    expect((await ui.validate({ 'SKILL.md': 'x' })).valid).toBe(false);
    expect((await ui.preview({ 'SKILL.md': 'x' }, 'main.go')).instructions).toBe('# Skill: lint');
    expect(bodies(request)).toEqual([
      ['/admin/skills/files', { op: 'validate', files: { 'SKILL.md': { data: 'eA==' } } }],
      [
        '/admin/skills/files',
        { op: 'preview', files: { 'SKILL.md': { data: 'eA==' } }, args: 'main.go' },
      ],
    ]);
    expect(refresh).not.toHaveBeenCalled();
  });
});
