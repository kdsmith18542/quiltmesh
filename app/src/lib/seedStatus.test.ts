import { describe, expect, it } from 'vitest';
import { describeSeedStatus } from './seedStatus';

const now = new Date('2026-12-21T12:00:00Z');
const base = { seeding: 0, starting: 0, trackers: 1, announceOk: false };

describe('describeSeedStatus', () => {
  it('returns null without a status', () => {
    expect(describeSeedStatus(null, now)).toBeNull();
  });

  it('reports real seeding with the tracker announce', () => {
    const view = describeSeedStatus(
      { ...base, state: 'seeding', seeding: 2, announceOk: true, lastAnnounce: '2026-12-21T11:57:00Z' },
      now,
    );
    expect(view).toEqual({ tone: 'on', headline: 'Sharing 2 models', detail: 'Listed on the tracker 3 minutes ago.' });
  });

  it('says when only the home network can connect', () => {
    const view = describeSeedStatus({ ...base, state: 'seeding', seeding: 1, announceOk: true, reach: 'home' }, now);
    expect(view?.tone).toBe('waiting');
    expect(view?.headline).toBe('Sharing 1 model at home only');
    expect(view?.detail).toContain('UPnP');
    const blocked = describeSeedStatus({ ...base, state: 'seeding', seeding: 1, announceOk: true, reach: 'blocked' }, now);
    expect(blocked?.headline).toBe('Sharing 1 model at home only');
    expect(blocked?.detail).not.toContain('UPnP');
    expect(describeSeedStatus({ ...base, state: 'seeding', seeding: 1, announceOk: true, reach: 'public' }, now)?.headline).toBe(
      'Sharing 1 model',
    );
  });

  it('flags a failed tracker announce while seeding', () => {
    const view = describeSeedStatus(
      { ...base, state: 'seeding', seeding: 1, lastAnnounce: '2026-12-21T11:59:50Z', announceError: 'x' },
      now,
    );
    expect(view?.tone).toBe('error');
    expect(view?.detail).toBe("Couldn't reach the tracker (just now).");
  });

  it('explains why nothing is shared', () => {
    const view = describeSeedStatus({ ...base, state: 'waiting', reason: 'no_complete_models' }, now);
    expect(view?.headline).toBe('Not sharing anything right now');
    expect(view?.detail).toContain('No downloaded model to share yet');
  });

  it('includes the error when preparing a model failed', () => {
    const view = describeSeedStatus({ ...base, state: 'waiting', reason: 'seed_failed', lastError: 'disk read error' }, now);
    expect(view?.tone).toBe('error');
    expect(view?.detail).toContain('disk read error');
  });

  it('keeps unknown reasons visible', () => {
    expect(describeSeedStatus({ ...base, state: 'waiting', reason: 'something_new' }, now)?.detail).toBe(
      'Waiting (something_new).',
    );
  });
});
