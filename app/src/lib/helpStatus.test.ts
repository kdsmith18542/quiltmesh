import { describe, expect, it } from 'vitest';
import { describeHelp } from './helpStatus';

const now = new Date('2026-12-23T12:00:00Z');

describe('describeHelp', () => {
  it('returns null without a help status or while off', () => {
    expect(describeHelp(null, now)).toBeNull();
    expect(describeHelp(undefined, now)).toBeNull();
    expect(describeHelp({ state: 'off' }, now)).toBeNull();
  });

  it('shows waiting for work', () => {
    expect(describeHelp({ state: 'waiting' }, now)).toEqual({
      title: 'Shared mode on · waiting for work',
    });
  });

  it('says when a model piece could not be loaded', () => {
    expect(describeHelp({ state: 'waiting', reason: 'load_failed' }, now)).toEqual({
      title: "This PC couldn't load its model piece",
      detail: 'Trying again in a few minutes.',
    });
  });

  it('says why this PC has no model piece to help with', () => {
    expect(describeHelp({ state: 'waiting', reason: 'tracker' }, now)).toEqual({
      title: "Can't reach the tracker",
      detail: 'Trying again every minute.',
    });
    expect(describeHelp({ state: 'waiting', reason: 'refused' }, now)).toEqual({
      title: "This PC can't use the model piece it was offered",
      detail: 'Asking again within half an hour.',
    });
    expect(describeHelp({ state: 'waiting', reason: 'something new' }, now)).toEqual({
      title: 'Shared mode on · waiting for work',
    });
  });

  it('says when the processor stands in for the graphics card', () => {
    expect(
      describeHelp(
        {
          state: 'helping',
          model: 'qwen3-8b-q4km',
          layerStart: 12,
          layerEnd: 20,
          reason: 'gpu_failed',
          seenAt: '2026-12-23T11:59:00Z',
        },
        now,
      ),
    ).toEqual({
      title: 'Helping with Qwen3 8B, layers 12–20',
      detail: "Using the processor: the graphics card couldn't load this piece.",
    });
  });

  it('counts a missing first layer as 0', () => {
    expect(describeHelp({ state: 'helping', model: 'qwen3-8b-q4km', layerEnd: 35 }, now)).toEqual({
      title: 'Helping with Qwen3 8B, layers 0–35',
    });
  });

  it('shows fetch progress for the assigned model piece', () => {
    expect(
      describeHelp(
        {
          state: 'fetching',
          model: 'qwen3-8b-q4km',
          layerStart: 12,
          layerEnd: 20,
          bytes: 1000,
          fetchedBytes: 400,
        },
        now,
      ),
    ).toEqual({ title: 'Getting a piece of Qwen3 8B · 40%' });
  });

  it('shows what this PC is helping with and when it was last seen', () => {
    expect(
      describeHelp(
        {
          state: 'helping',
          model: 'qwen3-8b-q4km',
          layerStart: 12,
          layerEnd: 20,
          seenAt: '2026-12-23T11:59:00Z',
        },
        now,
      ),
    ).toEqual({
      title: 'Helping with Qwen3 8B, layers 12–20',
      detail: 'Seen by the network 1 minute ago',
    });
  });

  it('shows the last seen time in hours when it is older', () => {
    const view = describeHelp(
      {
        state: 'helping',
        model: 'qwen3-8b-q4km',
        layerStart: 5,
        layerEnd: 19,
        seenAt: '2026-12-23T09:00:00Z',
      },
      now,
    );
    expect(view?.detail).toBe('Seen by the network 3 hours ago');
  });

  it('omits the seen detail when no check has succeeded yet', () => {
    expect(
      describeHelp(
        { state: 'helping', model: 'qwen3-8b-q4km', layerStart: 0, layerEnd: 5 },
        now,
      ),
    ).toEqual({ title: 'Helping with Qwen3 8B, layers 0–5' });
  });

  it('says when the network cannot see this PC and carries the reason', () => {
    const view = describeHelp(
      { state: 'unseen', model: 'qwen3-8b-q4km', layerStart: 12, layerEnd: 20, reason: 'tracker' },
      now,
    );
    expect(view?.title).toBe("The network can't see this PC yet");
    expect(view?.detail).toBe("Couldn't reach the tracker.");
    expect(describeHelp({ state: 'unseen', reason: 'refused' }, now)?.detail).toBeUndefined();
  });

  it('names each guard that pauses helping', () => {
    expect(describeHelp({ state: 'paused', reason: 'idle' }, now)?.title).toBe('Paused while you use your PC');
    expect(describeHelp({ state: 'paused', reason: 'battery' }, now)?.title).toBe('Paused while on battery');
    expect(describeHelp({ state: 'paused', reason: 'metered' }, now)?.title).toBe(
      'Paused while on a metered connection',
    );
  });

  it('explains when this PC is too small or out of disk', () => {
    expect(describeHelp({ state: 'too_small' }, now)?.title).toBe(
      "At this level your PC can't hold a model piece yet",
    );
    expect(describeHelp({ state: 'no_disk' }, now)?.title).toBe('Not enough free disk for a model piece');
  });

  it('explains when helping is unsupported on this system', () => {
    expect(describeHelp({ state: 'unsupported' }, now)?.title).toBe(
      "Helping isn't available on this system yet. You can still use Shared mode models.",
    );
  });
});
