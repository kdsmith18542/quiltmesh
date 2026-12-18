import { describe, expect, it } from 'vitest';
import { catalogue, filterCatalogue, getFit } from '../data/catalog';
import { etaSeconds, formatBytes, formatEta, formatSpeed } from './format';

describe('format helpers', () => {
  it('formats bytes in human units', () => {
    expect(formatBytes(639_446_688)).toBe('639 MB');
    expect(formatBytes(5_027_783_488)).toBe('5.03 GB');
    expect(formatBytes(512)).toBe('512 B');
  });

  it('formats speeds and ETA', () => {
    expect(formatSpeed(4.2)).toBe('4.2 Mbit/s');
    expect(formatSpeed(120.4)).toBe('120 Mbit/s');
    expect(etaSeconds(5_000_000_000, 100)).toBe(400);
    expect(formatEta(400)).toBe('6m 40s');
    expect(formatEta(0)).toBe('—');
  });
});

describe('catalogue helpers', () => {
  it('finds permissive models in the prototype catalogue', () => {
    expect(catalogue.length).toBeGreaterThan(0);
    for (const model of catalogue) {
      expect(model.license).toBe('Apache-2.0');
      expect(model.trust).toContain('verified');
    }
  });

  it('filters by search and fit', () => {
    expect(filterCatalogue(catalogue, 'qwen', 'all', []).length).toBe(3);
    expect(filterCatalogue(catalogue, '', 'downloaded', ['qwen3-0.6b-q8']).map((m) => m.id)).toEqual([
      'qwen3-0.6b-q8',
    ]);
    const fits = filterCatalogue(catalogue, '', 'fits', []);
    expect(fits.every((m) => m.vramGb <= 7)).toBe(true);
  });

  it('classifies tight and comfortable GPU fits', () => {
    expect(getFit(catalogue.find((m) => m.id === 'qwen3-0.6b-q8')!).tone).toBe('good');
    expect(getFit(catalogue.find((m) => m.id === 'qwen3-8b-q4km')!).tone).toBe('warn');
  });
});
