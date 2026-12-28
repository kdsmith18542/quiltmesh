import { describe, expect, it } from 'vitest';
import { filterCatalogue, getFit, getStorageWarning, hasGraphicsCard, trustDisclosure } from '../data/catalog';
import type { Model } from '../types';
import { etaSeconds, formatBytes, formatEta, formatSpeed } from './format';

const sampleModels: Model[] = [
  {
    id: 'qwen3-0.6b-q8',
    name: 'Qwen3 0.6B',
    family: 'Qwen3',
    variant: 'Q8_0 · 640 MB',
    description: 'Tiny and quick',
    sizeBytes: 639_446_688,
    vramGb: 1,
    ramGb: 2,
    context: '32K',
    license: 'Apache-2.0',
    source: 'test',
    trust: 'Built-in preview catalog',
    tags: ['Small & fast', 'Fits this PC'],
  },
  {
    id: 'qwen3-8b-q4km',
    name: 'Qwen3 8B',
    family: 'Qwen3',
    variant: 'Q4_K_M · 5.03 GB',
    description: 'Strong general assistant',
    sizeBytes: 5_027_783_488,
    vramGb: 6.5,
    ramGb: 8,
    context: '32K max · 4K on this PC',
    license: 'Apache-2.0',
    source: 'test',
    trust: 'Built-in preview catalog',
    tags: ['Best quality', 'General'],
  },
];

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
  it('filters by search and fit', () => {
    expect(filterCatalogue(sampleModels, 'qwen', 'all', [])).toHaveLength(2);
    expect(filterCatalogue(sampleModels, 'mistral', 'all', [])).toHaveLength(0);
    expect(filterCatalogue(sampleModels, '', 'downloaded', ['qwen3-0.6b-q8']).map((m) => m.id)).toEqual([
      'qwen3-0.6b-q8',
    ]);
    const fits = filterCatalogue(sampleModels, '', 'fits', []);
    expect(fits.every((m) => m.vramGb <= 7)).toBe(true);
  });

  it('classifies tight and comfortable GPU fits', () => {
    expect(getFit(sampleModels[0]).tone).toBe('good');
    expect(getFit(sampleModels[1]).tone).toBe('warn');
  });

  it('knows a PC without a graphics card', () => {
    expect(hasGraphicsCard({ gpu: 'Not detected', vramGb: 0 })).toBe(false);
    expect(hasGraphicsCard({ gpu: 'AMD Radeon', vramGb: 0 })).toBe(true);
  });

  it('uses the detected device for MoE starter-line fit guidance and disk warnings', () => {
    const starter: Model = {
      ...sampleModels[1],
      id: 'glm-4.7-flash-q4km',
      name: 'GLM-4.7-Flash',
      sizeBytes: 18_312_339_808,
      vramGb: 22,
      ramGb: 28,
      tags: ['Starter', 'MoE', 'Reasoning'],
      trust: 'Built-in starter catalog · maintainer approved',
    };
    const laptop = { vramGb: 4, ramTotalBytes: 16 * 1024 ** 3, diskFreeBytes: 10_000_000_000 };
    expect(getFit(starter, laptop).label).toBe('Too large for this PC');
    expect(getFit(starter, { vramGb: 24, ramTotalBytes: 64 * 1024 ** 3 }).label).toBe('Tight fit');
    expect(getFit(starter, { vramGb: 0, ramTotalBytes: 32 * 1024 ** 3 }).label).toBe('CPU only');
    expect(getFit({ ...starter, vramGb: 6, ramGb: 8 }, { vramGb: 4, ramTotalBytes: 16 * 1024 ** 3 }).label).toBe('Partly on GPU');
    expect(getStorageWarning(starter, laptop)).toContain('only 10.00 GB is free');
    expect(getStorageWarning(starter, { ...laptop, diskFreeBytes: 100_000_000_000 })).toBeNull();
    expect(filterCatalogue([...sampleModels, starter], '', 'starter', []).map((m) => m.id)).toEqual([
      'glm-4.7-flash-q4km',
    ]);
    expect(trustDisclosure(starter.trust)).toContain('Picked by the Quiltmesh maintainers');
    expect(trustDisclosure('Built-in preview catalog')).toContain('Built into the app');
    expect(trustDisclosure('Signed manifest · project tiler')).toContain('signature was checked');
  });
});
