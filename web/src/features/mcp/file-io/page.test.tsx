import '@testing-library/jest-dom/vitest';
import { act, cleanup, fireEvent, render, screen, waitFor, within } from '@testing-library/react';
import type { ReactNode } from 'react';
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest';
import { FileIOPage } from './page';
import { callFileAPI, callFileTool } from './client';
import { FileIORequestError } from './version-state';
import { fileIOInputStorageKey } from './use-file-io-input-storage';

const auth = vi.hoisted(() => ({ apiKey: 'test-key', isToolConsoleLocked: false }));
vi.mock('@/lib/api-key-context', () => ({ useApiKey: () => auth }));
vi.mock('./client', () => ({ callFileAPI: vi.fn(), callFileTool: vi.fn() }));
// Keep the tests focused on the console's request/state behavior, not Radix focus trapping.
vi.mock('@/components/ui/confirm-dialog', () => ({
  Dialog: ({ open, children, onOpenChange }: { open: boolean; children: ReactNode; onOpenChange: (open: boolean) => void }) => open ? <div>{children}<button onClick={() => onOpenChange(false)}>Close preview</button></div> : null,
  DialogContent: ({ children }: { children: ReactNode }) => <div>{children}</div>,
  DialogHeader: ({ children }: { children: ReactNode }) => <div>{children}</div>,
  DialogTitle: ({ children }: { children: ReactNode }) => <h2>{children}</h2>,
  DialogDescription: ({ children }: { children: ReactNode }) => <p>{children}</p>,
}));
const id = '76c3e40a3c4b4f5d9c2617d1b8094593';
const v1 = `${id}:1`, v2 = `${id}:2`, v9 = `${id}:9`;
const read = (content = 'base', version = v1) => ({ content, content_encoding: 'utf-8', version });
const entries = ['a', 'b'].map((name) => ({ name: `${name}.txt`, path: `/${name}.txt`, type: 'FILE', size: 4, created_at: '', updated_at: '' }));
const tool = vi.mocked(callFileTool);
const api = vi.mocked(callFileAPI);
function input(label: string, value: string) { fireEvent.change(screen.getByLabelText(label), { target: { value } }); }
function click(name: string) { fireEvent.click(screen.getByRole('button', { name, exact: true })); }
// Preview actions stay focusable while unavailable (aria-disabled); other buttons use the native attribute.
function enabled(name: string) {
  const button = screen.getByRole('button', { name, exact: true }) as HTMLButtonElement;
  return !button.disabled && button.getAttribute('aria-disabled') !== 'true';
}
async function openPreview() {
  click('Refresh list');
  await screen.findByRole('button', { name: 'a.txt' });
  click('a.txt');
  await waitFor(() => expect((screen.getByLabelText('File content') as HTMLTextAreaElement).value).toBe('base'));
  await waitFor(() => expect(enabled('Reload latest')).toBe(true));
}
function deferred<T>() {
  let resolve!: (value: T) => void;
  const promise = new Promise<T>((done) => { resolve = done; });
  return { promise, resolve };
}
beforeEach(() => {
  window.localStorage.clear();
  window.localStorage.setItem(fileIOInputStorageKey('test-key')!, JSON.stringify({ project: 'p' }));
  auth.apiKey = 'test-key'; auth.isToolConsoleLocked = false;
  vi.spyOn(window, 'confirm').mockReturnValue(true);
  tool.mockImplementation(async (_key, name) => {
    if (name === 'file_list') return { entries, has_more: false };
    if (name === 'file_read') return read();
    // A later stat must never replace the read's token.
    if (name === 'file_stat') return { ...entries[0], exists: true, version: v9 };
    if (name === 'file_write') return { bytes_written: 5, version: v2 };
    if (name === 'file_delete') return { deleted_count: 1 };
    if (name === 'file_rename') return { moved_count: 1 };
    throw new Error(`Unexpected tool ${name}`);
  });
  api.mockImplementation(async (_key, method, path) => {
    if (method === 'GET' && path === '/usage') return { tenant: { bytes: 8, files: 2 }, project: { bytes: 8, files: 2 } };
    if (method === 'GET' && path === '/projects') return { projects: ['p'], has_more: false };
    if (method === 'GET' && path === '/versions') return { versions: [{ id: '7', size: 3, created_at: '2026-01-01' }] };
    if (method === 'GET') return { ...read('old'), size: 3, created_at: '2026-01-01' };
    return { bytes_written: 5, version: v2 };
  });
});
afterEach(() => { cleanup(); vi.restoreAllMocks(); vi.clearAllMocks(); });

describe('FileIO page mandatory version workflow', () => {
  it('keeps a successful content snapshot editable when optional metadata fails', async () => {
    const implementation = tool.getMockImplementation()!;
    tool.mockImplementation((key, name, args) => name === 'file_stat'
      ? Promise.reject(new Error('metadata temporarily unavailable')) : implementation(key, name, args));
    render(<FileIOPage />); await openPreview();
    expect(screen.getByRole('note').textContent).toContain('Content loaded; optional metadata unavailable');
    expect(screen.queryByRole('alert')).toBeNull();
    input('File content', 'my edit'); click('Save');
    await waitFor(() => expect(api).toHaveBeenCalledWith('test-key', 'PUT', '/file', expect.objectContaining({
      headers: { 'If-Match': `"${v1}"` },
    })));
    await screen.findByText(/Saved 5 bytes/);
    expect(screen.queryByRole('note')).toBeNull();
  });
  it('ignores a late metadata failure from the previous file selection', async () => {
    const delayed = deferred<Record<string, unknown>>();
    const implementation = tool.getMockImplementation()!;
    tool.mockImplementation((key, name, args) => name === 'file_stat' && args.path === '/a.txt'
      ? delayed.promise.then(() => { throw new Error('old metadata failed'); })
      : name === 'file_read' && args.path === '/b.txt' ? Promise.resolve(read('B', v2)) : implementation(key, name, args));
    render(<FileIOPage />); click('Refresh list'); await screen.findByRole('button', { name: 'a.txt' });
    click('a.txt');
    await waitFor(() => expect(tool).toHaveBeenCalledWith('test-key', 'file_stat', { project: 'p', path: '/a.txt' }));
    click('b.txt');
    await waitFor(() => expect((screen.getByLabelText('File content') as HTMLTextAreaElement).value).toBe('B'));
    await act(async () => delayed.resolve({}));
    expect(screen.queryByRole('note')).toBeNull();
    expect(screen.queryByRole('alert')).toBeNull();
  });
  it('blocks unconditioned writes and explicitly creates with create_only', async () => {
    render(<FileIOPage />);
    input('Target Path', 'new.txt'); input('Write Content (UTF-8)', 'hello');
    expect(enabled('Write')).toBe(false);
    fireEvent.click(screen.getByLabelText('Create only (fail if the file exists)'));
    click('Write');
    await waitFor(() => expect(tool).toHaveBeenCalledWith('test-key', 'file_write', expect.objectContaining({ path: '/new.txt', create_only: true })));
    const args = tool.mock.calls.find((call) => call[1] === 'file_write')![2];
    expect(args).not.toHaveProperty('expected_version');
  });
  it.each(['APPEND', 'OVERWRITE', 'TRUNCATE'])('uses the reviewed version for %s and does not advance the standalone draft', async (mode) => {
    render(<FileIOPage />);
    input('Target Path', '/a.txt'); click('Read write base');
    await waitFor(() => expect(enabled('Write')).toBe(true));
    input('Write Mode', mode); input('Write Content (UTF-8)', 'hello');
    click('Write');
    await waitFor(() => expect(tool).toHaveBeenCalledWith('test-key', 'file_write', expect.objectContaining({ expected_version: v1, mode })));
    await waitFor(() => expect(enabled('Write')).toBe(false));
    expect((screen.getByLabelText('Write Content (UTF-8)') as HTMLTextAreaElement).value).toBe('hello');
  });
  it('confirms the write-base warning once per session instead of on every read', async () => {
    const confirm = vi.mocked(window.confirm);
    confirm.mockReturnValueOnce(false);
    render(<FileIOPage />);
    input('Target Path', '/a.txt'); input('Write Content (UTF-8)', 'my edit');
    click('Read write base');
    expect(confirm).toHaveBeenCalledTimes(1);
    expect(tool.mock.calls.filter((call) => call[1] === 'file_read')).toHaveLength(0);
    click('Read write base');
    await waitFor(() => expect(enabled('Write')).toBe(true));
    expect(confirm).toHaveBeenCalledTimes(2);
    click('Read write base');
    await waitFor(() => expect(tool.mock.calls.filter((call) => call[1] === 'file_read')).toHaveLength(2));
    expect(confirm).toHaveBeenCalledTimes(2);
    expect((screen.getByLabelText('Write Content (UTF-8)') as HTMLTextAreaElement).value).toBe('my edit');
    expect(screen.getByText(/Reading a new base keeps your draft/)).toBeTruthy();
  });
  it('preserves a rejected MCP draft and never silently reloads/retries', async () => {
    render(<FileIOPage />);
    input('Target Path', '/a.txt'); click('Read write base');
    await waitFor(() => expect(enabled('Write')).toBe(true));
    input('Write Content (UTF-8)', 'my edit');
    tool.mockRejectedValueOnce(new FileIORequestError('stale', 'VERSION_CONFLICT'));
    click('Write');
    await screen.findByText(/Version conflict:/);
    expect((screen.getByLabelText('Write Content (UTF-8)') as HTMLTextAreaElement).value).toBe('my edit');
    expect(tool.mock.calls.filter((call) => call[1] === 'file_read')).toHaveLength(1);
    expect(tool.mock.calls.filter((call) => call[1] === 'file_write')).toHaveLength(1);
  });
  it('uses the read token, not a later stat token, and keeps the successful response token for the next save', async () => {
    render(<FileIOPage />); await openPreview();
    input('File content', 'my edit'); click('Save');
    await waitFor(() => expect(api).toHaveBeenCalledWith('test-key', 'PUT', '/file', { body: { project: 'p', path: '/a.txt', content: 'my edit' }, headers: { 'If-Match': `"${v1}"` } }));
    await screen.findByText(/Saved 5 bytes/);
    input('File content', 'next edit'); click('Save');
    await waitFor(() => expect(api).toHaveBeenCalledWith('test-key', 'PUT', '/file', expect.objectContaining({ headers: { 'If-Match': `"${v2}"` } })));
    expect(tool.mock.calls.filter((call) => call[1] === 'file_read')).toHaveLength(1);
  });
  it('keeps the editor draft on HTTP 412 and 428 without replacing its base', async () => {
    render(<FileIOPage />); await openPreview();
    input('File content', 'keep my draft');
    api.mockRejectedValueOnce(new FileIORequestError('stale', undefined, 412));
    click('Save'); await screen.findByText(/Version conflict:/);
    expect((screen.getByLabelText('File content') as HTMLTextAreaElement).value).toBe('keep my draft');
    api.mockRejectedValueOnce(new FileIORequestError('missing', undefined, 428));
    click('Save'); await screen.findByText(/A file version is required/);
    const puts = api.mock.calls.filter((call) => call[1] === 'PUT');
    expect(puts).toHaveLength(2);
    puts.forEach((call) => expect(call[3]?.headers).toEqual({ 'If-Match': `"${v1}"` }));
  });
  it('keeps a large history ID exact in preview and restore URLs', async () => {
    const large = '9007199254740993';
    const implementation = api.getMockImplementation()!;
    api.mockImplementation((key, method, path, options) => method === 'GET' && path === '/versions'
      ? Promise.resolve({ versions: [{ id: large, size: 3, created_at: '2026-01-01' }] })
      : implementation(key, method, path, options));
    render(<FileIOPage />); await openPreview();
    await waitFor(() => expect((screen.getByLabelText('File history') as HTMLSelectElement).disabled).toBe(false));
    input('File history', large);
    await waitFor(() => expect(api).toHaveBeenCalledWith('test-key', 'GET', `/versions/${large}/content`, expect.anything()));
    await waitFor(() => expect(enabled('Restore as latest')).toBe(true));
    click('Restore as latest');
    await waitFor(() => expect(api).toHaveBeenCalledWith('test-key', 'POST', `/versions/${large}/restore`, expect.objectContaining({
      headers: { 'If-Match': `"${v1}"` },
    })));
  });
  it('restores read-only history against the observed live version, not the history ID', async () => {
    render(<FileIOPage />); await openPreview();
    await waitFor(() => expect((screen.getByLabelText('File history') as HTMLSelectElement).disabled).toBe(false));
    input('File history', '7');
    await waitFor(() => expect((screen.getByLabelText('File content') as HTMLTextAreaElement).value).toBe('old'));
    expect(enabled('Save')).toBe(false);
    await waitFor(() => expect(enabled('Restore as latest')).toBe(true));
    click('Restore as latest');
    await waitFor(() => expect(api).toHaveBeenCalledWith('test-key', 'POST', '/versions/7/restore', { body: { project: 'p', path: '/a.txt' }, headers: { 'If-Match': `"${v1}"` } }));
  });
  it('deletes only the reviewed file and exposes no recursive bypass', async () => {
    render(<FileIOPage />);
    input('Path To Delete', '/a.txt'); expect(enabled('Delete')).toBe(false);
    expect(screen.queryByLabelText('Recursive delete')).toBeNull();
    click('Read delete target'); await waitFor(() => expect(enabled('Delete')).toBe(true)); click('Delete');
    await waitFor(() => expect(tool).toHaveBeenCalledWith('test-key', 'file_delete', { project: 'p', path: '/a.txt', expected_version: v1 }));
  });
  it('requires both reviewed versions before replacing a rename destination', async () => {
    render(<FileIOPage />);
    input('Source Path', '/a.txt'); input('Destination Path', '/b.txt'); click('Read source');
    await waitFor(() => expect(enabled('Rename')).toBe(true));
    fireEvent.click(screen.getByLabelText('Replace an existing destination using its version'));
    expect(enabled('Rename')).toBe(false); click('Read destination');
    await waitFor(() => expect(enabled('Rename')).toBe(true)); click('Rename');
    await waitFor(() => expect(tool).toHaveBeenCalledWith('test-key', 'file_rename', {
      project: 'p', from_path: '/a.txt', to_path: '/b.txt', overwrite: true, expected_version: v1, expected_destination_version: v1,
    }));
  });

  it('moves an equal textual path across projects and opens the destination with its new version', async () => {
    const impl = tool.getMockImplementation()!;
    tool.mockImplementation((key, name, args) => name === 'file_read' && args.project === 'archive'
      ? Promise.resolve(read('moved content', v2)) : impl(key, name, args));
    render(<FileIOPage />);
    expect((screen.getByLabelText('Destination Project') as HTMLInputElement).value).toBe('p');
    input('Source Path', '/a.txt'); input('Destination Path', '/a.txt'); input('Destination Project', 'archive');
    click('Read source');
    await waitFor(() => expect(enabled('Rename')).toBe(true)); click('Rename');
    await waitFor(() => expect(tool).toHaveBeenCalledWith('test-key', 'file_rename', {
      project: 'p', target_project: 'archive', from_path: '/a.txt', to_path: '/a.txt',
      expected_version: v1, overwrite: false, destination_must_not_exist: true,
    }));
    await screen.findByText(/Moved 1 file.*p:\/a.txt to archive:\/a.txt/);
    await waitFor(() => expect(enabled('Open destination')).toBe(true));
    click('Open destination');
    await waitFor(() => expect((screen.getByLabelText('File content') as HTMLTextAreaElement).value).toBe('moved content'));
    expect(tool).toHaveBeenCalledWith('test-key', 'file_read', { project: 'archive', path: '/a.txt', offset: 0, length: -1 });
    expect(tool).toHaveBeenCalledWith('test-key', 'file_list', expect.objectContaining({ project: 'archive' }));
    input('File content', 'edited'); click('Save');
    await waitFor(() => expect(api).toHaveBeenCalledWith('test-key', 'PUT', '/file', {
      body: { project: 'archive', path: '/a.txt', content: 'edited' }, headers: { 'If-Match': `"${v2}"` },
    }));
  });
  it('discards late target-project observations and only submits the chosen project token', async () => {
    const old = deferred<ReturnType<typeof read>>();
    const impl = tool.getMockImplementation()!;
    tool.mockImplementation((key, name, args) => name === 'file_read' && args.project === 'old'
      ? old.promise : name === 'file_read' && args.project === 'archive'
      ? Promise.resolve(read('target', v2)) : impl(key, name, args));
    render(<FileIOPage />);
    input('Source Path', '/a.txt'); input('Destination Path', '/b.txt');
    click('Read source'); await waitFor(() => expect(enabled('Rename')).toBe(true));
    fireEvent.click(screen.getByLabelText('Replace an existing destination using its version'));
    input('Destination Project', 'old'); click('Read destination');
    input('Destination Project', 'archive');
    await act(async () => { old.resolve(read('stale target', v9)); });
    expect(enabled('Rename')).toBe(false);
    click('Read destination'); await waitFor(() => expect(enabled('Rename')).toBe(true)); click('Rename');
    await waitFor(() => expect(tool).toHaveBeenCalledWith('test-key', 'file_rename', {
      project: 'p', target_project: 'archive', from_path: '/a.txt', to_path: '/b.txt',
      expected_version: v1, overwrite: true, expected_destination_version: v2,
    }));
  });
  it('reports rename quota errors without refreshing or discarding drafts', async () => {
    const impl = tool.getMockImplementation()!;
    tool.mockImplementation((key, name, args) => name === 'file_rename'
      ? Promise.reject(new FileIORequestError('quota', 'QUOTA_EXCEEDED')) : impl(key, name, args));
    render(<FileIOPage />); await openPreview();
    input('File content', 'unfinished draft');
    input('Source Path', '/a.txt'); input('Destination Path', '/b.txt'); input('Destination Project', 'archive');
    click('Read source'); await waitFor(() => expect(enabled('Rename')).toBe(true)); click('Rename');
    await screen.findByText(/destination project does not have enough storage/);
    expect((screen.getByLabelText('File content') as HTMLTextAreaElement).value).toBe('unfinished draft');
    expect(screen.queryByRole('button', { name: 'Open destination' })).toBeNull();
  });
  it('invalidates reviewed versions immediately when a form path changes', async () => {
    render(<FileIOPage />); input('Target Path', '/a.txt'); click('Read write base');
    await waitFor(() => expect(enabled('Write')).toBe(true));
    input('Target Path', '/b.txt'); expect(enabled('Write')).toBe(false);
    input('Target Path', '/a.txt'); expect(enabled('Write')).toBe(false);
  });
  it('ignores an older read that completes after selecting another file', async () => {
    const old = deferred<ReturnType<typeof read>>();
    const implementation = tool.getMockImplementation()!;
    tool.mockImplementation((key, name, args) => name === 'file_read' && args.path === '/a.txt' ? old.promise : name === 'file_read' ? Promise.resolve(read('B')) : implementation(key, name, args));
    render(<FileIOPage />); click('Refresh list'); await screen.findByRole('button', { name: 'a.txt' });
    click('a.txt'); click('b.txt');
    await waitFor(() => expect((screen.getByLabelText('File content') as HTMLTextAreaElement).value).toBe('B'));
    await act(async () => old.resolve(read('late A')));
    expect((screen.getByLabelText('File content') as HTMLTextAreaElement).value).toBe('B');
  });
  it.each(['project', 'apiKey', 'locked'])('drops pending read state when %s changes', async (scope) => {
    const old = deferred<ReturnType<typeof read>>();
    const implementation = tool.getMockImplementation()!;
    tool.mockImplementation((key, name, args) => name === 'file_read' ? old.promise : implementation(key, name, args));
    const view = render(<FileIOPage />);
    input('Target Path', '/a.txt'); click('Read write base');
    if (scope === 'project') input('Project *', 'other');
    else { if (scope === 'apiKey') auth.apiKey = 'other-key'; else auth.isToolConsoleLocked = true; view.rerender(<FileIOPage />); }
    await act(async () => old.resolve(read()));
    expect(enabled('Write')).toBe(false);
    expect(screen.queryByText(/Read version:/)).toBeNull();
  });
  it('lists same-path search hits from the project and @DEFAULT, opening only the own-project hit', async () => {
    window.localStorage.setItem(fileIOInputStorageKey('test-key')!, JSON.stringify({ project: 'work' }));
    const hit = { file_path: '/notes.md', file_seek_start_bytes: 0, file_seek_end_bytes: 12, score: 0.9 };
    const implementation = tool.getMockImplementation()!;
    tool.mockImplementation((key, name, args) => name === 'file_search' ? Promise.resolve({ chunks: [
      { ...hit, chunk_content: 'work override', project: 'work' },
      { ...hit, chunk_content: 'shared default', project: '@DEFAULT', score: 0.8 },
      { ...hit, file_path: '/plain.md', chunk_content: 'no project field', score: 0.7 },
    ] }) : implementation(key, name, args));
    const consoleError = vi.spyOn(console, 'error');
    render(<FileIOPage />);
    input('Search Query', 'notes'); click('Search');
    const defaultHit = (await screen.findByText('shared default')).parentElement!;
    const ownHit = screen.getByText('work override').parentElement!;
    const plainHit = screen.getByText('no project field').parentElement!;
    expect(tool).toHaveBeenCalledWith('test-key', 'file_search', expect.objectContaining({ project: 'work', query: 'notes' }));
    // Both same-path hits render under distinct keys.
    expect(consoleError.mock.calls.some((call) => call.some((arg) => String(arg).includes('same key')))).toBe(false);
    // The @DEFAULT hit names its project and cannot be opened through "work", which would read the override.
    expect(within(defaultHit).getByText('@DEFAULT')).toBeTruthy();
    expect(within(defaultHit).getByText('Stored in @DEFAULT — select that project to open it.')).toBeTruthy();
    expect(within(defaultHit).queryByRole('button', { name: '/notes.md' })).toBeNull();
    // Hits stored in the workspace project, or carrying no project, keep the preview link and need no badge.
    expect(within(ownHit).queryByText(/Stored in/)).toBeNull();
    expect(within(plainHit).queryByText(/Stored in/)).toBeNull();
    expect(within(plainHit).getByRole('button', { name: '/plain.md' })).toBeTruthy();
    fireEvent.click(within(ownHit).getByRole('button', { name: '/notes.md' }));
    await waitFor(() => expect(tool).toHaveBeenCalledWith('test-key', 'file_read', { project: 'work', path: '/notes.md', offset: 0, length: -1 }));
  });
  it('does not persist observed version tokens with stored draft inputs', async () => {
    render(<FileIOPage />); input('Target Path', '/a.txt'); click('Read write base');
    await waitFor(() => expect(enabled('Write')).toBe(true));
    input('Write Content (UTF-8)', 'draft');
    const saved = window.localStorage.getItem(fileIOInputStorageKey('test-key')!)!;
    expect(saved).toContain('draft'); expect(saved).not.toContain(v1);
  });
});

describe('FileIO preview layout', () => {
  const editor = () => screen.getByLabelText('File content') as HTMLTextAreaElement;
  const before = (first: Node, second: Node) => Boolean(first.compareDocumentPosition(second) & Node.DOCUMENT_POSITION_FOLLOWING);
  const scroller = () => editor().closest('[data-preview-scroll]')!;

  it('pins the compact actions above the scroller and opens the scrolled body with their feedback', async () => {
    const implementation = tool.getMockImplementation()!;
    tool.mockImplementation((key, name, args) => name === 'file_stat'
      ? Promise.reject(new Error('metadata temporarily unavailable')) : implementation(key, name, args));
    const apiImplementation = api.getMockImplementation()!;
    api.mockImplementation((key, method, path, options) => method === 'PUT'
      ? Promise.reject(new Error('save rejected')) : apiImplementation(key, method, path, options));
    render(<FileIOPage />); await openPreview();
    const toolbar = screen.getByRole('group', { name: 'File actions' });
    for (const name of ['Reload latest', 'Restore as latest', 'Save']) {
      expect(toolbar.contains(screen.getByRole('button', { name, exact: true }))).toBe(true);
    }
    expect(toolbar.contains(screen.getByLabelText('File history'))).toBe(true);
    expect(toolbar.closest('[data-preview-scroll]')).toBeNull();
    expect(scroller()).not.toBeNull();

    input('File content', 'my edit');
    expect(toolbar.contains(screen.getByText('Unsaved changes'))).toBe(true);
    click('Save');
    const alert = await screen.findByRole('alert');
    expect(alert.textContent).toContain('save rejected');
    // Feedback of any length scrolls with the body, before the editor, so it can never take the editor's room.
    for (const message of [alert, screen.getByRole('note')]) {
      expect(scroller().contains(message)).toBe(true);
      expect(message.closest('[data-preview-notice]')).not.toBeNull();
      expect(before(message, editor())).toBe(true);
    }
  });

  it('keeps preview actions focusable but inert while a save is in flight', async () => {
    const pending = deferred<{ bytes_written: number; version: string }>();
    const implementation = api.getMockImplementation()!;
    api.mockImplementation((key, method, path, options) => method === 'PUT' ? pending.promise : implementation(key, method, path, options));
    render(<FileIOPage />); await openPreview();
    input('File content', 'my edit');
    const save = screen.getByRole('button', { name: 'Save', exact: true });
    save.focus();
    click('Save');
    await waitFor(() => expect(save).toHaveAttribute('aria-disabled', 'true'));
    // A natively disabled focused control drops focus to the document; these stay focusable instead.
    for (const control of [save, screen.getByRole('button', { name: 'Reload latest', exact: true }), screen.getByLabelText('File history')]) {
      expect((control as HTMLButtonElement).disabled).toBe(false);
      expect(control).toHaveAttribute('aria-disabled', 'true');
    }
    expect(document.activeElement).toBe(save);
    click('Save'); click('Reload latest');
    input('File history', '7');
    expect(api.mock.calls.filter((call) => call[1] === 'PUT')).toHaveLength(1);
    expect(api.mock.calls.filter((call) => String(call[2]).startsWith('/versions/'))).toHaveLength(0);
    expect(tool.mock.calls.filter((call) => call[1] === 'file_read')).toHaveLength(1);
    expect((screen.getByLabelText('File history') as HTMLSelectElement).value).toBe('current');

    await act(async () => pending.resolve({ bytes_written: 7, version: v2 }));
    await screen.findByText(/Saved 7 bytes/);
    expect(document.activeElement).toBe(save);
  });

  it('sizes the editor to its content instead of a fixed row count', async () => {
    render(<FileIOPage />); await openPreview();
    // jsdom has no layout; preview.browser.test.tsx measures the real behavior. These classes are its contract.
    expect(editor().hasAttribute('rows')).toBe(false);
    expect(editor().className.split(/\s+/)).toEqual(expect.arrayContaining(['grow', 'shrink-0', '[field-sizing:content]']));
  });
});

it.each([
  [0, '0 bytes', '0 bytes'],
  [999, '999 bytes', '999 bytes'],
  [1_000, '1.00 KB', '1,000 bytes'],
  [12_345, '12.35 KB', '12,345 bytes'],
  [999_994, '999.99 KB', '999,994 bytes'],
  [999_995, '1.00 MB', '999,995 bytes'],
  [12_345_678, '12.35 MB', '12,345,678 bytes'],
  [1_500_000_000, '1.50 GB', '1,500,000,000 bytes'],
  [1_000_000_000_000, '1.00 TB', '1,000,000,000,000 bytes'],
  [Number.MAX_SAFE_INTEGER, '9.01 PB', '9,007,199,254,740,991 bytes'],
])('shows %i bytes in readable units and preserves the exact total', async (bytes, display, exact) => {
  const fallback = api.getMockImplementation()!;
  api.mockImplementation(async (...args) => {
    if (args[2] === '/usage') return { tenant: { bytes, files: 10 }, project: { bytes, files: 2 } };
    return fallback(...args);
  });

  render(<FileIOPage />);

  const totals = await screen.findAllByText(display, { exact: true });
  expect(totals).toHaveLength(2);
  expect(totals[0]).toHaveAttribute('title', exact);
  expect(totals[1]).toHaveAttribute('title', exact);
  expect(screen.getByRole('region', { name: 'Current API key · All projects' })).toHaveTextContent('Files10');
  expect(screen.getByRole('region', { name: 'Project: p' })).toHaveTextContent('Files2');
});

it('refreshes storage totals after a successful write without a manual reload', async () => {
  const fallback = api.getMockImplementation()!;
  let saved = false;
  api.mockImplementation(async (...args) => {
    if (args[2] === '/usage') {
      const usage = { bytes: saved ? 21 : 8, files: 2 };
      return { tenant: usage, project: usage };
    }
    const result = await fallback(...args);
    if (args[1] === 'PUT' && args[2] === '/file') saved = true;
    return result;
  });
  render(<FileIOPage />);
  expect(await screen.findAllByText('8 bytes')).toHaveLength(2);
  await openPreview();
  input('File content', 'updated');
  click('Save');
  expect(await screen.findAllByText('21 bytes')).toHaveLength(2);
});

it('refreshes the current project totals when a write finishes after switching projects', async () => {
  const store = deferred<{ bytes_written: number; version: string }>();
  const fallback = api.getMockImplementation()!;
  let committed = false;
  api.mockImplementation(async (...args) => {
    if (args[2] === '/projects') return { projects: ['p', 'q'], has_more: false };
    if (args[2] === '/usage') {
      return { tenant: { bytes: committed ? 21 : 8, files: 2 }, project: { bytes: 5, files: 1 } };
    }
    if (args[1] === 'PUT' && args[2] === '/file') return store.promise;
    return fallback(...args);
  });
  render(<FileIOPage />);
  await openPreview();
  input('File content', 'updated');
  click('Save');
  await waitFor(() => expect(api).toHaveBeenCalledWith('test-key', 'PUT', '/file', expect.anything()));
  fireEvent.focus(screen.getByLabelText('Project *'));
  fireEvent.click(await screen.findByRole('option', { name: 'q' }));
  expect(await screen.findByRole('region', { name: 'Project: q' })).toHaveTextContent('5 bytes');
  expect(screen.getByText('8 bytes')).toBeVisible();
  await act(async () => {
    committed = true;
    store.resolve({ bytes_written: 7, version: v2 });
  });
  expect(await screen.findByText('21 bytes')).toBeVisible();
  expect(screen.getByRole('region', { name: 'Project: q' })).toHaveTextContent('5 bytes');
});

it('shows the last modified time and readable size beside each file name', async () => {
  const fallback = tool.getMockImplementation()!;
  const listed = [
    { name: 'docs', path: '/docs', type: 'DIRECTORY', size: 0, created_at: '0001-01-01T00:00:00Z', updated_at: '2026-06-15T12:00:00Z' },
    { name: 'big.bin', path: '/big.bin', type: 'FILE', size: 12_345_678, created_at: '2026-01-01T12:00:00Z', updated_at: '2026-03-15T12:00:00Z' },
    { name: 'note.md', path: '/note.md', type: 'FILE', size: 1_536, created_at: '', updated_at: '' },
  ];
  tool.mockImplementation(async (...args) => args[1] === 'file_list' ? { entries: listed, has_more: false } : fallback(...args));
  render(<FileIOPage />);
  click('Refresh list');

  // The name alone stays the accessible name; the metadata is its description.
  const big = await screen.findByRole('button', { name: 'big.bin' });
  expect(big).toHaveAccessibleDescription(/2026.*12[.,]35 MB$/);
  expect(big.querySelector('time')).toHaveAttribute('datetime', '2026-03-15T12:00:00Z');
  expect(within(big).getByText(/12[.,]35 MB/).parentElement).toHaveClass('text-muted-foreground');

  // A file without a usable time still shows its size.
  const note = screen.getByRole('button', { name: 'note.md' });
  expect(note.querySelector('time')).toBeNull();
  expect(note).toHaveAccessibleDescription(/^1[.,]54 KB$/);

  // A folder is synthesized: it has a newest-file time but no size of its own.
  const docs = screen.getByRole('button', { name: 'docs' });
  expect(docs.querySelector('time')).toHaveAttribute('datetime', '2026-06-15T12:00:00Z');
  expect(docs).not.toHaveTextContent(/bytes|KB/);
});
