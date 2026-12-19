// @vitest-environment jsdom
import { cleanup, fireEvent, render, screen, waitFor } from '@testing-library/react';
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest';
import App from './App';
import {
  resetDaemonConfigCache,
  type ApiDonationSettings,
  type ApiGovernorEnvelope,
  type ApiIdleState,
  type ApiModel,
  type ApiPowerState,
  type ApiSandboxReport,
} from './lib/daemon';
import { envelopeForSettings, requiresNativeApproval } from './lib/governor';

const baseSettings: ApiDonationSettings = {
  sharedMode: false,
  seeding: false,
  storageCache: false,
  cpu: false,
  gpu: false,
  uploadCapPct: 10,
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
      ram: { enabled: false, maxBytes: 2 << 30 },
      disk: { enabled: false, maxBytes: 50 << 30, maxFreePct: 10 },
      network: { enabled: false, upPct: 10, downPct: 10, upKbpsOverride: null, downKbpsOverride: null },
      uploadBytesMonth: 50 << 30,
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
    uploadCapPct: Math.floor(env.resources.network.upPct),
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

function sseResponse(deltas: string[]): Response {
  const events = deltas.map((delta) => `data: ${JSON.stringify({ delta })}\n\n`);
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
let fetchMock: ReturnType<typeof vi.fn>;
let tauriInvoke: ReturnType<typeof vi.fn>;

beforeEach(() => {
  window.localStorage.clear();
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
  fetchMock = vi.fn(async (input: RequestInfo | URL, init?: RequestInit) => {
    const url = String(input);
    if (url.endsWith('/api/status')) {
      return jsonResponse({
        version: '0.1.0',
        mode: settings.sharedMode ? 'shared' : 'local',
        device: {
          os: 'linux',
          arch: 'amd64',
          cpuCores: 12,
          ramTotalBytes: 24_000_000_000,
          ramAvailableBytes: 18_000_000_000,
          diskFreeBytes: 200_000_000_000,
          gpu: 'NVIDIA GeForce GTX 1080',
          vramGb: 8,
        },
        sharing: settings,
        activeDownloads: 0,
        downloaded: models.filter((m) => m.downloaded).length,
        uploadMonth: '2026-12',
        uploadBytes: 1_500_000_000,
        uploadCapBytes: 50 * 1024 ** 3,
        idle: idleState,
        power: powerState,
        sandbox: sandboxReport,
      });
    }
    if (url.endsWith('/api/catalog')) return jsonResponse(models);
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
    expect(screen.getByText(/1\.50 GB of 53\.69 GB this month/)).toBeTruthy();

    const sharedSwitch = screen.getByRole('switch', { name: 'Enable Shared mode' });
    expect(sharedSwitch.getAttribute('aria-checked')).toBe('false');
    const seedSwitch = screen.getByRole('switch', { name: 'Share models I downloaded' });
    expect(seedSwitch.getAttribute('aria-checked')).toBe('false');
    expect((seedSwitch as HTMLButtonElement).disabled).toBe(true);

    fireEvent.click(sharedSwitch);
    await waitFor(() => expect(settings.sharedMode).toBe(true));
    const enabledSeedSwitch = await screen.findByRole('switch', { name: 'Share models I downloaded' });
    await waitFor(() => expect((enabledSeedSwitch as HTMLButtonElement).disabled).toBe(false));
    fireEvent.click(enabledSeedSwitch);
    await waitFor(() => expect(settings.seeding).toBe(true));
    const range = await screen.findByLabelText('Upload limit');
    fireEvent.change(range, { target: { value: '5' } });

    await waitFor(() => {
      expect(settings.sharedMode).toBe(true);
      expect(settings.seeding).toBe(true);
      expect(settings.uploadCapPct).toBe(5);
    });
    expect(fetchMock).toHaveBeenCalled();
    const approvalCalls = tauriInvoke.mock.calls.filter(([cmd]) => cmd === 'approve_governor_envelope');
    expect(approvalCalls.length).toBe(2);
    expect((approvalCalls[0][1] as { envelope: ApiGovernorEnvelope }).envelope.sharedMode).toBe(true);
    expect((approvalCalls[1][1] as { envelope: ApiGovernorEnvelope }).envelope.resources.network.enabled).toBe(true);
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
    expect(await screen.findByText(/Native approval cancelled/)).toBeTruthy();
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
    expect(await screen.findByText(/Native confirmation is required/)).toBeTruthy();
    expect(settings.sharedMode).toBe(false);
    expect(envelope.sharedMode).toBe(false);
    expect(tauriInvoke).not.toHaveBeenCalled();
    const settingsPuts = fetchMock.mock.calls.filter(
      ([input, init]) => String(input).endsWith('/api/settings') && (init as RequestInit | undefined)?.method === 'PUT',
    );
    expect(settingsPuts.length).toBe(0);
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
    expect(await screen.findByText(/OS sandbox is partially available/)).toBeTruthy();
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
    expect((offSeedSwitch as HTMLButtonElement).disabled).toBe(true);
  });

  it('keeps local chat in memory only and clears it from memory', async () => {
    models[0].downloaded = true;
    const original = fetchMock.getMockImplementation() as (input: RequestInfo | URL, init?: RequestInit) => Promise<Response>;
    const chatBodies: string[] = [];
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
    expect(storageDump()).toBe('local:qm.preview.onboarded=1\ncookie:');
    expect(storageDump()).not.toContain('QM-APP-CANARY');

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
    expect(storageDump()).toBe('local:qm.preview.onboarded=1\ncookie:');
  });

});
