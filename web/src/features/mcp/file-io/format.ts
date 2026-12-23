const number = new Intl.NumberFormat();
const decimal = new Intl.NumberFormat(undefined, { minimumFractionDigits: 2, maximumFractionDigits: 2 });
const storageUnits = ['bytes', 'KB', 'MB', 'GB', 'TB', 'PB'] as const;
const fullDate = new Intl.DateTimeFormat(undefined, { dateStyle: 'medium', timeStyle: 'medium' });
const listDate = new Intl.DateTimeFormat(undefined, { dateStyle: 'medium', timeStyle: 'short' });

/** formatExactBytes returns the full byte count, e.g. "12,345,678 bytes". */
export function formatExactBytes(bytes: number): string {
  return `${number.format(bytes)} bytes`;
}

/** formatStorageBytes returns a readable decimal size with two decimals, e.g. "12.35 MB"; sizes below 1 KB stay whole bytes. */
export function formatStorageBytes(bytes: number): string {
  if (bytes < 1_000) return formatExactBytes(bytes);

  let scale = 1_000;
  let unit = 1;
  // Promote values that would otherwise round to 1,000.00 in the smaller unit.
  while (unit < storageUnits.length - 1 && bytes >= scale * 1_000 - scale / 200) {
    scale *= 1_000;
    unit++;
  }
  return `${decimal.format(bytes / scale)} ${storageUnits[unit]}`;
}

/** formatTimestamp returns a local date and time with seconds, or the raw value when it is not a date. */
export function formatTimestamp(value: string): string {
  const parsed = new Date(value);
  return Number.isNaN(parsed.getTime()) ? value || '—' : fullDate.format(parsed);
}

/** formatListTimestamp returns a compact local date and time, or '' when the server sent no real time (it encodes that as year 1). */
export function formatListTimestamp(value: string): string {
  const parsed = new Date(value);
  return parsed.getTime() > 0 ? listDate.format(parsed) : '';
}
