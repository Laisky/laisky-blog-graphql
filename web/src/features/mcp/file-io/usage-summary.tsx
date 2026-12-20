import { useEffect, useState } from 'react';

import { Button } from '@/components/ui/button';
import { Card, CardContent, CardDescription, CardHeader, CardTitle } from '@/components/ui/card';

import { callFileAPI } from './client';

type StorageUsage = { bytes: number; files: number };
type Usage = { tenant: StorageUsage; project?: StorageUsage };
type LoadState = { kind: 'loading' } | { kind: 'error' } | { kind: 'ready'; usage: Usage };
const number = new Intl.NumberFormat();
const decimal = new Intl.NumberFormat(undefined, { minimumFractionDigits: 2, maximumFractionDigits: 2 });
const storageUnits = ['bytes', 'KB', 'MB', 'GB', 'TB', 'PB'] as const;

function formatStorageBytes(bytes: number): string {
  if (bytes < 1_000) return `${number.format(bytes)} bytes`;

  let scale = 1_000;
  let unit = 1;
  // Promote values that would otherwise round to 1,000.00 in the smaller unit.
  while (unit < storageUnits.length - 1 && bytes >= scale * 1_000 - scale / 200) {
    scale *= 1_000;
    unit++;
  }
  return `${decimal.format(bytes / scale)} ${storageUnits[unit]}`;
}

function isStorageUsage(value: unknown): value is StorageUsage {
  if (!value || typeof value !== 'object') return false;
  const { bytes, files } = value as Partial<StorageUsage>;
  return typeof bytes === 'number' && Number.isSafeInteger(bytes) && bytes >= 0
    && typeof files === 'number' && Number.isSafeInteger(files) && files >= 0;
}

function UsageTotals({ label, usage }: { label: string; usage: StorageUsage }) {
  return <section aria-label={label} className="rounded-md border border-border/60 p-3">
    <h3 className="mb-2 break-words text-sm font-medium">{label}</h3>
    <dl className="grid grid-cols-2 gap-4">
      <div><dt className="text-xs text-muted-foreground">Storage used</dt><dd className="font-medium tabular-nums" title={`${number.format(usage.bytes)} bytes`}>{formatStorageBytes(usage.bytes)}</dd></div>
      <div><dt className="text-xs text-muted-foreground">Files</dt><dd className="font-medium tabular-nums">{number.format(usage.files)}</dd></div>
    </dl>
  </section>;
}

/** FileUsageSummary is mounted inside the existing credential and project boundaries. */
export function FileUsageSummary({ apiKey, project, revision }: { apiKey: string; project: string; revision: number }) {
  const [refresh, setRefresh] = useState(0);
  const [snapshot, setSnapshot] = useState<{ revision: number; refresh: number; result: LoadState }>();
  const state: LoadState = snapshot?.revision === revision && snapshot.refresh === refresh ? snapshot.result : { kind: 'loading' };

  useEffect(() => {
    const controller = new AbortController();
    const options = { signal: controller.signal, ...(project ? { query: { project } } : {}) };
    function finish(result: LoadState) {
      if (!controller.signal.aborted) setSnapshot({ revision, refresh, result });
    }
    void callFileAPI<Usage>(apiKey, 'GET', '/usage', options)
      .then((usage) => {
        if (!isStorageUsage(usage?.tenant) || (project && !isStorageUsage(usage.project))) {
          finish({ kind: 'error' });
          return;
        }
        finish({ kind: 'ready', usage });
      }, () => finish({ kind: 'error' }));
    return () => controller.abort();
  }, [apiKey, project, refresh, revision]);

  return <Card className="border border-border/60 bg-card">
    <CardHeader className="flex flex-row items-start justify-between gap-3 space-y-0">
      <div><CardTitle className="text-xl">Storage usage</CardTitle>
        <CardDescription>Live files only. Inherited @DEFAULT files count in @DEFAULT, not in each project.</CardDescription></div>
      <Button variant="outline" size="sm" onClick={() => setRefresh((value) => value + 1)}
        disabled={state.kind === 'loading'}>Refresh usage</Button>
    </CardHeader>
    <CardContent aria-live="polite" aria-busy={state.kind === 'loading'}>
      {state.kind === 'loading' && <p className="text-sm text-muted-foreground">Loading storage usage…</p>}
      {state.kind === 'error' && <p className="text-sm text-muted-foreground">Storage usage is unavailable. You can still use the file browser.</p>}
      {state.kind === 'ready' && <div className="grid gap-3 sm:grid-cols-2">
        <UsageTotals label="Current API key · All projects" usage={state.usage.tenant} />
        {state.usage.project
          ? <UsageTotals label={`Project: ${project}`} usage={state.usage.project} />
          : <p className="self-center text-sm text-muted-foreground">Select a project to see its usage.</p>}
      </div>}
    </CardContent>
  </Card>;
}
