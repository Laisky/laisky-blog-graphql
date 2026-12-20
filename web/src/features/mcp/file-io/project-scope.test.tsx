import '@testing-library/jest-dom/vitest';
import { act, cleanup, fireEvent, render, screen } from '@testing-library/react';
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest';

import { FileIOPage } from './page';
import { callFileAPI, callFileTool } from './client';
import { fileIOInputStorageKey } from './use-file-io-input-storage';

const auth = vi.hoisted(() => ({ apiKey: 'key-a', isToolConsoleLocked: false, sessionId: 1 }));
vi.mock('@/lib/api-key-context', () => ({ useApiKey: () => auth }));
vi.mock('./client', () => ({ callFileAPI: vi.fn(), callFileTool: vi.fn() }));
const api = vi.mocked(callFileAPI);
function field(label: string) { return screen.getByLabelText(label) as HTMLInputElement; }
function set(label: string, value: string) { fireEvent.change(field(label), { target: { value } }); }
async function tick() { await act(async () => { await vi.advanceTimersByTimeAsync(200); }); }
beforeEach(() => {
  vi.useFakeTimers(); window.localStorage.clear();
  Object.assign(auth, { apiKey: 'key-a', isToolConsoleLocked: false, sessionId: 1 });
  vi.spyOn(window, 'confirm').mockReturnValue(true);
  api.mockImplementation(async (key, _method, path) => {
    if (path === '/usage') return { tenant: { bytes: 0, files: 0 } };
    if (path === '/projects') return { projects: key === 'key-a' ? ['a-private', 'shared'] : ['b-private', 'shared'], has_more: false };
    throw new Error(`Unexpected path ${path}`);
  });
});
afterEach(() => { cleanup(); vi.useRealTimers(); vi.restoreAllMocks(); vi.clearAllMocks(); });

describe('FileIO page project and credential boundaries', () => {
  it('does not display an unowned legacy project or draft on first load', () => {
    window.localStorage.setItem('mcp.file_io.inputs.v1', JSON.stringify({ project: 'old-owner', writeContent: 'private draft' }));
    render(<FileIOPage />);
    expect(field('Project *').value).toBe(''); expect(field('Write Content (UTF-8)').value).toBe('');
    expect(screen.queryByDisplayValue('private draft')).toBeNull();
  });
  it('synchronously replaces the project, drafts, and visible suggestions when credentials change', async () => {
    window.localStorage.setItem(fileIOInputStorageKey('key-a')!, JSON.stringify({ project: 'shared', writeContent: 'a-draft' }));
    window.localStorage.setItem(fileIOInputStorageKey('key-b')!, JSON.stringify({ project: 'shared', writeContent: 'b-draft' }));
    const view = render(<FileIOPage />); fireEvent.focus(field('Project *')); await tick();
    expect(screen.getByRole('option', { name: 'a-private' })).toBeTruthy();
    auth.apiKey = 'key-b'; auth.sessionId += 1; view.rerender(<FileIOPage />);
    expect(field('Project *').value).toBe('shared'); expect(field('Write Content (UTF-8)').value).toBe('b-draft');
    expect(screen.queryByRole('listbox', { name: 'Existing projects' })).toBeNull();
    expect(screen.queryByRole('option', { name: 'a-private' })).toBeNull(); expect(screen.queryByDisplayValue('a-draft')).toBeNull();
    fireEvent.focus(field('Project *')); await tick();
    expect(screen.queryByRole('option', { name: 'a-private' })).toBeNull();
    expect(screen.getByRole('option', { name: 'b-private' })).toBeTruthy();
    expect(window.localStorage.getItem(fileIOInputStorageKey('key-b')!)).not.toContain('a-draft');
  });
  it('clears locked views without overwriting saved drafts and restores only the unlocking key', async () => {
    window.localStorage.setItem(fileIOInputStorageKey('key-a')!, JSON.stringify({ project: 'a-private', writeContent: 'a-draft' }));
    const view = render(<FileIOPage />); fireEvent.focus(field('Project *')); await tick();
    auth.isToolConsoleLocked = true; view.rerender(<FileIOPage />);
    expect(field('Project *').disabled).toBe(true); expect(field('Project *').value).toBe('');
    expect(field('Write Content (UTF-8)').value).toBe(''); expect(screen.queryByRole('listbox', { name: 'Existing projects' })).toBeNull();
    expect(screen.queryByRole('option', { name: 'a-private' })).toBeNull();
    expect(window.localStorage.getItem(fileIOInputStorageKey('key-a')!)).toContain('a-draft');
    auth.isToolConsoleLocked = false; view.rerender(<FileIOPage />);
    expect(field('Project *').value).toBe('a-private'); expect(field('Write Content (UTF-8)').value).toBe('a-draft');
  });
  it('aborts and ignores previous-session suggestions even when the same key reconnects', async () => {
    let resolve!: (value: unknown) => void;
    const fallback = api.getMockImplementation()!;
    api.mockImplementation((...args) => args[2] === '/projects'
      ? new Promise((done) => { resolve = done; }) : fallback(...args));
    const view = render(<FileIOPage />); fireEvent.focus(field('Project *')); await tick();
    const signal = api.mock.calls.find((call) => call[2] === '/projects')?.[3]?.signal;
    auth.sessionId += 1; view.rerender(<FileIOPage />);
    expect(signal?.aborted).toBe(true);
    await act(async () => resolve({ projects: ['previous-session'], has_more: false }));
    expect(screen.queryByText('previous-session')).toBeNull();
    expect(screen.queryByRole('listbox')).toBeNull();
  });
  it('keeps drafts when a project switch is declined and discards them only after acceptance', async () => {
    window.localStorage.setItem(fileIOInputStorageKey('key-a')!, JSON.stringify({ project: 'shared', writeContent: 'keep me' }));
    render(<FileIOPage />); fireEvent.focus(field('Project *')); await tick();
    vi.mocked(window.confirm).mockReturnValueOnce(false);
    fireEvent.click(screen.getByRole('option', { name: 'a-private' }));
    expect(field('Project *').value).toBe('shared'); expect(field('Write Content (UTF-8)').value).toBe('keep me');
    fireEvent.click(screen.getByRole('option', { name: 'a-private' }));
    expect(field('Project *').value).toBe('a-private'); expect(field('Write Content (UTF-8)').value).toBe('');
    set('Project *', 'shared');
    expect(field('Write Content (UTF-8)').value).toBe('');
    expect(callFileTool).not.toHaveBeenCalled();
  });
});

describe('FileIO storage usage', () => {
  it('shows storage and counts for the key, then the selected project', async () => {
    api.mockImplementation(async (_key, _method, path, opts) => {
      if (path === '/projects') return { projects: ['alpha'], has_more: false };
      return { tenant: { bytes: 12345, files: 12 }, ...(opts?.query?.project
        ? { project: { bytes: 0, files: 1 } } : {}) };
    });
    render(<FileIOPage />);
    await act(async () => {});
    expect(screen.getByText('12,345 bytes')).toBeVisible();
    expect(screen.getByText('Select a project to see its usage.')).toBeVisible();
    fireEvent.focus(field('Project *')); await tick();
    fireEvent.click(screen.getByRole('option', { name: 'alpha' }));
    await act(async () => {});
    const project = screen.getByRole('region', { name: 'Project: alpha' });
    expect(project).toHaveTextContent('0 bytes');
    expect(project).toHaveTextContent('Files1');
    expect(api).toHaveBeenCalledWith('key-a', 'GET', '/usage', { query: { project: 'alpha' }, signal: expect.any(AbortSignal) });
  });

  it('does not show a stale API-key response after credential change or lock', async () => {
    let resolveOld!: (value: unknown) => void;
    api.mockImplementation(async (key, _method, path) => {
      if (path !== '/usage') return { projects: [], has_more: false };
      if (key === 'key-a') return new Promise((resolve) => { resolveOld = resolve; });
      return { tenant: { bytes: 11, files: 1 } };
    });
    const view = render(<FileIOPage />);
    const first = api.mock.calls.find((call) => call[2] === '/usage')?.[3]?.signal;
    auth.apiKey = 'key-b'; auth.sessionId += 1; view.rerender(<FileIOPage />);
    expect(first?.aborted).toBe(true);
    await act(async () => resolveOld({ tenant: { bytes: 999, files: 99 } }));
    expect(screen.getByText('11 bytes')).toBeVisible();
    expect(screen.queryByText('999 bytes')).toBeNull();
    auth.isToolConsoleLocked = true; view.rerender(<FileIOPage />);
    expect(screen.queryByText('11 bytes')).toBeNull();
    expect(screen.queryByText('Storage usage')).toBeNull();
  });

  it('keeps browsing available if totals fail and lets the user retry', async () => {
    let available = false;
    api.mockImplementation(async (_key, _method, path) => {
      if (path !== '/usage') return { projects: [], has_more: false };
      if (!available) throw new Error('backend unavailable');
      return { tenant: { bytes: 21, files: 2 }, project: { bytes: 21, files: 2 } };
    });
    window.localStorage.setItem(fileIOInputStorageKey('key-a')!, JSON.stringify({ project: 'alpha' }));
    render(<FileIOPage />);
    await act(async () => {});
    expect(screen.getByText(/Storage usage is unavailable/)).toBeVisible();
    expect(screen.getByRole('button', { name: 'Refresh list' })).toBeEnabled();
    available = true;
    fireEvent.click(screen.getByRole('button', { name: 'Refresh usage' }));
    await act(async () => {});
    expect(screen.getAllByText('21 bytes')).toHaveLength(2);
  });
});
