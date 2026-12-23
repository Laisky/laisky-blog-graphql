import { describe, expect, it } from 'vitest';

import { formatListTimestamp, formatStorageBytes } from './format';

// Digits are compared without separators that depend on the machine's locale.
const plain = (value: string) => value.replace(',', '.');

describe('formatStorageBytes', () => {
  it.each([
    [0, '0 bytes'],
    [999, '999 bytes'],
    [1_000, '1.00 KB'],
    [1_536, '1.54 KB'],
    [999_994, '999.99 KB'],
    [999_995, '1.00 MB'],
    [12_345_678, '12.35 MB'],
    [5_000_000_000, '5.00 GB'],
  ])('formats %i as %s', (bytes, expected) => {
    expect(plain(formatStorageBytes(bytes))).toBe(expected);
  });
});

describe('formatListTimestamp', () => {
  it('formats a real timestamp', () => {
    expect(formatListTimestamp('2026-06-15T12:34:56Z')).toContain('2026');
  });
  it.each(['', 'not a date', '0001-01-01T00:00:00Z'])('has nothing to show for %j', (value) => {
    expect(formatListTimestamp(value)).toBe('');
  });
});
