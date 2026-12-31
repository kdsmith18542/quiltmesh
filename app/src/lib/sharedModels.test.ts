import { describe, expect, it } from 'vitest';
import {
  capacityForModel,
  describeAvailability,
  describeSharedError,
  describeWaiting,
  largestLocalFit,
} from './sharedModels';
import type { ApiCapacity, ApiCapacityModel } from './daemon';
import type { Model } from '../types';

const model = (overrides: Partial<ApiCapacityModel> = {}): ApiCapacityModel => ({
  manifest: `man:${'ab'.repeat(32)}`,
  layers: 36,
  covered: 36,
  free: true,
  waiting: 0,
  needed: 0,
  ...overrides,
});

const catalogue: Model[] = [
  {
    id: 'small',
    name: 'Small',
    family: 'Test',
    variant: 'q4',
    description: '',
    sizeBytes: 1_000_000_000,
    vramGb: 1,
    ramGb: 1,
    context: '4K',
    license: 'MIT',
    source: 'test',
    trust: 'test',
    tags: [],
  },
  {
    id: 'medium',
    name: 'Medium',
    family: 'Test',
    variant: 'q4',
    description: '',
    sizeBytes: 4_000_000_000,
    vramGb: 3,
    ramGb: 5,
    context: '4K',
    license: 'MIT',
    source: 'test',
    trust: 'test',
    tags: [],
  },
  {
    id: 'huge',
    name: 'Huge',
    family: 'Test',
    variant: 'q4',
    description: '',
    sizeBytes: 30_000_000_000,
    vramGb: 20,
    ramGb: 32,
    context: '4K',
    license: 'MIT',
    source: 'test',
    trust: 'test',
    tags: [],
  },
  {
    id: 'embed',
    name: 'Embed',
    family: 'Test',
    variant: 'q4',
    description: '',
    sizeBytes: 2_000_000_000,
    vramGb: 1,
    ramGb: 1,
    context: '4K',
    license: 'MIT',
    source: 'test',
    trust: 'test',
    tags: [],
    class: 'embedding',
  },
];

describe('describeAvailability', () => {
  it('explains how many more donors are needed', () => {
    expect(describeAvailability(model({ covered: 10, free: false, needed: 4 }))).toEqual({
      ready: false,
      label: 'Needs 4 more donors',
    });
    expect(describeAvailability(model({ covered: 30, free: false, needed: 1 }))).toEqual({
      ready: false,
      label: 'Needs 1 more donor',
    });
  });

  it('marks a free fully covered model ready, but says it may be slow', () => {
    expect(describeAvailability(model())).toEqual({
      ready: true,
      label: 'Ready in Shared mode · may be slow',
    });
  });

  it('is not ready while all covered routes are busy', () => {
    const view = describeAvailability(model({ free: false, waiting: 2 }));
    expect(view.ready).toBe(false);
    expect(view.label).toBeTruthy();
  });

  it('is not ready when capacity is unavailable', () => {
    const view = describeAvailability(undefined);
    expect(view.ready).toBe(false);
    expect(view.label).toBeTruthy();
  });
});

describe('Shared chat copy', () => {
  it('shows the place in line', () => {
    expect(describeWaiting(4)).toBe("Busy, you're number 4 in line");
  });

  it('explains a full Shared mode and missing donors', () => {
    expect(describeSharedError('full')).toBe('Shared mode is full right now, try again soon');
    expect(describeSharedError('no_route', 4)).toBe('Needs 4 more donors');
    expect(describeSharedError('no_route', 1)).toBe('Needs 1 more donor');
  });
});

describe('shared model helpers', () => {
  it('maps the planned models to the tracker capacity entries in fill order', () => {
    const cap: ApiCapacity = {
      models: [
        model({ layers: 36 }),
        model({ layers: 40 }),
        model({ layers: 47 }),
        model({ layers: 52 }),
        model({ layers: 32 }),
        model({ layers: 27 }),
        model({ layers: 24 }),
      ],
      donors: { helping: 2, busy: 0, fetching: 0, waiting: 0 },
    };
    expect(capacityForModel('qwen3-8b-q4km', cap)?.layers).toBe(36);
    expect(capacityForModel('qwen4-35b-a3b-q4km', cap)?.layers).toBe(40);
    expect(capacityForModel('glm-4.7-flash-q4km', cap)?.layers).toBe(47);
    expect(capacityForModel('muse-glimmer-1.5-30b-q4k', cap)?.layers).toBe(52);
    expect(capacityForModel('qwen3.5-9b-q4km', cap)?.layers).toBe(32);
    expect(capacityForModel('kimi-linear-48b-a3b-q4km', cap)?.layers).toBe(27);
    expect(capacityForModel('inkling-2-mini-iq4nl', cap)?.layers).toBe(24);
    expect(capacityForModel('qwen3-0.6b-q8', cap)).toBeUndefined();
  });

  it('picks the largest non-embedding catalogue model that fits this PC', () => {
    const pick = largestLocalFit(catalogue, { vramGb: 4, ramTotalBytes: 8 * 1024 ** 3 });
    expect(pick?.id).toBe('medium');
    const small = largestLocalFit(catalogue, { vramGb: 0, ramTotalBytes: 2 * 1024 ** 3 });
    expect(small?.id).toBe('small');
  });
});
