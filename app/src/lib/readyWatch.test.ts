// @vitest-environment jsdom
import { beforeEach, describe, expect, it } from 'vitest';
import type { ApiCapacityModel } from './daemon';
import { firstReady, loadWatched, saveWatched } from './readyWatch';

const KEY = 'quiltmesh.tell-me-when-ready';
const model = (covered: number, free: boolean): ApiCapacityModel => ({
  manifest: 'man:x', layers: 36, covered, free, waiting: 0, needed: covered < 36 ? 2 : 0,
});
const donors = { helping: 1, busy: 0, fetching: 0, waiting: 0 };

describe('readyWatch', () => {
  beforeEach(() => window.localStorage.clear());

  it('remembers the choice and leaves nothing behind once it is empty', () => {
    saveWatched(['qwen3-8b-q4km']);
    expect(loadWatched()).toEqual(['qwen3-8b-q4km']);
    saveWatched([]);
    expect(window.localStorage.getItem(KEY)).toBeNull();
  });

  it('ignores stored data it cannot use', () => {
    window.localStorage.setItem(KEY, '{');
    expect(loadWatched()).toEqual([]);
    window.localStorage.setItem(KEY, '["a", 1, null]');
    expect(loadWatched()).toEqual(['a']);
  });

  it('finds a model only when all its layers are covered and a route is free', () => {
    const watched = ['qwen3-8b-q4km', 'qwen4-35b-a3b-q4km'];
    expect(firstReady(watched, null)).toBeUndefined();
    expect(firstReady(watched, { models: [model(8, false), model(36, false)], donors })).toBeUndefined();
    expect(firstReady(watched, { models: [model(8, false), model(36, true)], donors })).toBe('qwen4-35b-a3b-q4km');
    expect(firstReady([], { models: [model(36, true)], donors })).toBeUndefined();
  });
});
