import { describe, expect, it } from 'vitest';
import { envelopeForSettings, requiresNativeApproval } from './lib/governor';

const local = {
  sharedMode: false, seeding: false, storageCache: false, cpu: false, gpu: false,
  sharePct: 0, uploadCapPct: 10, downCapPct: 10, diskCapGb: 50, idleOnly: true, paused: false,
};
const envelope = {
  v: 0, sharedMode: false,
  resources: {
    cpu: { enabled: false, dutyPct: 0 }, gpu: { enabled: false, dutyPct: 0, vramBytes: 0 },
    ram: { enabled: false, maxBytes: 0 }, disk: { enabled: false, maxBytes: 1 },
    network: { enabled: false, upPct: 10, downPct: 10 },
  },
  guards: { idleOnly: true },
} as never;

describe('sharing downloads in Local mode (06 #47)', () => {
  it('needs native approval to switch on', () => {
    expect(requiresNativeApproval(local, { ...local, seeding: true })).toBe(true);
  });
  it('turns on sharing and nothing else', () => {
    const out = envelopeForSettings(envelope, { ...local, seeding: true });
    expect(out.sharedMode).toBe(false);
    expect(out.shareDownloads).toBe(true);
    expect(out.resources.network.enabled).toBe(true);
    expect(out.resources.cpu.enabled).toBe(false);
    expect(out.resources.disk.enabled).toBe(false);
  });
});
