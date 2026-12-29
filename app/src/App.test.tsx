// @vitest-environment jsdom
import { cleanup, fireEvent, render, screen, waitFor, within } from '@testing-library/react';
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest';
import App from './App';
import {
  resetDaemonConfigCache,
  type ApiActivityEvent,
  type ApiCapacity,
  type ApiDonationSettings,
  type ApiGovernorEnvelope, ApiLinkSpeed,
  type ApiGovernorSnapshot,
  type ApiHelpStatus,
  type ApiIdleState,
  type ApiModel,
  type ApiPortableStatus,
  type ApiPowerState,
  type ApiSandboxReport,
  type DeviceProfile,
} from './lib/daemon';
import { envelopeForSettings, requiresNativeApproval } from './lib/governor';
import { anonymousBucket, resetAnonymousBucketForTest } from './lib/anonymous';

let linkSpeed: ApiLinkSpeed = { upMbit: 20, downMbit: 20, measuring: false, failed: false };

const baseSettings: ApiDonationSettings = {
  sharedMode: false,
  seeding: false,
  storageCache: false,
  cpu: false,
  gpu: false,
  sharePct: 0,
  uploadCapPct: 10,
  downCapPct: 10,
  uploadCapBytes: 50 * 1024 ** 3,
  diskCapGb: 50,
  idleOnly: true,
  paused: false,
};

function defaultEnvelope(): ApiGovernorEnvelope {
  return {
    v: 0,
    sharedMode: false,
    resources: {
      cpu: { enabled: false, dutyPct: 10, windowMs: 10000, burstMs: 250 },
      gpu: { enabled: false, dutyPct: 10, windowMs: 10000, burstMs: 250, vramBytes: 1 << 30 },
      ram: { enabled: false, maxBytes: 2 * 1024 ** 3 },
      disk: { enabled: false, maxBytes: 50 * 1024 ** 3, maxFreePct: 10 },
      network: { enabled: false, upPct: 10, downPct: 10, upKbpsOverride: null, downKbpsOverride: null },
      uploadBytesMonth: 50 * 1024 ** 3,
    },
    guards: { idleOnly: true, idleThresholdSec: 300, pauseOnBattery: true, pauseOnMetered: true, foregroundEvict: true },
    leaseMs: 2000,
  };
}

function settingsFromEnvelope(env: ApiGovernorEnvelope, previousPaused: boolean): ApiDonationSettings {
  const seeding = env.sharedMode && env.resources.network.enabled;
  const storageCache = env.sharedMode && env.resources.disk.enabled;
  const cpu = env.sharedMode && env.resources.cpu.enabled;
  const gpu = env.sharedMode && env.resources.gpu.enabled;
  return {
    sharedMode: env.sharedMode,
    seeding,
    storageCache,
    cpu,
    gpu,
    sharePct: Math.floor(env.sharePct ?? 0),
    uploadCapPct: Math.floor(env.resources.network.upPct),
    downCapPct: Math.floor(env.resources.network.downPct),
    uploadCapBytes: env.resources.uploadBytesMonth,
    diskCapGb: Math.floor(env.resources.disk.maxBytes / 1024 ** 3),
    idleOnly: env.guards.idleOnly,
    paused: previousPaused && env.sharedMode && (seeding || storageCache || cpu || gpu),
  };
}

const sampleModels: ApiModel[] = [
  {
    id: 'qwen3-0.6b-q8',
    name: 'Qwen3 0.6B',
    family: 'Qwen3',
    variant: 'Q8_0 · 640 MB',
    description: 'Tiny and quick.',
    sizeBytes: 639_446_688,
    vramGb: 1,
    ramGb: 2,
    context: '32K max',
    license: 'Apache-2.0',
    source: 'Built-in preview',
    trust: 'Built-in preview catalog',
    tags: ['Small & fast', 'Fits this PC'],
    downloaded: false,
  },
  {
    id: 'qwen3-8b-q4km',
    name: 'Qwen3 8B',
    family: 'Qwen3',
    variant: 'Q4_K_M · 5.03 GB',
    description: 'Strong general assistant.',
    sizeBytes: 5_027_783_488,
    vramGb: 6.5,
    ramGb: 8,
    context: '32K max · 4K on this PC',
    license: 'Apache-2.0',
    source: 'Built-in preview',
    trust: 'Built-in preview catalog',
    tags: ['Best quality', 'Tight fit'],
    downloaded: false,
  },
];

function jsonResponse(data: unknown, status = 200): Response {
  return {
    ok: status >= 200 && status < 300,
    status,
    json: async () => data,
  } as Response;
}

function sseResponse(deltas: string[], labels?: unknown, answeredBy?: unknown, shortened = false): Response {
  const events: string[] = [];
  if (shortened) events.push('data: {"shortened":true}\n\n');
  if (labels) events.push(`data: ${JSON.stringify({ labels })}\n\n`);
  if (answeredBy) events.push(`data: ${JSON.stringify({ answeredBy })}\n\n`);
  for (const delta of deltas) events.push(`data: ${JSON.stringify({ delta })}\n\n`);
  events.push('data: [DONE]\n\n');
  let index = 0;
  const encoder = new TextEncoder();
  return {
    ok: true,
    status: 200,
    body: {
      getReader() {
        return {
          read: async () => {
            if (index >= events.length) return { done: true, value: undefined };
            return { done: false, value: encoder.encode(events[index++]) };
          },
        };
      },
    },
  } as unknown as Response;
}

function controlledSseResponse() {
  const encoder = new TextEncoder();
  type Chunk = { done: boolean; value?: Uint8Array };
  const queue: Chunk[] = [];
  let pending: ((result: Chunk) => void) | null = null;
  const push = (chunk: Chunk) => {
    if (pending) {
      const resolve = pending;
      pending = null;
      resolve(chunk);
    } else {
      queue.push(chunk);
    }
  };
  return {
    pushEvent(event: unknown) {
      push({ done: false, value: encoder.encode(`data: ${JSON.stringify(event)}\n\n`) });
    },
    close() {
      push({ done: true });
    },
    response: {
      ok: true,
      status: 200,
      headers: {
        get: (name: string) => (name.toLowerCase() === 'content-type' ? 'text/event-stream' : null),
      },
      body: {
        getReader() {
          return {
            read(): Promise<Chunk> {
              const next = queue.shift();
              if (next) return Promise.resolve(next);
              return new Promise<Chunk>((resolve) => {
                pending = resolve;
              });
            },
            cancel: async () => {},
          };
        },
      },
    } as unknown as Response,
  };
}

function storageDump(): string {
  const entries: string[] = [];
  for (let i = 0; i < window.localStorage.length; i += 1) {
    const key = window.localStorage.key(i);
    if (key !== null) entries.push(`local:${key}=${window.localStorage.getItem(key)}`);
  }
  for (let i = 0; i < window.sessionStorage.length; i += 1) {
    const key = window.sessionStorage.key(i);
    if (key !== null) entries.push(`session:${key}=${window.sessionStorage.getItem(key)}`);
  }
  entries.push(`cookie:${document.cookie}`);
  return entries.join('\n');
}

let settings: ApiDonationSettings;
let envelope: ApiGovernorEnvelope;
let models: ApiModel[];
let idleState: ApiIdleState;
let powerState: ApiPowerState;
let sandboxReport: ApiSandboxReport | undefined;
let governorSnapshot: ApiGovernorSnapshot | undefined;
let activityEvents: ApiActivityEvent[];
let portableStatus: ApiPortableStatus | undefined;
let helpStatus: ApiHelpStatus | null;
let capacity: ApiCapacity | null;
let deviceProfile: DeviceProfile;
let fetchMock: ReturnType<typeof vi.fn>;
let tauriInvoke: ReturnType<typeof vi.fn>;

beforeEach(() => {
  window.localStorage.clear();
  resetAnonymousBucketForTest();
  resetDaemonConfigCache();
  settings = { ...baseSettings };
  envelope = defaultEnvelope();
  tauriInvoke = vi.fn(async (cmd: string, args?: Record<string, unknown>) => {
    if (cmd === 'daemon_config') return { url: '', token: '' };
    if (cmd === 'approve_governor_envelope') {
      const nextEnv = args?.envelope as ApiGovernorEnvelope;
      envelope = JSON.parse(JSON.stringify(nextEnv)) as ApiGovernorEnvelope;
      settings = settingsFromEnvelope(envelope, settings.paused);
      return envelope;
    }
    throw new Error(`unknown command ${cmd}`);
  });
  Object.defineProperty(window, '__TAURI_INTERNALS__', {
    value: { invoke: tauriInvoke },
    configurable: true,
    writable: true,
  });
  models = sampleModels.map((model) => ({ ...model }));
  idleState = { known: true, seconds: 600, source: 'os', idle: true };
  powerState = { known: true, onBattery: false, source: 'os' };
  sandboxReport = undefined;
  governorSnapshot = undefined;
  activityEvents = [];
  portableStatus = undefined;
  helpStatus = null;
  capacity = null;
  deviceProfile = {
    os: 'linux',
    arch: 'amd64',
    cpuCores: 12,
    ramTotalBytes: 24_000_000_000,
    ramAvailableBytes: 18_000_000_000,
    diskFreeBytes: 200_000_000_000,
    diskTotalBytes: 500_000_000_000,
    gpu: 'NVIDIA GeForce GTX 1080',
    vramGb: 8,
  };
  fetchMock = vi.fn(async (input: RequestInfo | URL, init?: RequestInit) => {
    const url = String(input);
    if (url.endsWith('/api/status')) {
      return jsonResponse({
        version: '0.1.0',
        mode: settings.sharedMode ? 'shared' : 'local',
        device: deviceProfile,
        sharing: settings,
        activeDownloads: 0,
        downloaded: models.filter((m) => m.downloaded).length,
        uploadMonth: '2026-12',
        uploadBytes: 1_500_000_000,
        uploadCapBytes: 50 * 1024 ** 3,
        downloadBytes: 3_000_000,
        linkSpeed,
        cache: {
          cacheBytes: 100_000_000,
          entries: 1,
          maxBytes: 50 * 1024 ** 3,
          maxFreePct: 10,
          diskTotalBytes: 500_000_000_000,
          diskFreeBytes: 200_000_000_000,
        },
        reciprocity: { peerCount: 2, totalBalance: 3 * 1024 ** 3 },
        portable: portableStatus,
        help: helpStatus,
        idle: idleState,
        power: powerState,
        sandbox: sandboxReport,
        governor: governorSnapshot,
        activity: activityEvents,
      });
    }
    if (url.endsWith('/api/link-speed') && init?.method === 'POST') {
      linkSpeed = { ...linkSpeed, measuring: true };
      return jsonResponse(linkSpeed, 202);
    }
    if (url.endsWith('/api/reciprocity/portable/redeem')) {
      if (init?.method !== 'POST') return jsonResponse({ error: 'method not allowed' }, 405);
      const redeemed = portableStatus?.receiptCount ?? 0;
      const credited = Object.values(portableStatus?.unitsByKind ?? {}).reduce((sum, value) => sum + value, 0);
      portableStatus = portableStatus
        ? {
            ...portableStatus,
            receiptCount: 0,
            receiptIds: [],
            unitsByKind: {},
            totalSignedBytes: 0,
            lastRedemption: {
              receiptCount: redeemed,
              unitsByKind: { gen_steps: credited },
              weighted: credited,
              credited,
              capReached: false,
            },
          }
        : undefined;
      return jsonResponse({
        redeemedCount: redeemed,
        remaining: 0,
        result: {
          receiptIds: [],
          receiptCount: redeemed,
          unitsByKind: { gen_steps: credited },
          weighted: credited,
          credited,
          capReached: false,
        },
      });
    }
    if (url.endsWith('/api/catalog')) return jsonResponse(models);
    if (url.endsWith('/api/shared/capacity')) {
      if (capacity) return jsonResponse(capacity);
      return jsonResponse({ error: 'shared capacity not enabled' }, 404);
    }
    if (url.includes('/api/requests')) return jsonResponse({ requests: [] });
    if (url.endsWith('/api/governor')) return jsonResponse(envelope);
    if (url.endsWith('/api/settings')) {
      if (init?.method === 'PUT') {
        const next = JSON.parse(String(init.body)) as ApiDonationSettings;
        if (requiresNativeApproval(settings, next)) {
          return jsonResponse({ error: 'native approval required' }, 403);
        }
        if (!next.sharedMode) {
          next.seeding = false;
          next.storageCache = false;
          next.cpu = false;
          next.gpu = false;
          next.paused = false;
        }
        settings = next;
        envelope = envelopeForSettings(envelope, next);
        return jsonResponse(settings);
      }
      return jsonResponse(settings);
    }
    return jsonResponse({ error: 'not found' }, 404);
  });
  vi.stubGlobal('fetch', fetchMock);
});

afterEach(() => {
  cleanup();
  delete (window as unknown as { __TAURI_INTERNALS__?: unknown }).__TAURI_INTERNALS__;
  delete (navigator as unknown as { sendBeacon?: unknown }).sendBeacon;
  resetDaemonConfigCache();
  vi.unstubAllGlobals();
});

describe('Quiltmesh app with daemon API', () => {
  it('walks through onboarding into daemon-backed Discover', async () => {
    render(<App />);
    expect(await screen.findByText('Your models. Your computer. Your call.')).toBeTruthy();

    fireEvent.click(screen.getByRole('button', { name: /Get started/ }));
    expect(screen.getByText('Local inference is on. Shared mode is off.')).toBeTruthy();

    fireEvent.click(screen.getByRole('button', { name: /Start Quiltmesh/ }));
    expect(await screen.findByRole('heading', { name: 'Find a model for your PC.' })).toBeTruthy();
    expect(screen.getByText('Qwen3 0.6B')).toBeTruthy();
    expect(screen.getByText(/NVIDIA GeForce GTX 1080/)).toBeTruthy();
  });

  it('asks for the daemon address again after the first try failed', async () => {
    const invoke = tauriInvoke.getMockImplementation() as (cmd: string, args?: Record<string, unknown>) => Promise<unknown>;
    tauriInvoke.mockImplementation(async () => {
      throw 'daemon not running';
    });
    render(<App />);
    const retry = await screen.findByRole('button', { name: 'Try again' });
    tauriInvoke.mockImplementation(invoke);
    fireEvent.click(retry);
    expect(await screen.findByText('Your models. Your computer. Your call.')).toBeTruthy();
  });

  it('asks for the daemon address again after the daemon stopped answering', async () => {
    const answer = fetchMock.getMockImplementation()!;
    fetchMock.mockImplementation(async () => {
      throw new TypeError('Failed to fetch');
    });
    render(<App />);
    const retry = await screen.findByRole('button', { name: 'Try again' });
    const asked = tauriInvoke.mock.calls.length;
    fetchMock.mockImplementation(answer);
    fireEvent.click(retry);
    expect(await screen.findByText('Your models. Your computer. Your call.')).toBeTruthy();
    expect(tauriInvoke.mock.calls.length).toBeGreaterThan(asked);
  });

  it('reads again without an error when the daemon restarted', async () => {
    const answer = fetchMock.getMockImplementation() as (...args: unknown[]) => unknown;
    let failures = 0;
    fetchMock.mockImplementation(async (...args: unknown[]) => {
      if (failures < 3) {
        failures += 1;
        throw new TypeError('Load failed');
      }
      return answer(...args);
    });
    render(<App />);
    expect(await screen.findByText('Your models. Your computer. Your call.')).toBeTruthy();
    expect(failures).toBe(3);
    expect(screen.queryByText(/Cannot reach Quiltmesh daemon/)).toBeNull();
  });

  it('sends a Local chat message again, without an error, when the daemon restarted', async () => {
    models[0].downloaded = true;
    const answer = fetchMock.getMockImplementation() as (input: RequestInfo | URL, init?: RequestInit) => Promise<Response>;
    let failures = 0;
    fetchMock.mockImplementation(async (input: RequestInfo | URL, init?: RequestInit) => {
      if (String(input).endsWith('/api/models/qwen3-0.6b-q8/chat')) {
        if (failures < 1) {
          failures += 1;
          throw new TypeError('Load failed');
        }
        return sseResponse(['answer after the restart']);
      }
      return answer(input, init);
    });
    render(<App />);
    await screen.findByText('Your models. Your computer. Your call.');
    fireEvent.click(screen.getByRole('button', { name: /Get started/ }));
    fireEvent.click(screen.getByRole('button', { name: /Start Quiltmesh/ }));
    await screen.findByText('Qwen3 0.6B');
    fireEvent.click(screen.getByRole('button', { name: /^Chat$/ }));
    await screen.findByRole('heading', { name: 'Qwen3 0.6B is ready.' });
    const asked = tauriInvoke.mock.calls.filter(([cmd]) => cmd === 'daemon_config').length;
    fireEvent.change(screen.getByLabelText('Message Qwen3 0.6B'), { target: { value: 'hello' } });
    fireEvent.click(screen.getByRole('button', { name: /^Send$/ }));
    expect(await screen.findByText('answer after the restart')).toBeTruthy();
    expect(failures).toBe(1);
    expect(tauriInvoke.mock.calls.filter(([cmd]) => cmd === 'daemon_config').length).toBeGreaterThan(asked);
    expect(screen.queryByText(/Cannot reach Quiltmesh daemon/)).toBeNull();
  });

  it('updates: asks first, checks only after a yes, and installs only on Update', async () => {
    const invoke = tauriInvoke.getMockImplementation() as (cmd: string, args?: Record<string, unknown>) => Promise<unknown>;
    tauriInvoke.mockImplementation(async (cmd: string, args?: Record<string, unknown>) => {
      if (cmd === 'update_supported') return true;
      if (cmd === 'update_check') return { version: '9.9.9' };
      if (cmd === 'update_install') throw 'signature mismatch';
      return invoke(cmd, args);
    });
    const called = (name: string) => tauriInvoke.mock.calls.filter(([cmd]) => cmd === name).length;
    render(<App />);
    await screen.findByText('Your models. Your computer. Your call.');
    fireEvent.click(screen.getByRole('button', { name: /Get started/ }));
    fireEvent.click(screen.getByRole('button', { name: /Start Quiltmesh/ }));
    expect(await screen.findByText('Check for new versions?')).toBeTruthy();
    expect(called('update_check')).toBe(0);
    fireEvent.click(screen.getByRole('button', { name: 'Yes, check' }));
    expect(await screen.findByText('Version 9.9.9 is available')).toBeTruthy();
    expect(called('update_install')).toBe(0);
    fireEvent.click(screen.getByRole('button', { name: /^Update$/ }));
    await waitFor(() => expect(called('update_install')).toBe(1));
    expect(await screen.findByText('The update was not installed')).toBeTruthy();
    expect(screen.getByText("Couldn't install 9.9.9: signature mismatch")).toBeTruthy();
    fireEvent.click(screen.getByRole('button', { name: 'Close' }));
    expect(screen.queryByText('The update was not installed')).toBeNull();
  });

  it('updates: a No is remembered and no server is asked', async () => {
    const invoke = tauriInvoke.getMockImplementation() as (cmd: string, args?: Record<string, unknown>) => Promise<unknown>;
    tauriInvoke.mockImplementation(async (cmd: string, args?: Record<string, unknown>) =>
      cmd === 'update_supported' ? true : invoke(cmd, args),
    );
    render(<App />);
    await screen.findByText('Your models. Your computer. Your call.');
    fireEvent.click(screen.getByRole('button', { name: /Get started/ }));
    fireEvent.click(screen.getByRole('button', { name: /Start Quiltmesh/ }));
    fireEvent.click(await screen.findByRole('button', { name: 'No' }));
    expect(screen.queryByText('Check for new versions?')).toBeNull();
    expect(window.localStorage.getItem('qm.updates.check')).toBe('0');
    expect(tauriInvoke.mock.calls.filter(([cmd]) => cmd === 'update_check').length).toBe(0);
  });

  it('allows no other settings change while an approval is open', async () => {
    render(<App />);
    await screen.findByText('Your models. Your computer. Your call.');
    fireEvent.click(screen.getByRole('button', { name: /Get started/ }));
    fireEvent.click(screen.getByRole('button', { name: /Start Quiltmesh/ }));
    await screen.findByText('Qwen3 0.6B');
    fireEvent.click(screen.getByRole('button', { name: /Share & donate/ }));
    const invoke = tauriInvoke.getMockImplementation() as (cmd: string, args?: Record<string, unknown>) => Promise<unknown>;
    let approve = () => {};
    tauriInvoke.mockImplementation(async (cmd: string, args?: Record<string, unknown>) => {
      if (cmd === 'approve_governor_envelope') await new Promise<void>((resolve) => (approve = resolve));
      return invoke(cmd, args);
    });
    const approvals = () => tauriInvoke.mock.calls.filter(([cmd]) => cmd === 'approve_governor_envelope').length;
    fireEvent.click(screen.getByRole('switch', { name: 'Enable Shared mode' }));
    await waitFor(() => expect(approvals()).toBe(1));
    fireEvent.click(screen.getByRole('switch', { name: 'Enable Shared mode' }));
    expect(await screen.findByText('Answer the open approval request first.')).toBeTruthy();
    expect(approvals()).toBe(1);
    approve();
    await waitFor(() => expect(settings.sharedMode).toBe(true));
  });

  it('opens the Model requests page from the sidebar', async () => {
    render(<App />);
    await screen.findByText('Your models. Your computer. Your call.');
    fireEvent.click(screen.getByRole('button', { name: /Get started/ }));
    fireEvent.click(screen.getByRole('button', { name: /Start Quiltmesh/ }));
    await screen.findByText('Qwen3 0.6B');
    fireEvent.click(screen.getByRole('button', { name: /Model requests/ }));
    expect(await screen.findByRole('heading', { name: 'Ask for a model.' })).toBeTruthy();
    expect(await screen.findByText('No model requests match yet')).toBeTruthy();
  });

  it('filters real daemon catalogue results and saves lowered caps', async () => {
    render(<App />);
    await screen.findByText('Your models. Your computer. Your call.');
    fireEvent.click(screen.getByRole('button', { name: /Get started/ }));
    fireEvent.click(screen.getByRole('button', { name: /Start Quiltmesh/ }));
    await screen.findByText('Qwen3 0.6B');

    const search = screen.getByLabelText('Search models');
    fireEvent.change(search, { target: { value: '8b' } });
    expect(screen.getByText('Qwen3 8B')).toBeTruthy();
    expect(screen.queryByText('Qwen3 0.6B')).toBeNull();

    fireEvent.click(screen.getByRole('button', { name: /Share & donate/ }));
    expect(screen.getByRole('heading', { name: 'Local by default. Shared only if you choose.' })).toBeTruthy();
    expect(screen.getByText(/1\.50 GB of 54 GB this month/)).toBeTruthy();

    const sharedSwitch = screen.getByRole('switch', { name: 'Enable Shared mode' });
    expect(sharedSwitch.getAttribute('aria-checked')).toBe('false');
    const seedSwitch = screen.getByRole('switch', { name: 'Share models I downloaded' });
    expect(seedSwitch.getAttribute('aria-checked')).toBe('false');
    // Its own switch: usable in Local inference (06 #47).
    expect((seedSwitch as HTMLButtonElement).disabled).toBe(false);

    fireEvent.click(sharedSwitch);
    await waitFor(() => expect(settings.sharedMode).toBe(true));
    const enabledSeedSwitch = await screen.findByRole('switch', { name: 'Share models I downloaded' });
    await waitFor(() => expect((enabledSeedSwitch as HTMLButtonElement).disabled).toBe(false));
    fireEvent.click(enabledSeedSwitch);
    await waitFor(() => expect(settings.seeding).toBe(true));
    const range = await screen.findByLabelText('Upload limit');
    fireEvent.change(range, { target: { value: '5' } });
    fireEvent.pointerUp(range);
    await waitFor(() => {
      expect(settings.sharedMode).toBe(true);
      expect(settings.seeding).toBe(true);
      expect(settings.uploadCapPct).toBe(5);
    });
    const downRange = await screen.findByLabelText('Download limit');
    fireEvent.change(downRange, { target: { value: '4' } });
    fireEvent.pointerUp(downRange);
    await waitFor(() => {
      expect(settings.downCapPct).toBe(4);
      expect(envelope.resources.network.downPct).toBe(4);
    });
    expect(envelope.resources.network.upPct).toBe(5);
    expect(fetchMock).toHaveBeenCalled();
    const approvalCalls = tauriInvoke.mock.calls.filter(([cmd]) => cmd === 'approve_governor_envelope');
    expect(approvalCalls.length).toBe(2);
    expect((approvalCalls[0][1] as { envelope: ApiGovernorEnvelope }).envelope.sharedMode).toBe(true);
    expect((approvalCalls[1][1] as { envelope: ApiGovernorEnvelope }).envelope.resources.network.enabled).toBe(true);
  });

  it('donation share slider starts at zero, raises only through native approval and lowers directly', async () => {
    render(<App />);
    await screen.findByText('Your models. Your computer. Your call.');
    fireEvent.click(screen.getByRole('button', { name: /Get started/ }));
    fireEvent.click(screen.getByRole('button', { name: /Start Quiltmesh/ }));
    await screen.findByText('Qwen3 0.6B');
    fireEvent.click(screen.getByRole('button', { name: /Share & donate/ }));

    const slider = screen.getByLabelText('Share of this PC') as HTMLInputElement;
    expect(slider.value).toBe('0');
    expect(slider.disabled).toBe(true);
    fireEvent.click(screen.getByRole('switch', { name: 'Enable Shared mode' }));
    await waitFor(() => expect(settings.sharedMode).toBe(true));
    await waitFor(() => expect((screen.getByLabelText('Share of this PC') as HTMLInputElement).disabled).toBe(false));
    expect(screen.getByText('Nothing is shared.')).toBeTruthy();

    // Raising opens the native dialog once, on release.
    const before = tauriInvoke.mock.calls.filter(([cmd]) => cmd === 'approve_governor_envelope').length;
    const raise = screen.getByLabelText('Share of this PC');
    fireEvent.change(raise, { target: { value: '50' } });
    fireEvent.pointerUp(raise);
    await waitFor(() => expect(settings.sharePct).toBe(50));
    const approvals = tauriInvoke.mock.calls.filter(([cmd]) => cmd === 'approve_governor_envelope');
    expect(approvals.length).toBe(before + 1);
    const approved = (approvals[approvals.length - 1][1] as { envelope: ApiGovernorEnvelope }).envelope;
    expect(approved.sharePct).toBe(50);
    expect(approved.resources.cpu.dutyPct).toBe(50);
    expect(approved.resources.gpu.dutyPct).toBe(50);
    expect(approved.resources.cpu.enabled && approved.resources.gpu.enabled).toBe(true);

    // Lowering takes effect without another dialog.
    const lower = screen.getByLabelText('Share of this PC');
    fireEvent.change(lower, { target: { value: '20' } });
    fireEvent.pointerUp(lower);
    await waitFor(() => expect(settings.sharePct).toBe(20));
    expect(envelope.sharePct).toBe(20);
    expect(tauriInvoke.mock.calls.filter(([cmd]) => cmd === 'approve_governor_envelope').length).toBe(before + 1);
  });

  it('does not promise a graphics card in the approval on a PC without one', async () => {
    deviceProfile = { ...deviceProfile, gpu: 'Not detected', vramGb: 0 };
    render(<App />);
    await screen.findByText('Your models. Your computer. Your call.');
    fireEvent.click(screen.getByRole('button', { name: /Get started/ }));
    fireEvent.click(screen.getByRole('button', { name: /Start Quiltmesh/ }));
    await screen.findByText('Qwen3 0.6B');
    fireEvent.click(screen.getByRole('button', { name: /Share & donate/ }));

    fireEvent.click(screen.getByRole('switch', { name: 'Enable Shared mode' }));
    await waitFor(() => expect(settings.sharedMode).toBe(true));
    await waitFor(() => expect((screen.getByLabelText('Share of this PC') as HTMLInputElement).disabled).toBe(false));
    const slider = screen.getByLabelText('Share of this PC');
    fireEvent.change(slider, { target: { value: '50' } });
    fireEvent.pointerUp(slider);
    await waitFor(() => expect(settings.sharePct).toBe(50));

    const approvals = tauriInvoke.mock.calls.filter(([cmd]) => cmd === 'approve_governor_envelope');
    const approved = (approvals[approvals.length - 1][1] as { envelope: ApiGovernorEnvelope }).envelope;
    expect(approved.resources.cpu.enabled).toBe(true);
    expect(approved.resources.gpu.enabled).toBe(false);
    expect(settings.gpu).toBe(false);
  });

  it('internet limits go to 100% of the measured speed, asking once per raise', async () => {
    linkSpeed = { upMbit: 40, downMbit: 300, measuredAt: '2026-12-28T12:00:00Z', measuring: false, failed: false };
    render(<App />);
    await screen.findByText('Your models. Your computer. Your call.');
    fireEvent.click(screen.getByRole('button', { name: /Get started/ }));
    fireEvent.click(screen.getByRole('button', { name: /Start Quiltmesh/ }));
    await screen.findByText('Qwen3 0.6B');
    fireEvent.click(screen.getByRole('button', { name: /Share & donate/ }));
    expect(screen.getByText('40.0 Mbit/s up, 300 Mbit/s down')).toBeTruthy();
    fireEvent.click(screen.getByRole('switch', { name: 'Enable Shared mode' }));
    await waitFor(() => expect(settings.sharedMode).toBe(true));
    fireEvent.click(await screen.findByRole('switch', { name: 'Share models I downloaded' }));
    await waitFor(() => expect(settings.seeding).toBe(true));
    const upload = (await screen.findByLabelText('Upload limit')) as HTMLInputElement;
    expect([upload.min, upload.max]).toEqual(['0', '100']);
    expect(screen.getByText('10% · 4.0 Mbit/s')).toBeTruthy();

    const approvals = () => tauriInvoke.mock.calls.filter(([cmd]) => cmd === 'approve_governor_envelope');
    const before = approvals().length;
    fireEvent.change(upload, { target: { value: '50' } });
    fireEvent.change(upload, { target: { value: '80' } });
    expect(approvals().length).toBe(before);
    fireEvent.pointerUp(upload);
    await waitFor(() => expect(envelope.resources.network.upPct).toBe(80));
    expect(approvals().length).toBe(before + 1);

    // Refused: the slider goes back, and leaving it does not ask again.
    tauriInvoke.mockImplementationOnce(async () => {
      fireEvent.blur(upload);
      throw 'native approval cancelled';
    });
    fireEvent.change(upload, { target: { value: '95' } });
    fireEvent.pointerUp(upload);
    expect(await screen.findByText(/Cancelled\. Nothing was changed/)).toBeTruthy();
    await waitFor(() => expect(upload.value).toBe('80'));
    fireEvent.blur(upload);
    expect(approvals().length).toBe(before + 2);
    expect(envelope.resources.network.upPct).toBe(80);

    fireEvent.change(await screen.findByLabelText('Upload a month'), { target: { value: String(2 ** 50) } });
    await waitFor(() => expect(envelope.resources.uploadBytesMonth).toBe(2 ** 50));
    expect(approvals().length).toBe(before + 3);
    expect(await screen.findByText(/^80% up, \d+% down$/)).toBeTruthy();

    fireEvent.click(screen.getByRole('button', { name: 'Measure again' }));
    expect(await screen.findByText('Measuring…')).toBeTruthy();
    linkSpeed = { upMbit: 20, downMbit: 20, measuring: false, failed: false };
  });

  it('envelopeForSettings raises byte limits to the share of the machine, never lowering them', () => {
    const env = defaultEnvelope();
    const out = envelopeForSettings(env, { ...baseSettings, sharedMode: true, cpu: true, gpu: true, sharePct: 50 }, {
      ramBytes: 16 * 1024 ** 3,
      vramBytes: 8 * 1024 ** 3,
    });
    expect(out.sharePct).toBe(50);
    expect(out.resources.ram.maxBytes).toBe(8 * 1024 ** 3);
    expect(out.resources.gpu.vramBytes).toBe(4 * 1024 ** 3);
    const small = envelopeForSettings(env, { ...baseSettings, sharedMode: true, cpu: true, sharePct: 5 }, {
      ramBytes: 16 * 1024 ** 3,
    });
    expect(small.resources.ram.maxBytes).toBe(env.resources.ram.maxBytes);
    expect(requiresNativeApproval({ ...baseSettings, sharePct: 10 }, { ...baseSettings, sharePct: 11 })).toBe(true);
    expect(requiresNativeApproval({ ...baseSettings, sharePct: 10 }, { ...baseSettings, sharePct: 0 })).toBe(false);
  });

  it('cancelling the native dialog leaves Shared mode off and unchanged', async () => {
    render(<App />);
    await screen.findByText('Your models. Your computer. Your call.');
    fireEvent.click(screen.getByRole('button', { name: /Get started/ }));
    fireEvent.click(screen.getByRole('button', { name: /Start Quiltmesh/ }));
    await screen.findByText('Qwen3 0.6B');
    fireEvent.click(screen.getByRole('button', { name: /Share & donate/ }));
    await screen.findByRole('heading', { name: 'Local by default. Shared only if you choose.' });
    tauriInvoke.mockImplementationOnce(async (cmd: string) => {
      if (cmd === 'approve_governor_envelope') throw 'native approval cancelled';
      return { url: '', token: '' };
    });
    fireEvent.click(screen.getByRole('switch', { name: 'Enable Shared mode' }));
    expect(await screen.findByText(/Cancelled\. Nothing was changed/)).toBeTruthy();
    expect(settings.sharedMode).toBe(false);
    expect(envelope.sharedMode).toBe(false);
    const settingsPuts = fetchMock.mock.calls.filter(
      ([input, init]) => String(input).endsWith('/api/settings') && (init as RequestInit | undefined)?.method === 'PUT',
    );
    expect(settingsPuts.length).toBe(0);
    expect((screen.getByRole('switch', { name: 'Enable Shared mode' }) as HTMLButtonElement).getAttribute('aria-checked')).toBe('false');
  });

  it('rejects enabling Shared mode from an injected web UI without the native shell', async () => {
    render(<App />);
    await screen.findByText('Your models. Your computer. Your call.');
    fireEvent.click(screen.getByRole('button', { name: /Get started/ }));
    fireEvent.click(screen.getByRole('button', { name: /Start Quiltmesh/ }));
    await screen.findByText('Qwen3 0.6B');
    fireEvent.click(screen.getByRole('button', { name: /Share & donate/ }));
    await screen.findByRole('heading', { name: 'Local by default. Shared only if you choose.' });
    delete (window as unknown as { __TAURI_INTERNALS__?: unknown }).__TAURI_INTERNALS__;
    tauriInvoke.mockClear();
    fireEvent.click(screen.getByRole('switch', { name: 'Enable Shared mode' }));
    expect(await screen.findByText(/needs your approval in the Quiltmesh desktop app/)).toBeTruthy();
    expect(settings.sharedMode).toBe(false);
    expect(envelope.sharedMode).toBe(false);
    expect(tauriInvoke).not.toHaveBeenCalled();
    const settingsPuts = fetchMock.mock.calls.filter(
      ([input, init]) => String(input).endsWith('/api/settings') && (init as RequestInit | undefined)?.method === 'PUT',
    );
    expect(settingsPuts.length).toBe(0);
  });

  it('shows live governor duty meters and metadata-only activity on Share & donate', async () => {
    settings = { ...baseSettings, sharedMode: true, seeding: true };
    const sharedEnv = defaultEnvelope();
    sharedEnv.sharedMode = true;
    sharedEnv.resources.network.enabled = true;
    sharedEnv.resources.cpu.enabled = true;
    sharedEnv.resources.gpu.enabled = true;
    const duty = (spent: number) => ({
      dutyPct: 10,
      window: 10_000_000_000,
      burst: 250_000_000,
      windowBudget: 1_000_000_000,
      hardWindowLimit: 1_250_000_000,
      tokens: 150_000_000,
      available: 150_000_000,
      debt: 0,
      windowSpent: spent,
      lastOvershoot: 0,
      totalOvershoot: 0,
      refillRate: 0.1,
    });
    governorSnapshot = {
      envelope: sharedEnv,
      cpu: duty(250_000_000),
      gpu: duty(100_000_000),
      activeLeases: 2,
      resources: {
        available: true,
        source: 'fake-gpu',
        vramTrackedBytes: 256_000_000,
        vramLimitBytes: 1_000_000_000,
        killCount: 1,
        lastKillReason: 'vram_exceeded',
      },
    };
    activityEvents = [
      {
        time: '2026-12-19T12:00:00Z',
        kind: 'seed',
        outcome: 'started',
        manifest: `man:${'ab'.repeat(32)}`,
        tiles: 8,
      },
      {
        time: '2026-12-19T12:01:00Z',
        kind: 'shared_request',
        outcome: 'completed',
        tokens: 128,
        durationMs: 500,
        bytes: 1_000_000,
      },
    ];
    render(<App />);
    await screen.findByText('Your models. Your computer. Your call.');
    fireEvent.click(screen.getByRole('button', { name: /Get started/ }));
    fireEvent.click(screen.getByRole('button', { name: /Start Quiltmesh/ }));
    await screen.findByText('Qwen3 0.6B');
    fireEvent.click(screen.getByRole('button', { name: /Share & donate/ }));
    expect(await screen.findByText(/2\.5% · limit 10%/)).toBeTruthy();
    expect(await screen.findByText(/1\.0% · limit 10%/)).toBeTruthy();
    expect(await screen.findByText(/1 limit kill/)).toBeTruthy();
    expect(await screen.findByText(/6\.00 GB used of 24\.00 GB/)).toBeTruthy();
    expect(await screen.findByText(/200\.00 GB free of 500\.00 GB/)).toBeTruthy();
    expect(await screen.findByText(/cached 100 MB/)).toBeTruthy();
    expect(await screen.findByText(/3 MB/)).toBeTruthy();
    expect(await screen.findByText(/2 peers · 3\.22 GB priority/)).toBeTruthy();
    expect(await screen.findByText('Recent activity')).toBeTruthy();
    expect(await screen.findByText(/8 tiles/)).toBeTruthy();
    expect(await screen.findByText(/128 tokens/)).toBeTruthy();
    expect(await screen.findByText(/1 MB/)).toBeTruthy();
  });

  it('shows collected portable receipts and redeems them through the daemon', async () => {
    portableStatus = {
      receiptCount: 2,
      maxReceipts: 128,
      receiptIds: [`rcpt:${'a'.repeat(64)}`, `rcpt:${'b'.repeat(64)}`],
      unitsByKind: { gen_steps: 42 },
      totalSignedBytes: 1024,
      persistent: true,
      issuerConfigured: true,
    };
    render(<App />);
    await screen.findByText('Your models. Your computer. Your call.');
    fireEvent.click(screen.getByRole('button', { name: /Get started/ }));
    fireEvent.click(screen.getByRole('button', { name: /Start Quiltmesh/ }));
    await screen.findByText('Qwen3 0.6B');
    fireEvent.click(screen.getByRole('button', { name: /Share & donate/ }));
    expect(await screen.findByText(/2 collected · 42 units/)).toBeTruthy();
    expect(await screen.findByText(/Stored privately on this device/)).toBeTruthy();
    fireEvent.click(screen.getByRole('button', { name: 'Redeem receipts' }));
    expect(await screen.findByText(/Portable receipts redeemed: 2 receipts, 42\.00 credit/)).toBeTruthy();
    expect(await screen.findByText(/0 collected · 0 units/)).toBeTruthy();
    expect(await screen.findByText(/Last redemption: 2 receipts · 42\.00 credit/)).toBeTruthy();
    const redeemCall = fetchMock.mock.calls.find(([input]) => String(input).endsWith('/api/reciprocity/portable/redeem'));
    expect(redeemCall?.[1]?.method).toBe('POST');
  });

  it('reports degraded OS sandbox status on Share & donate', async () => {
    sandboxReport = {
      platform: 'linux',
      mode: 'degraded',
      layers: [
        { name: 'cgroup', status: 'enforced' },
        { name: 'landlock', status: 'unavailable', reason: 'kernel without Landlock' },
      ],
    };
    render(<App />);
    await screen.findByText('Your models. Your computer. Your call.');
    fireEvent.click(screen.getByRole('button', { name: /Get started/ }));
    fireEvent.click(screen.getByRole('button', { name: /Start Quiltmesh/ }));
    await screen.findByText('Qwen3 0.6B');
    fireEvent.click(screen.getByRole('button', { name: /Share & donate/ }));
    expect(await screen.findByText(/Some extra protection is off on this PC/)).toBeTruthy();
    expect(await screen.findByText(/landlock: unavailable \(kernel without Landlock\)/)).toBeTruthy();
  });

  it('explains when seeding is waiting for power', async () => {
    powerState = { known: false, onBattery: true, source: 'unknown' };
    render(<App />);
    await screen.findByText('Your models. Your computer. Your call.');
    fireEvent.click(screen.getByRole('button', { name: /Get started/ }));
    fireEvent.click(screen.getByRole('button', { name: /Start Quiltmesh/ }));
    await screen.findByText('Qwen3 0.6B');
    fireEvent.click(screen.getByRole('button', { name: /Share & donate/ }));
    fireEvent.click(screen.getByRole('switch', { name: 'Enable Shared mode' }));
    await waitFor(() => expect(settings.sharedMode).toBe(true));
    const seedSwitch = await screen.findByRole('switch', { name: 'Share models I downloaded' });
    await waitFor(() => expect((seedSwitch as HTMLButtonElement).disabled).toBe(false));
    fireEvent.click(seedSwitch);
    expect(await screen.findByRole('status')).toBeTruthy();
    expect(await screen.findByText(/power source can't be determined/i)).toBeTruthy();
  });

  it('leaving Shared mode clears contribution and returns to Local inference', async () => {
    render(<App />);
    await screen.findByText('Your models. Your computer. Your call.');
    fireEvent.click(screen.getByRole('button', { name: /Get started/ }));
    fireEvent.click(screen.getByRole('button', { name: /Start Quiltmesh/ }));
    await screen.findByText('Qwen3 0.6B');
    fireEvent.click(screen.getByRole('button', { name: /Share & donate/ }));
    fireEvent.click(screen.getByRole('switch', { name: 'Enable Shared mode' }));
    await waitFor(() => expect(settings.sharedMode).toBe(true));
    const seedSwitch = await screen.findByRole('switch', { name: 'Share models I downloaded' });
    await waitFor(() => expect((seedSwitch as HTMLButtonElement).disabled).toBe(false));
    fireEvent.click(seedSwitch);
    await waitFor(() => expect(settings.seeding).toBe(true));
    fireEvent.click(screen.getByRole('switch', { name: 'Enable Shared mode' }));
    await waitFor(() => {
      expect(settings.sharedMode).toBe(false);
      expect(settings.seeding).toBe(false);
    });
    const offSeedSwitch = await screen.findByRole('switch', { name: 'Share models I downloaded' });
    expect(offSeedSwitch.getAttribute('aria-checked')).toBe('false');
    expect((offSeedSwitch as HTMLButtonElement).disabled).toBe(false);
  });

  it('P2: keeps local chat in memory only and clears it from memory', async () => {
    models[0].downloaded = true;
    const original = fetchMock.getMockImplementation() as (input: RequestInfo | URL, init?: RequestInit) => Promise<Response>;
    const chatBodies: string[] = [];
    const idbOpen = vi.fn(() => {
      throw new Error('IndexedDB must not be used for chat persistence');
    });
    Object.defineProperty(window, 'indexedDB', { value: { open: idbOpen }, configurable: true });
    const consoleSpy = vi.spyOn(console, 'log').mockImplementation(() => {});
    const consoleErrorSpy = vi.spyOn(console, 'error').mockImplementation(() => {});
    const consoleWarnSpy = vi.spyOn(console, 'warn').mockImplementation(() => {});
    fetchMock.mockImplementation(async (input: RequestInfo | URL, init?: RequestInit) => {
      if (String(input).endsWith('/api/models/qwen3-0.6b-q8/chat')) {
        chatBodies.push(String(init?.body ?? ''));
        return sseResponse(['QM-APP-CANARY-REPLY-', '4d7a22']);
      }
      return original(input, init);
    });

    const { unmount } = render(<App />);
    await screen.findByText('Your models. Your computer. Your call.');
    fireEvent.click(screen.getByRole('button', { name: /Get started/ }));
    fireEvent.click(screen.getByRole('button', { name: /Start Quiltmesh/ }));
    await screen.findByText('Qwen3 0.6B');
    fireEvent.click(screen.getByRole('button', { name: /^Chat$/ }));
    await screen.findByRole('heading', { name: 'Qwen3 0.6B is ready.' });

    const promptCanary = 'QM-APP-CANARY-PROMPT-2c8e91';
    const replyCanary = 'QM-APP-CANARY-REPLY-4d7a22';
    const textarea = screen.getByLabelText('Message Qwen3 0.6B');
    fireEvent.change(textarea, { target: { value: promptCanary } });
    fireEvent.click(screen.getByRole('button', { name: /^Send$/ }));
    await screen.findByText(replyCanary);
    expect(screen.getByText(promptCanary)).toBeTruthy();
    expect(chatBodies.some((body) => body.includes(promptCanary))).toBe(true);
    // Only the onboarding flag may live in Web Storage; chat content never does.
    expect(storageDump()).toBe('local:qm.appearance=system\nlocal:qm.preview.onboarded=1\ncookie:');
    expect(storageDump()).not.toContain('QM-APP-CANARY');
    expect(idbOpen).not.toHaveBeenCalled();
    const consoleLines = [
      ...consoleSpy.mock.calls,
      ...consoleErrorSpy.mock.calls,
      ...consoleWarnSpy.mock.calls,
    ]
      .flat()
      .map((value) => String(value))
      .join('\n');
    expect(consoleLines).not.toContain('QM-APP-CANARY');

    fireEvent.click(screen.getByRole('button', { name: /New chat/ }));
    expect(screen.queryByText(promptCanary)).toBeNull();
    expect(screen.queryByText(replyCanary)).toBeNull();
    expect(screen.getByRole('heading', { name: 'Qwen3 0.6B is ready.' })).toBeTruthy();
    expect(storageDump()).not.toContain('QM-APP-CANARY');

    // Simulated app restart: the conversation is gone and no canary persisted.
    unmount();
    render(<App />);
    await screen.findByRole('heading', { name: 'Find a model for your PC.' });
    fireEvent.click(screen.getByRole('button', { name: /^Chat$/ }));
    await screen.findByRole('heading', { name: 'Qwen3 0.6B is ready.' });
    expect(screen.queryByText(promptCanary)).toBeNull();
    expect(screen.queryByText(replyCanary)).toBeNull();
    expect(storageDump()).not.toContain('QM-APP-CANARY');
    expect(idbOpen).not.toHaveBeenCalled();
    // Crash recovery path: remount after clearing the in-memory session must
    // not resurrect any message or persist console/storage canaries.
    consoleSpy.mockRestore();
    consoleErrorSpy.mockRestore();
    consoleWarnSpy.mockRestore();
    delete (window as unknown as { indexedDB?: unknown }).indexedDB;
  });

  it('aborts an in-flight stream and clears it without resurrecting messages', async () => {
    models[0].downloaded = true;
    const original = fetchMock.getMockImplementation() as (input: RequestInfo | URL, init?: RequestInit) => Promise<Response>;
    let signal: AbortSignal | undefined;
    let release!: () => void;
    const gate = new Promise<void>((resolve) => {
      release = resolve;
    });
    fetchMock.mockImplementation(async (input: RequestInfo | URL, init?: RequestInit) => {
      if (String(input).endsWith('/api/models/qwen3-0.6b-q8/chat')) {
        signal = init?.signal ?? undefined;
        return {
          ok: true,
          status: 200,
          body: {
            getReader() {
              return {
                read: async () => {
                  await gate;
                  return { done: true, value: undefined };
                },
              };
            },
          },
        } as unknown as Response;
      }
      return original(input, init);
    });

    render(<App />);
    await screen.findByText('Your models. Your computer. Your call.');
    fireEvent.click(screen.getByRole('button', { name: /Get started/ }));
    fireEvent.click(screen.getByRole('button', { name: /Start Quiltmesh/ }));
    await screen.findByText('Qwen3 0.6B');
    fireEvent.click(screen.getByRole('button', { name: /^Chat$/ }));
    await screen.findByRole('heading', { name: 'Qwen3 0.6B is ready.' });
    fireEvent.change(screen.getByLabelText('Message Qwen3 0.6B'), { target: { value: 'QM-STREAM-CANARY' } });
    fireEvent.click(screen.getByRole('button', { name: /^Send$/ }));
    await waitFor(() => expect(signal).toBeTruthy());
    fireEvent.click(screen.getByRole('button', { name: /New chat/ }));
    expect(signal?.aborted).toBe(true);
    expect(screen.queryByText('QM-STREAM-CANARY')).toBeNull();
    expect(screen.getByRole('heading', { name: 'Qwen3 0.6B is ready.' })).toBeTruthy();
    release();
    await waitFor(() => expect(screen.queryByText(/Could not complete/)).toBeNull());
    expect(storageDump()).not.toContain('QM-STREAM-CANARY');
  });
  it('P10 route labels: displays daemon-derived SSE labels instead of UI text', async () => {
    models[0].downloaded = true;
    const original = fetchMock.getMockImplementation() as (input: RequestInfo | URL, init?: RequestInit) => Promise<Response>;
    const labels = {
      operatorProvenance: 'project-boost',
      contentReadability: 'operator-readable',
      verification: { manifest: 'signed', operatorRole: true, spotCheck: 'passed' },
    };
    fetchMock.mockImplementation(async (input: RequestInfo | URL, init?: RequestInit) => {
      if (String(input).endsWith('/api/models/qwen3-0.6b-q8/chat')) {
        return sseResponse(['labeled reply'], labels);
      }
      return original(input, init);
    });
    render(<App />);
    await screen.findByText('Your models. Your computer. Your call.');
    fireEvent.click(screen.getByRole('button', { name: /Get started/ }));
    fireEvent.click(screen.getByRole('button', { name: /Start Quiltmesh/ }));
    await screen.findByText('Qwen3 0.6B');
    fireEvent.click(screen.getByRole('button', { name: /^Chat$/ }));
    await screen.findByRole('heading', { name: 'Qwen3 0.6B is ready.' });
    expect(screen.getByText('Local · private on this device')).toBeTruthy();
    fireEvent.change(screen.getByLabelText('Message Qwen3 0.6B'), { target: { value: 'hello' } });
    fireEvent.click(screen.getByRole('button', { name: /^Send$/ }));
    await screen.findByText('labeled reply');
    expect(
      screen.getByText('Project boost · operator-readable · signed manifest · operator role verified · spot-check passed'),
    ).toBeTruthy();
    // New chat clears the per-conversation daemon label back to the local fallback.
    fireEvent.click(screen.getByRole('button', { name: /New chat/ }));
    expect(screen.getByText('Local · private on this device')).toBeTruthy();
  });

  it('Local chat: says the model is thinking, then shows the answer or that it ran out of room', async () => {
    models[0].downloaded = true;
    const original = fetchMock.getMockImplementation() as (input: RequestInfo | URL, init?: RequestInit) => Promise<Response>;
    let stream = controlledSseResponse();
    fetchMock.mockImplementation(async (input: RequestInfo | URL, init?: RequestInit) => {
      if (String(input).endsWith('/api/models/qwen3-0.6b-q8/chat')) return stream.response;
      return original(input, init);
    });
    render(<App />);
    await screen.findByText('Your models. Your computer. Your call.');
    fireEvent.click(screen.getByRole('button', { name: /Get started/ }));
    fireEvent.click(screen.getByRole('button', { name: /Start Quiltmesh/ }));
    await screen.findByText('Qwen3 0.6B');
    fireEvent.click(screen.getByRole('button', { name: /^Chat$/ }));
    await screen.findByRole('heading', { name: 'Qwen3 0.6B is ready.' });
    const ask = (text: string) => {
      fireEvent.change(screen.getByLabelText('Message Qwen3 0.6B'), { target: { value: text } });
      fireEvent.click(screen.getByRole('button', { name: /^Send$/ }));
    };

    ask('one');
    expect(await screen.findByText('Reading your message…')).toBeTruthy();
    stream.pushEvent({ thinking: true });
    expect(await screen.findByText('Thinking…')).toBeTruthy();
    expect(screen.queryByText('Reading your message…')).toBeNull();
    stream.pushEvent({ delta: 'first answer' });
    expect(await screen.findByText('first answer')).toBeTruthy();
    expect(screen.queryByText('Thinking…')).toBeNull();
    stream.close();
    await screen.findByRole('button', { name: /^Send$/ });

    stream = controlledSseResponse();
    ask('two');
    stream.pushEvent({ thinking: true });
    expect(await screen.findByText('Thinking…')).toBeTruthy();
    stream.close();
    expect(await screen.findByText(/ran out of room while thinking/)).toBeTruthy();
    expect(screen.queryByText('Thinking…')).toBeNull();
  });

  it('draft-first start: chats on the ready draft, says so, and labels draft replies', async () => {
    Object.assign(models[1], {
      downloaded: false,
      job: { modelId: 'qwen3-8b-q4km', status: 'downloading', progress: 40, bytesDone: 40, totalBytes: 100, speedMbps: 50, peerShare: 0 },
      draft: { modelId: 'qwen3-0.6b-q8', name: 'Qwen3 0.6B', ready: true },
    });
    const original = fetchMock.getMockImplementation() as (input: RequestInfo | URL, init?: RequestInit) => Promise<Response>;
    fetchMock.mockImplementation(async (input: RequestInfo | URL, init?: RequestInit) => {
      if (String(input).endsWith('/api/models/qwen3-8b-q4km/chat')) {
        return sseResponse(['draft reply'], undefined, {
          modelId: 'qwen3-0.6b-q8', name: 'Qwen3 0.6B', draft: true, forModelId: 'qwen3-8b-q4km',
        });
      }
      return original(input, init);
    });
    render(<App />);
    await screen.findByText('Your models. Your computer. Your call.');
    fireEvent.click(screen.getByRole('button', { name: /Get started/ }));
    fireEvent.click(screen.getByRole('button', { name: /Start Quiltmesh/ }));
    await screen.findByText('Qwen3 8B');
    const cards = screen.getAllByRole('button', { name: /Downloading 40%/ });
    fireEvent.click(cards[0]);
    fireEvent.click(await screen.findByRole('button', { name: /Start chatting with Qwen3 0.6B/ }));
    await screen.findByText(/Answering with Qwen3 0.6B while Qwen3 8B downloads \(40%\)/);
    fireEvent.change(screen.getByLabelText('Message Qwen3 8B'), { target: { value: 'hello' } });
    fireEvent.click(screen.getByRole('button', { name: /^Send$/ }));
    await screen.findByText('draft reply');
    expect(screen.getByText('Answered by Qwen3 0.6B (smaller draft model)')).toBeTruthy();
  });

  it('flags sensitive draft content locally without blocking send or storing text', async () => {
    models[0].downloaded = true;
    const original = fetchMock.getMockImplementation() as (input: RequestInfo | URL, init?: RequestInit) => Promise<Response>;
    fetchMock.mockImplementation(async (input: RequestInfo | URL, init?: RequestInit) => {
      if (String(input).endsWith('/api/models/qwen3-0.6b-q8/chat')) {
        return sseResponse(['sensitive reply']);
      }
      return original(input, init);
    });
    render(<App />);
    await screen.findByText('Your models. Your computer. Your call.');
    fireEvent.click(screen.getByRole('button', { name: /Get started/ }));
    fireEvent.click(screen.getByRole('button', { name: /Start Quiltmesh/ }));
    await screen.findByText('Qwen3 0.6B');
    fireEvent.click(screen.getByRole('button', { name: /^Chat$/ }));
    await screen.findByRole('heading', { name: 'Qwen3 0.6B is ready.' });
    const secretCanary = 'QM-SENSITIVE-CANARY-7a3c';
    const textarea = screen.getByLabelText('Message Qwen3 0.6B');
    fireEvent.change(textarea, { target: { value: `My password is ${secretCanary}` } });
    const warning = await screen.findByText(/secret-like details/);
    expect(warning.textContent).toContain('Local inference keeps it on this PC');
    // The warning names fixed categories only; it never repeats matched text.
    expect(warning.textContent).not.toContain(secretCanary);
    expect(storageDump()).toBe('local:qm.appearance=system\nlocal:qm.preview.onboarded=1\ncookie:');
    // The warning is non-blocking: sending still works.
    fireEvent.click(screen.getByRole('button', { name: /^Send$/ }));
    await screen.findByText('sensitive reply');
    expect(storageDump()).not.toContain(secretCanary);
  });

  it('says when the oldest messages of a long chat were left out', async () => {
    models[0].downloaded = true;
    let replies = 0;
    const original = fetchMock.getMockImplementation() as (input: RequestInfo | URL, init?: RequestInit) => Promise<Response>;
    fetchMock.mockImplementation(async (input: RequestInfo | URL, init?: RequestInit) => {
      if (String(input).endsWith('/api/models/qwen3-0.6b-q8/chat')) {
        replies += 1;
        return sseResponse([`reply ${replies}`], undefined, undefined, replies === 2);
      }
      return original(input, init);
    });
    render(<App />);
    await screen.findByText('Your models. Your computer. Your call.');
    fireEvent.click(screen.getByRole('button', { name: /Get started/ }));
    fireEvent.click(screen.getByRole('button', { name: /Start Quiltmesh/ }));
    await screen.findByText('Qwen3 0.6B');
    fireEvent.click(screen.getByRole('button', { name: /^Chat$/ }));
    await screen.findByRole('heading', { name: 'Qwen3 0.6B is ready.' });
    const note = 'Long chat: the oldest messages were left out.';
    for (const turn of [1, 2]) {
      fireEvent.change(screen.getByLabelText('Message Qwen3 0.6B'), { target: { value: `question ${turn}` } });
      fireEvent.click(await screen.findByRole('button', { name: /^Send$/ }));
      await screen.findByText(`reply ${turn}`);
      expect(screen.queryAllByText(note)).toHaveLength(turn - 1);
    }
  });

  it('exports a conversation only after an explicit user action and warning', async () => {
    models[0].downloaded = true;
    const original = fetchMock.getMockImplementation() as (input: RequestInfo | URL, init?: RequestInit) => Promise<Response>;
    fetchMock.mockImplementation(async (input: RequestInfo | URL, init?: RequestInit) => {
      if (String(input).endsWith('/api/models/qwen3-0.6b-q8/chat')) {
        return sseResponse(['exportable reply']);
      }
      return original(input, init);
    });
    const createURL = vi.fn(() => 'blob:qm-export');
    const revokeURL = vi.fn();
    const createDesc = Object.getOwnPropertyDescriptor(URL, 'createObjectURL');
    const revokeDesc = Object.getOwnPropertyDescriptor(URL, 'revokeObjectURL');
    Object.defineProperty(URL, 'createObjectURL', { value: createURL, configurable: true, writable: true });
    Object.defineProperty(URL, 'revokeObjectURL', { value: revokeURL, configurable: true, writable: true });
    const downloaded: string[] = [];
    const clickSpy = vi.spyOn(HTMLAnchorElement.prototype, 'click').mockImplementation(function (this: HTMLAnchorElement) {
      downloaded.push(this.download);
    });
    const confirmSpy = vi.spyOn(window, 'confirm').mockReturnValue(true);
    try {
      render(<App />);
      await screen.findByText('Your models. Your computer. Your call.');
      fireEvent.click(screen.getByRole('button', { name: /Get started/ }));
      fireEvent.click(screen.getByRole('button', { name: /Start Quiltmesh/ }));
      await screen.findByText('Qwen3 0.6B');
      fireEvent.click(screen.getByRole('button', { name: /^Chat$/ }));
      await screen.findByRole('heading', { name: 'Qwen3 0.6B is ready.' });
      fireEvent.change(screen.getByLabelText('Message Qwen3 0.6B'), { target: { value: 'hello export' } });
      fireEvent.click(screen.getByRole('button', { name: /^Send$/ }));
      await screen.findByText('exportable reply');
      fireEvent.click(screen.getByRole('button', { name: /Export this conversation/ }));
      expect(confirmSpy).toHaveBeenCalledWith(expect.stringContaining('exported file will contain your prompts'));
      expect(createURL).toHaveBeenCalledTimes(1);
      expect(revokeURL).toHaveBeenCalledWith('blob:qm-export');
      expect(downloaded).toHaveLength(1);
      expect(downloaded[0]).toMatch(/^quiltmesh-chat-\d{8}T\d{6}Z\.md$/);
      expect(await screen.findByText(/Downloaded a local export file/)).toBeTruthy();
      expect(storageDump()).toBe('local:qm.appearance=system\nlocal:qm.preview.onboarded=1\ncookie:');
      // Cancelling the plain warning writes nothing.
      confirmSpy.mockReturnValue(false);
      fireEvent.click(screen.getByRole('button', { name: /Export this conversation/ }));
      expect(createURL).toHaveBeenCalledTimes(1);
    } finally {
      clickSpy.mockRestore();
      confirmSpy.mockRestore();
      if (createDesc) Object.defineProperty(URL, 'createObjectURL', createDesc);
      else delete (URL as unknown as { createObjectURL?: unknown }).createObjectURL;
      if (revokeDesc) Object.defineProperty(URL, 'revokeObjectURL', revokeDesc);
      else delete (URL as unknown as { revokeObjectURL?: unknown }).revokeObjectURL;
    }
  });

  it('P7 telemetry absence: fresh install makes only local daemon API requests', async () => {
    const sendBeacon = vi.fn();
    Object.defineProperty(navigator, 'sendBeacon', {
      value: sendBeacon,
      configurable: true,
    });
    const webSocket = vi.fn();
    vi.stubGlobal('WebSocket', webSocket);

    render(<App />);
    expect(await screen.findByText('Your models. Your computer. Your call.')).toBeTruthy();
    fireEvent.click(screen.getByRole('button', { name: /Get started/ }));
    fireEvent.click(screen.getByRole('button', { name: /Start Quiltmesh/ }));
    expect(await screen.findByText('Qwen3 0.6B')).toBeTruthy();

    const urls = fetchMock.mock.calls.map(([input]) => String(input));
    expect(urls.length).toBeGreaterThan(0);
    for (const url of urls) {
      expect(url.startsWith('/api/')).toBe(true);
      const lower = url.toLowerCase();
      expect(lower).not.toContain('telemetry');
      expect(lower).not.toContain('analytics');
    }
    expect(sendBeacon).not.toHaveBeenCalled();
    expect(webSocket).not.toHaveBeenCalled();
    // Only the onboarding flag may exist; no telemetry/analytics counters or IDs.
    expect(storageDump()).toBe('local:qm.appearance=system\nlocal:qm.preview.onboarded=1\ncookie:');
  });


  it('shared requester chat works without a local model and protects/restores placeholders locally', async () => {
    settings = { ...baseSettings, sharedMode: true };
    models[0].sharedReady = true;
    const original = fetchMock.getMockImplementation() as (input: RequestInfo | URL, init?: RequestInit) => Promise<Response>;
    const sharedBodies: string[] = [];
    fetchMock.mockImplementation(async (input: RequestInfo | URL, init?: RequestInit) => {
      const url = String(input);
      if (url.endsWith('/api/models/qwen3-0.6b-q8/shared-chat')) {
        sharedBodies.push(String(init?.body ?? ''));
        return jsonResponse({
          reply: 'Hello __QM_NAME_2__ at __QM_EMAIL_1__',
          manifest: `man:${'ab'.repeat(32)}`,
          requestId: 'req-shared-1',
          leaseId: 'lease-shared-1',
          donorId: 'ed25519:donor',
          receiptId: 'rcpt-shared-1',
          receipt: null,
          labels: {
            operatorProvenance: 'project-boost',
            contentReadability: 'operator-readable',
            verification: { manifest: 'preview', operatorRole: true, spotCheck: 'none' },
          },
        });
      }
      if (url.endsWith('/api/models/qwen3-0.6b-q8/chat')) {
        throw new Error('local chat must not be used in Shared mode for a shared-ready model');
      }
      return original(input, init);
    });
    render(<App />);
    await screen.findByText('Your models. Your computer. Your call.');
    fireEvent.click(screen.getByRole('button', { name: /Get started/ }));
    fireEvent.click(screen.getByRole('button', { name: /Start Quiltmesh/ }));
    await screen.findByText('Qwen3 0.6B');
    fireEvent.click(await screen.findByRole('button', { name: /Chat using Shared mode/ }));
    await screen.findByRole('heading', { name: 'Qwen3 0.6B is ready.' });
    expect(screen.getByText('Shared mode · helping PCs can read it')).toBeTruthy();
    expect(screen.queryByText(/isn’t on this PC yet/)).toBeNull();

    const sensitivePrompt = 'My password is hunter2. Contact alice@example.com from Alice Smith';
    fireEvent.change(screen.getByLabelText('Message Qwen3 0.6B'), { target: { value: sensitivePrompt } });
    expect((await screen.findByText(/Shared mode donors can read prompts/)).textContent).toContain('masked locally');
    fireEvent.click(screen.getByRole('button', { name: /^Send$/ }));
    await screen.findByText('Hello Alice Smith at alice@example.com');
    expect(screen.getByText('Project boost · operator-readable · operator role verified')).toBeTruthy();
    expect(screen.getByText(sensitivePrompt)).toBeTruthy();
    expect(sharedBodies).toHaveLength(1);
    expect(sharedBodies[0]).toContain('__QM_EMAIL_1__');
    expect(sharedBodies[0]).toContain('__QM_NAME_2__');
    expect(sharedBodies[0]).not.toContain('alice@example.com');
    expect(sharedBodies[0]).not.toContain('Alice Smith');
    expect(storageDump()).toBe('local:qm.appearance=system\nlocal:qm.preview.onboarded=1\ncookie:');

    // New chat clears the in-memory vault so numbering and mappings restart,
    // and no prompt/reply/placeholder content persists in Web Storage.
    fireEvent.click(screen.getByRole('button', { name: /New chat/ }));
    expect(screen.queryByText(sensitivePrompt)).toBeNull();
    fireEvent.change(screen.getByLabelText('Message Qwen3 0.6B'), { target: { value: 'Contact bob@example.com from Bob Jones' } });
    fireEvent.click(screen.getByRole('button', { name: /^Send$/ }));
    await screen.findByText('Hello Bob Jones at bob@example.com');
    expect(sharedBodies).toHaveLength(2);
    expect(sharedBodies[1]).toContain('__QM_EMAIL_1__');
    expect(sharedBodies[1]).toContain('__QM_NAME_2__');
    expect(sharedBodies[1]).not.toContain('bob@example.com');
    expect(sharedBodies[1]).not.toContain('Bob Jones');
    expect(storageDump()).toBe('local:qm.appearance=system\nlocal:qm.preview.onboarded=1\ncookie:');
    expect(storageDump()).not.toContain('QM-');
    expect(storageDump()).not.toContain('alice@example.com');
    expect(storageDump()).not.toContain('bob@example.com');
  });

  const memoryRoutes = (enabled: boolean, chat: (url: string, body: string) => Response | undefined) => {
    const saved = [{ id: 'is-vegetarian.md', text: 'Is vegetarian.' }];
    const calls: string[] = [];
    let on = enabled;
    const original = fetchMock.getMockImplementation() as (input: RequestInfo | URL, init?: RequestInit) => Promise<Response>;
    fetchMock.mockImplementation(async (input: RequestInfo | URL, init?: RequestInit) => {
      const url = String(input);
      const body = String(init?.body ?? '');
      if (url.includes('/api/memories')) {
        calls.push(`${init?.method ?? 'GET'} ${url.slice(url.indexOf('/api/memories'))} ${body}`);
        if (url.endsWith('/pick')) {
          const { skip } = JSON.parse(body) as { skip: string[] };
          return jsonResponse({ memories: saved.filter((memory) => !skip.includes(memory.text)) });
        }
        if (init?.method === 'PUT') on = (JSON.parse(body) as { enabled: boolean }).enabled;
        if (init?.method === 'POST') saved.unshift({ id: `${saved.length}.md`, ...(JSON.parse(body) as { text: string }) });
        if (init?.method === 'DELETE') {
          saved.splice(0, 1);
          return new Response(null, { status: 204 });
        }
        return jsonResponse({ enabled: on, folder: '/state/memory', memories: saved });
      }
      return chat(url, body) ?? original(input, init);
    });
    return calls;
  };
  const enterApp = async () => {
    render(<App />);
    await screen.findByText('Your models. Your computer. Your call.');
    fireEvent.click(screen.getByRole('button', { name: /Get started/ }));
    fireEvent.click(screen.getByRole('button', { name: /Start Quiltmesh/ }));
    await screen.findByText('Qwen3 0.6B');
  };
  const say = (text: string) => {
    fireEvent.change(screen.getByLabelText('Message Qwen3 0.6B'), { target: { value: text } });
    fireEvent.click(screen.getByRole('button', { name: /^Send$/ }));
  };

  it('sends each memory once in a Local chat, shows it and saves only chosen suggestions', async () => {
    models[0].downloaded = true;
    const bodies: string[] = [];
    const calls = memoryRoutes(true, (url, body) => {
      if (!url.endsWith('/api/models/qwen3-0.6b-q8/chat')) return undefined;
      bodies.push(body);
      return sseResponse(body.includes('What the person wrote') ? ['- Has a cat.\n- Lives in Leeds.\n- Password is hunter2.'] : [`reply ${bodies.length}`]);
    });
    await enterApp();
    fireEvent.click(screen.getByRole('button', { name: /^Chat$/ }));
    await screen.findByRole('button', { name: /Suggest memories/ });
    say('Dinner ideas?');
    await screen.findByText('reply 1');
    expect(bodies[0]).toContain('- Is vegetarian.');
    expect(screen.getByText('Used 1 memory')).toBeTruthy();
    say('And dessert?');
    await screen.findByText('reply 2');
    expect(bodies[1].match(/Is vegetarian/g)).toHaveLength(1);

    fireEvent.click(screen.getByRole('button', { name: /Suggest memories/ }));
    fireEvent.click(await screen.findByRole('button', { name: 'Save: Has a cat.' }));
    fireEvent.click(screen.getByRole('button', { name: 'Skip: Lives in Leeds.' }));
    await screen.findByText('Nothing else to save.');
    expect(screen.queryByText(/hunter2/)).toBeNull();
    expect(calls.filter((call) => call.startsWith('POST /api/memories '))).toEqual(['POST /api/memories {"text":"Has a cat."}']);
  });

  it('never picks or sends memories in Shared mode', async () => {
    settings = { ...baseSettings, sharedMode: true };
    models[0].sharedReady = true;
    let sent = '';
    const calls = memoryRoutes(true, (url, body) => {
      if (!url.endsWith('/shared-chat')) return undefined;
      sent = body;
      return jsonResponse({ reply: 'shared reply', requestId: 'r', receipt: null });
    });
    await enterApp();
    fireEvent.click(await screen.findByRole('button', { name: /Chat using Shared mode/ }));
    await screen.findByText(/Your saved memories are not used in Shared mode/);
    expect(screen.queryByRole('button', { name: /Suggest memories/ })).toBeNull();
    say('Dinner ideas?');
    await screen.findByText('shared reply');
    expect(sent).toContain('Dinner ideas?');
    expect(sent).not.toContain('vegetarian');
    expect(calls.some((call) => call.includes('/pick'))).toBe(false);
  });

  it('leaves memories alone until they are turned on', async () => {
    models[0].downloaded = true;
    const calls = memoryRoutes(false, (url) => (url.endsWith('/chat') ? sseResponse(['plain reply']) : undefined));
    await enterApp();
    fireEvent.click(screen.getByRole('button', { name: /^Chat$/ }));
    await screen.findByRole('heading', { name: 'Qwen3 0.6B is ready.' });
    expect(screen.queryByRole('button', { name: /Suggest memories/ })).toBeNull();
    say('Hello');
    await screen.findByText('plain reply');
    expect(calls.some((call) => call.includes('/pick'))).toBe(false);

    fireEvent.click(screen.getByRole('button', { name: /^Memory$/ }));
    fireEvent.click(await screen.findByRole('switch', { name: 'Use memories in Local chats' }));
    await waitFor(() => expect(calls).toContain('PUT /api/memories {"enabled":true}'));
    fireEvent.change(screen.getByLabelText('New memory'), { target: { value: 'Has a cat.' } });
    fireEvent.click(screen.getByRole('button', { name: 'Save' }));
    await screen.findByText('Has a cat.');
    vi.spyOn(window, 'confirm').mockReturnValue(true);
    fireEvent.click(screen.getByRole('button', { name: 'Delete: Has a cat.' }));
    await waitFor(() => expect(screen.queryByText('Has a cat.')).toBeNull());
    expect(calls.some((call) => call.startsWith('DELETE /api/memories/1.md'))).toBe(true);
    fireEvent.click(screen.getByRole('button', { name: /^Chat$/ }));
    expect(await screen.findByRole('button', { name: /Suggest memories/ })).toBeTruthy();
  });

  it('lets the user report a Shared mode answer with metadata only', async () => {
    settings = { ...baseSettings, sharedMode: true };
    models[0].sharedReady = true;
    const original = fetchMock.getMockImplementation() as (input: RequestInfo | URL, init?: RequestInit) => Promise<Response>;
    let reportBody: Record<string, unknown> = {};
    fetchMock.mockImplementation(async (input: RequestInfo | URL, init?: RequestInit) => {
      const url = String(input);
      if (url.endsWith('/api/models/qwen3-0.6b-q8/shared-chat')) {
        return jsonResponse({
          reply: 'Unsafe answer',
          manifest: `man:${'ab'.repeat(32)}`,
          requestId: 'req-shared-1',
          leaseId: 'lease-shared-1',
          donorId: 'ed25519:donor',
          receiptId: 'rcpt-shared-1',
          receipt: null,
          labels: {
            operatorProvenance: 'ordinary-donor',
            contentReadability: 'shared-donor-readable',
            verification: { manifest: 'preview', operatorRole: false, spotCheck: 'none' },
          },
        });
      }
      if (url.endsWith('/api/shared/reports')) {
        reportBody = JSON.parse(String(init?.body ?? '{}')) as Record<string, unknown>;
        return jsonResponse({ ok: true }, 202);
      }
      return original(input, init);
    });
    render(<App />);
    await screen.findByText('Your models. Your computer. Your call.');
    fireEvent.click(screen.getByRole('button', { name: /Get started/ }));
    fireEvent.click(screen.getByRole('button', { name: /Start Quiltmesh/ }));
    await screen.findByText('Qwen3 0.6B');
    fireEvent.click(await screen.findByRole('button', { name: /Chat using Shared mode/ }));
    await screen.findByRole('heading', { name: 'Qwen3 0.6B is ready.' });
    fireEvent.change(screen.getByLabelText('Message Qwen3 0.6B'), { target: { value: 'Email alice@example.com' } });
    fireEvent.click(screen.getByRole('button', { name: /^Send$/ }));
    await screen.findByText('Unsafe answer');

    fireEvent.click(screen.getByRole('button', { name: 'Report this answer from Qwen3 0.6B' }));
    fireEvent.change(screen.getByLabelText('Report reason for Qwen3 0.6B'), { target: { value: 'Harassment or hate' } });
    fireEvent.change(screen.getByLabelText('Report note for Qwen3 0.6B'), { target: { value: 'threatening reply' } });
    fireEvent.click(screen.getByRole('button', { name: 'Send report' }));
    await waitFor(() => expect(reportBody.reason).toBe('Harassment or hate'));
    expect(reportBody.note).toBe('threatening reply');
    expect(reportBody.model).toBe('qwen3-0.6b-q8');
    expect(reportBody.bucket).toBe(anonymousBucket());
    const sent = JSON.stringify(reportBody);
    expect(sent).not.toContain('alice@example.com');
    expect(sent).not.toContain('Unsafe answer');
    expect(await screen.findByText('Report sent to maintainers')).toBeTruthy();
    expect(screen.queryByRole('button', { name: /Report this answer/ })).toBeNull();
    expect(storageDump()).not.toContain(anonymousBucket());
  });

  it('shows what this PC is helping with on Share & donate', async () => {
    settings = { ...baseSettings, sharedMode: true };
    helpStatus = {
      state: 'helping',
      model: 'qwen3-8b-q4km',
      layerStart: 12,
      layerEnd: 20,
      seenAt: new Date(Date.now() - 60_000).toISOString(),
    };
    render(<App />);
    await screen.findByText('Your models. Your computer. Your call.');
    fireEvent.click(screen.getByRole('button', { name: /Get started/ }));
    fireEvent.click(screen.getByRole('button', { name: /Start Quiltmesh/ }));
    await screen.findByText('Qwen3 0.6B');
    fireEvent.click(screen.getByRole('button', { name: /Share & donate/ }));
    expect(await screen.findByText('Helping with Qwen3 8B, layers 12–20')).toBeTruthy();
    expect(await screen.findByText('Seen by the network 1 minute ago')).toBeTruthy();
  });

  it('shows tracker capacity availability for Shared mode models', async () => {
    settings = { ...baseSettings, sharedMode: true };
    models[1].sharedReady = true;
    capacity = {
      models: [{ manifest: `man:${'ab'.repeat(32)}`, layers: 36, covered: 10, free: false, waiting: 0, needed: 4 }],
      donors: { helping: 1, busy: 0, fetching: 0, waiting: 0 },
    };
    render(<App />);
    await screen.findByText('Your models. Your computer. Your call.');
    fireEvent.click(screen.getByRole('button', { name: /Get started/ }));
    fireEvent.click(screen.getByRole('button', { name: /Start Quiltmesh/ }));
    await screen.findByText('Qwen3 0.6B');
    expect(await screen.findByText('Needs 4 more donors')).toBeTruthy();
    expect(screen.queryByRole('button', { name: /Chat using Shared mode/ })).toBeNull();
    const card = screen.getByRole('heading', { name: 'Qwen3 8B' }).closest('article');
    expect(card).toBeTruthy();
    fireEvent.click(within(card as HTMLElement).getByRole('button', { name: /View model/ }));
    expect(await screen.findByText('Needs 4 more donors')).toBeTruthy();
    expect(screen.queryByRole('button', { name: /Chat using Shared mode/ })).toBeNull();
  });

  it('marks a fully covered Shared mode model ready with a speed caveat', async () => {
    settings = { ...baseSettings, sharedMode: true };
    models[1].sharedReady = true;
    capacity = {
      models: [{ manifest: `man:${'ab'.repeat(32)}`, layers: 36, covered: 36, free: true, waiting: 0, needed: 0 }],
      donors: { helping: 3, busy: 0, fetching: 0, waiting: 0 },
    };
    render(<App />);
    await screen.findByText('Your models. Your computer. Your call.');
    fireEvent.click(screen.getByRole('button', { name: /Get started/ }));
    fireEvent.click(screen.getByRole('button', { name: /Start Quiltmesh/ }));
    await screen.findByText('Qwen3 0.6B');
    expect(await screen.findByText('Ready in Shared mode · may be slow')).toBeTruthy();
    expect(screen.getByRole('button', { name: /Chat using Shared mode/ })).toBeTruthy();
  });

  it('tells people when a model they asked about is ready', async () => {
    window.localStorage.setItem('quiltmesh.tell-me-when-ready', '["qwen3-8b-q4km"]');
    settings = { ...baseSettings, sharedMode: true };
    models[1].sharedReady = true;
    capacity = {
      models: [{ manifest: `man:${'ab'.repeat(32)}`, layers: 36, covered: 36, free: true, waiting: 0, needed: 0 }],
      donors: { helping: 3, busy: 0, fetching: 0, waiting: 0 },
    };
    render(<App />);
    await screen.findByText('Your models. Your computer. Your call.');
    fireEvent.click(screen.getByRole('button', { name: /Get started/ }));
    fireEvent.click(screen.getByRole('button', { name: /Start Quiltmesh/ }));
    expect(await screen.findByText('Qwen3 8B is ready in Shared mode.')).toBeTruthy();
    fireEvent.click(screen.getByRole('button', { name: 'Open chat' }));
    await screen.findByRole('heading', { name: 'Qwen3 8B is ready.' });
    expect(screen.queryByText('Qwen3 8B is ready in Shared mode.')).toBeNull();
    expect(window.localStorage.getItem('quiltmesh.tell-me-when-ready')).toBeNull();
  });

  it('lets people ask to hear when a model is ready, and change their mind', async () => {
    settings = { ...baseSettings, sharedMode: true };
    models[1].sharedReady = true;
    capacity = {
      models: [{ manifest: `man:${'ab'.repeat(32)}`, layers: 36, covered: 10, free: false, waiting: 0, needed: 4 }],
      donors: { helping: 1, busy: 0, fetching: 0, waiting: 0 },
    };
    render(<App />);
    await screen.findByText('Your models. Your computer. Your call.');
    fireEvent.click(screen.getByRole('button', { name: /Get started/ }));
    fireEvent.click(screen.getByRole('button', { name: /Start Quiltmesh/ }));
    await screen.findByText('Needs 4 more donors');
    const card = screen.getByRole('heading', { name: 'Qwen3 8B' }).closest('article');
    fireEvent.click(within(card as HTMLElement).getByRole('button', { name: /View model/ }));
    fireEvent.click(await screen.findByRole('button', { name: 'Tell me when ready' }));
    expect(window.localStorage.getItem('quiltmesh.tell-me-when-ready')).toBe('["qwen3-8b-q4km"]');
    expect(screen.queryByText('Qwen3 8B is ready in Shared mode.')).toBeNull();
    fireEvent.click(screen.getByRole('button', { name: "We'll tell you here" }));
    expect(window.localStorage.getItem('quiltmesh.tell-me-when-ready')).toBeNull();
  });

  it('streams Shared mode replies, shows the line and labels project servers', async () => {
    settings = { ...baseSettings, sharedMode: true };
    models[1].sharedReady = true;
    const stream = controlledSseResponse();
    const original = fetchMock.getMockImplementation() as (input: RequestInfo | URL, init?: RequestInit) => Promise<Response>;
    const sharedBodies: string[] = [];
    fetchMock.mockImplementation(async (input: RequestInfo | URL, init?: RequestInit) => {
      if (String(input).endsWith('/api/models/qwen3-8b-q4km/shared-chat')) {
        sharedBodies.push(String(init?.body ?? ''));
        return stream.response;
      }
      return original(input, init);
    });
    render(<App />);
    await screen.findByText('Your models. Your computer. Your call.');
    fireEvent.click(screen.getByRole('button', { name: /Get started/ }));
    fireEvent.click(screen.getByRole('button', { name: /Start Quiltmesh/ }));
    await screen.findByText('Qwen3 0.6B');
    fireEvent.click(screen.getByRole('button', { name: /Chat using Shared mode/ }));
    await screen.findByRole('heading', { name: 'Qwen3 8B is ready.' });
    fireEvent.change(screen.getByLabelText('Message Qwen3 8B'), {
      target: { value: 'Email alice@example.com' },
    });
    fireEvent.click(screen.getByRole('button', { name: /^Send$/ }));

    stream.pushEvent({
      labels: {
        operatorProvenance: 'ordinary-donor',
        contentReadability: 'shared-donor-readable',
        verification: { manifest: 'signed', operatorRole: false, spotCheck: 'none' },
      },
    });
    stream.pushEvent({ waiting: { position: 4 } });
    expect(await screen.findByText("Busy, you're number 4 in line")).toBeTruthy();
    expect(screen.getByText(/Retrying automatically while you wait/)).toBeTruthy();

    stream.pushEvent({ connecting: true });
    expect(await screen.findByText('Connecting to donors…')).toBeTruthy();
    stream.pushEvent({ thinking: 'A plan nobody asked to see' });
    expect(await screen.findByText('Thinking…')).toBeTruthy();
    expect(screen.queryByText(/A plan nobody asked to see/)).toBeNull();

    stream.pushEvent({ delta: 'Hello __QM_EMAIL' });
    stream.pushEvent({ delta: '_1__' });
    stream.pushEvent({ done: true, projectServers: true });
    stream.close();
    expect(await screen.findByText('Hello alice@example.com')).toBeTruthy();
    expect(screen.getByText('helped by project servers')).toBeTruthy();
    expect(sharedBodies[0]).toContain('"stream":true');
    expect(sharedBodies[0]).toContain('__QM_EMAIL_1__');
    expect(sharedBodies[0]).not.toContain('alice@example.com');
  });

  it('opens Chat on a Shared model that can answer now', async () => {
    settings = { ...baseSettings, sharedMode: true };
    models[1].sharedReady = true;
    models.push({ ...models[1], id: 'qwen4-35b-a3b-q4km', name: 'Qwen4 35B' });
    const manifest = `man:${'ab'.repeat(32)}`;
    capacity = {
      models: [
        { manifest, layers: 36, covered: 36, free: true, waiting: 0, needed: 0 },
        { manifest, layers: 40, covered: 0, free: false, waiting: 0, needed: 8 },
      ],
      donors: { helping: 3, busy: 0, fetching: 0, waiting: 0 },
    };
    render(<App />);
    await screen.findByText('Your models. Your computer. Your call.');
    fireEvent.click(screen.getByRole('button', { name: /Get started/ }));
    fireEvent.click(screen.getByRole('button', { name: /Start Quiltmesh/ }));
    await screen.findByText('Needs 8 more donors');
    fireEvent.click(within(screen.getByRole('navigation')).getByRole('button', { name: /^Chat/ }));
    await screen.findByRole('heading', { name: 'Qwen3 8B is ready.' });
  });

  it('opens Chat on a Shared model that lacks the fewest donors', async () => {
    settings = { ...baseSettings, sharedMode: true };
    models[1].sharedReady = true;
    models.push({ ...models[1], id: 'qwen4-35b-a3b-q4km', name: 'Qwen4 35B' });
    const manifest = `man:${'ab'.repeat(32)}`;
    capacity = {
      models: [
        { manifest, layers: 36, covered: 16, free: false, waiting: 0, needed: 4 },
        { manifest, layers: 40, covered: 0, free: false, waiting: 0, needed: 8 },
      ],
      donors: { helping: 3, busy: 0, fetching: 0, waiting: 0 },
    };
    render(<App />);
    await screen.findByText('Your models. Your computer. Your call.');
    fireEvent.click(screen.getByRole('button', { name: /Get started/ }));
    fireEvent.click(screen.getByRole('button', { name: /Start Quiltmesh/ }));
    await screen.findByText('Needs 8 more donors');
    fireEvent.click(within(screen.getByRole('navigation')).getByRole('button', { name: /^Chat/ }));
    await screen.findByRole('heading', { name: 'Qwen3 8B: needs 4 more donors' });
  });

  it('names a Shared chat by a random ID that New chat changes', async () => {
    settings = { ...baseSettings, sharedMode: true };
    models[1].sharedReady = true;
    const original = fetchMock.getMockImplementation() as (input: RequestInfo | URL, init?: RequestInit) => Promise<Response>;
    const chats: string[] = [];
    fetchMock.mockImplementation(async (input: RequestInfo | URL, init?: RequestInit) => {
      if (String(input).endsWith('/api/models/qwen3-8b-q4km/shared-chat')) {
        chats.push((JSON.parse(String(init?.body)) as { chat: string }).chat);
        const stream = controlledSseResponse();
        stream.pushEvent({ delta: `Reply ${chats.length}` });
        stream.pushEvent({ done: true });
        stream.close();
        return stream.response;
      }
      return original(input, init);
    });
    render(<App />);
    await screen.findByText('Your models. Your computer. Your call.');
    fireEvent.click(screen.getByRole('button', { name: /Get started/ }));
    fireEvent.click(screen.getByRole('button', { name: /Start Quiltmesh/ }));
    await screen.findByText('Qwen3 0.6B');
    fireEvent.click(screen.getByRole('button', { name: /Chat using Shared mode/ }));
    await screen.findByRole('heading', { name: 'Qwen3 8B is ready.' });
    const send = async (n: number) => {
      fireEvent.change(screen.getByLabelText('Message Qwen3 8B'), { target: { value: `Question ${n}` } });
      fireEvent.click(screen.getByRole('button', { name: /^Send$/ }));
      await screen.findByText(`Reply ${n}`);
      await screen.findByRole('button', { name: /^Send$/ });
    };
    await send(1);
    await send(2);
    fireEvent.click(screen.getByRole('button', { name: /New chat/ }));
    await send(3);
    expect(chats[0]).toMatch(/^[0-9a-f-]{36}$/);
    expect(chats[1]).toBe(chats[0]);
    expect(chats[2]).not.toBe(chats[0]);
  });

  it('offers the largest local fit when Shared mode is full', async () => {
    settings = { ...baseSettings, sharedMode: true };
    models[1].sharedReady = true;
    const stream = controlledSseResponse();
    const original = fetchMock.getMockImplementation() as (input: RequestInfo | URL, init?: RequestInit) => Promise<Response>;
    fetchMock.mockImplementation(async (input: RequestInfo | URL, init?: RequestInit) => {
      if (String(input).endsWith('/api/models/qwen3-8b-q4km/shared-chat')) return stream.response;
      return original(input, init);
    });
    render(<App />);
    await screen.findByText('Your models. Your computer. Your call.');
    fireEvent.click(screen.getByRole('button', { name: /Get started/ }));
    fireEvent.click(screen.getByRole('button', { name: /Start Quiltmesh/ }));
    await screen.findByText('Qwen3 0.6B');
    fireEvent.click(screen.getByRole('button', { name: /Chat using Shared mode/ }));
    await screen.findByRole('heading', { name: 'Qwen3 8B is ready.' });
    fireEvent.change(screen.getByLabelText('Message Qwen3 8B'), { target: { value: 'hello' } });
    fireEvent.click(screen.getByRole('button', { name: /^Send$/ }));
    stream.pushEvent({ error: 'Shared mode is full right now, try again soon', code: 'full' });
    stream.close();
    expect(await screen.findByText('Shared mode is full right now, try again soon')).toBeTruthy();
    expect(screen.getByRole('button', { name: /Use Qwen3 8B in Local mode/ })).toBeTruthy();
    expect(screen.getByRole('button', { name: /Open Share & donate/ })).toBeTruthy();
  });

  it('offers Share & donate when Shared mode needs more donors', async () => {
    settings = { ...baseSettings, sharedMode: true };
    models[1].sharedReady = true;
    const stream = controlledSseResponse();
    const original = fetchMock.getMockImplementation() as (input: RequestInfo | URL, init?: RequestInit) => Promise<Response>;
    fetchMock.mockImplementation(async (input: RequestInfo | URL, init?: RequestInit) => {
      if (String(input).endsWith('/api/models/qwen3-8b-q4km/shared-chat')) return stream.response;
      return original(input, init);
    });
    render(<App />);
    await screen.findByText('Your models. Your computer. Your call.');
    fireEvent.click(screen.getByRole('button', { name: /Get started/ }));
    fireEvent.click(screen.getByRole('button', { name: /Start Quiltmesh/ }));
    await screen.findByText('Qwen3 0.6B');
    fireEvent.click(screen.getByRole('button', { name: /Chat using Shared mode/ }));
    await screen.findByRole('heading', { name: 'Qwen3 8B is ready.' });
    fireEvent.change(screen.getByLabelText('Message Qwen3 8B'), { target: { value: 'hello' } });
    fireEvent.click(screen.getByRole('button', { name: /^Send$/ }));
    stream.pushEvent({ error: 'Needs 4 more donors', code: 'no_route', needed: 4 });
    stream.close();
    expect(await screen.findByText('Needs 4 more donors')).toBeTruthy();
    fireEvent.click(screen.getByRole('button', { name: /Open Share & donate/ }));
    expect(await screen.findByRole('heading', { name: 'Local by default. Shared only if you choose.' })).toBeTruthy();
  });

  it('keeps a partial Shared mode reply and retries it', async () => {
    settings = { ...baseSettings, sharedMode: true };
    models[1].sharedReady = true;
    const first = controlledSseResponse();
    const second = controlledSseResponse();
    let call = 0;
    const original = fetchMock.getMockImplementation() as (input: RequestInfo | URL, init?: RequestInit) => Promise<Response>;
    fetchMock.mockImplementation(async (input: RequestInfo | URL, init?: RequestInit) => {
      if (String(input).endsWith('/api/models/qwen3-8b-q4km/shared-chat')) {
        call += 1;
        return call === 1 ? first.response : second.response;
      }
      return original(input, init);
    });
    render(<App />);
    await screen.findByText('Your models. Your computer. Your call.');
    fireEvent.click(screen.getByRole('button', { name: /Get started/ }));
    fireEvent.click(screen.getByRole('button', { name: /Start Quiltmesh/ }));
    await screen.findByText('Qwen3 0.6B');
    fireEvent.click(screen.getByRole('button', { name: /Chat using Shared mode/ }));
    await screen.findByRole('heading', { name: 'Qwen3 8B is ready.' });
    fireEvent.change(screen.getByLabelText('Message Qwen3 8B'), { target: { value: 'hello' } });
    fireEvent.click(screen.getByRole('button', { name: /^Send$/ }));
    first.pushEvent({ delta: 'Partial answer' });
    first.pushEvent({ error: 'the reply stopped before it finished', code: 'partial' });
    first.close();
    expect(await screen.findByText('Partial answer')).toBeTruthy();
    expect(await screen.findByText('The reply stopped before it finished.')).toBeTruthy();
    fireEvent.click(screen.getByRole('button', { name: 'Try again' }));
    await waitFor(() => expect(call).toBe(2));
    second.pushEvent({ delta: 'Complete answer' });
    second.pushEvent({ done: true, projectServers: false });
    second.close();
    expect(await screen.findByText('Complete answer')).toBeTruthy();
    expect(screen.queryByText('Partial answer')).toBeNull();
  });

  it('embedding models show the embed path, not chat', async () => {
    models = models.map((m) =>
      m.id === 'qwen3-0.6b-q8'
        ? { ...m, id: 'nomic-embed', name: 'nomic-embed v1.5', class: 'embedding', pooling: 'mean', outputDim: 768, maxSeqLen: 512, normalize: true, downloaded: true }
        : m,
    );
    render(<App />);
    await screen.findByText('Your models. Your computer. Your call.');
    fireEvent.click(screen.getByRole('button', { name: /Get started/ }));
    fireEvent.click(screen.getByRole('button', { name: /Start Quiltmesh/ }));
    await screen.findByText('nomic-embed v1.5');
    // Card marks the class and offers embeddings, never chat.
    expect(screen.getAllByText('Embedding').length).toBeGreaterThan(0);
    expect(screen.getByRole('button', { name: /Embed text/ })).toBeTruthy();
    expect(screen.queryByRole('button', { name: /Open chat/ })).toBeNull();

    fireEvent.click(screen.getByRole('button', { name: /Embed text/ }));
    expect(await screen.findByRole('heading', { name: 'nomic-embed v1.5' })).toBeTruthy();
    expect(screen.getByText(/mean pooling/)).toBeTruthy();
    expect(screen.getByText(/768 dimensions/)).toBeTruthy();
  });

  it('sends text to a donor only when Shared embeddings are chosen', async () => {
    settings = { ...baseSettings, sharedMode: true };
    models = models.map((m) =>
      m.id === 'qwen3-0.6b-q8'
        ? { ...m, id: 'nomic-embed', name: 'nomic-embed v1.5', class: 'embedding', pooling: 'mean', outputDim: 768, sharedReady: true, downloaded: true }
        : m,
    );
    const original = fetchMock.getMockImplementation() as (input: RequestInfo | URL, init?: RequestInit) => Promise<Response>;
    const calls: { url: string; body: string }[] = [];
    let noRoute = false;
    fetchMock.mockImplementation(async (input: RequestInfo | URL, init?: RequestInit) => {
      const url = String(input);
      if (!url.endsWith('embeddings')) return original(input, init);
      calls.push({ url, body: String(init?.body ?? '') });
      if (noRoute) return jsonResponse({ error: 'no eligible shared route' }, 400);
      return jsonResponse({ model: 'nomic-embed', dim: 2, pooling: 'mean', vectors: [[0.5, -0.25]] });
    });
    render(<App />);
    await screen.findByText('Your models. Your computer. Your call.');
    fireEvent.click(screen.getByRole('button', { name: /Get started/ }));
    fireEvent.click(screen.getByRole('button', { name: /Start Quiltmesh/ }));
    fireEvent.click(await screen.findByRole('button', { name: /Embed text/ }));

    // Local stays the default with Shared mode on.
    expect(screen.getByRole('radio', { name: 'This device' }).getAttribute('aria-checked')).toBe('true');
    fireEvent.change(screen.getByLabelText('Text to embed'), { target: { value: 'my password is hunter2' } });
    expect(screen.queryByText(/The donor can read it/)).toBeNull();
    fireEvent.click(screen.getByRole('button', { name: /^Embed$/ }));
    await screen.findByText(/0\.500000/);
    expect(calls[0].url).toBe('/api/models/nomic-embed/embeddings');

    fireEvent.click(screen.getByRole('radio', { name: 'Shared mode' }));
    expect(screen.queryByText(/0\.500000/)).toBeNull();
    expect(screen.getByText(/who can read the text and its vector/)).toBeTruthy();
    expect(screen.getByText(/The donor can read it/)).toBeTruthy();
    fireEvent.click(screen.getByRole('button', { name: /^Embed$/ }));
    await screen.findByText(/0\.500000/);
    expect(calls[1]).toEqual({
      url: '/api/models/nomic-embed/shared-embeddings',
      body: JSON.stringify({ input: ['my password is hunter2'] }),
    });
    expect(screen.getByText('Shared mode · helping PCs can read it')).toBeTruthy();

    noRoute = true;
    fireEvent.click(screen.getByRole('button', { name: /^Embed$/ }));
    expect(await screen.findByText('Nobody is sharing this model right now.')).toBeTruthy();
  });

  it('offers Shared embeddings without a download only in Shared mode', async () => {
    models = models.map((m) =>
      m.id === 'qwen3-0.6b-q8'
        ? { ...m, id: 'nomic-embed', name: 'nomic-embed v1.5', class: 'embedding', pooling: 'mean', sharedReady: true, downloaded: false }
        : { ...m, sharedReady: false, downloaded: false },
    );
    for (const sharedMode of [false, true]) {
      settings = { ...baseSettings, sharedMode };
      const { unmount } = render(<App />);
      if (!sharedMode) {
        await screen.findByText('Your models. Your computer. Your call.');
        fireEvent.click(screen.getByRole('button', { name: /Get started/ }));
        fireEvent.click(screen.getByRole('button', { name: /Start Quiltmesh/ }));
      }
      fireEvent.click((await screen.findAllByRole('button', { name: /View model/ }))[0]);
      await screen.findByRole('heading', { name: 'nomic-embed v1.5' });
      const use = screen.queryByRole('button', { name: 'Use in Shared mode' });
      expect(Boolean(use)).toBe(sharedMode);
      if (use) {
        fireEvent.click(use);
        expect(screen.getByRole('radio', { name: 'Shared mode' }).getAttribute('aria-checked')).toBe('true');
        expect((screen.getByRole('radio', { name: 'This device' }) as HTMLButtonElement).disabled).toBe(true);
      }
      unmount();
    }
  });

  it('appearance toggle switches data-theme and persists across reload', async () => {
    render(<App />);
    await screen.findByText('Your models. Your computer. Your call.');
    fireEvent.click(screen.getByRole('button', { name: /Get started/ }));
    fireEvent.click(screen.getByRole('button', { name: /Start Quiltmesh/ }));
    await screen.findByText('Qwen3 0.6B');
    expect(document.documentElement.dataset.theme).toBe('light');

    fireEvent.click(screen.getByRole('button', { name: /Settings/ }));
    fireEvent.click(screen.getByRole('radio', { name: /Dark/ }));
    expect(document.documentElement.dataset.theme).toBe('dark');
    expect(window.localStorage.getItem('qm.appearance')).toBe('dark');

    fireEvent.click(screen.getByRole('radio', { name: /System/ }));
    expect(document.documentElement.dataset.theme).toBe('light');
    expect(window.localStorage.getItem('qm.appearance')).toBe('system');
  });
});
