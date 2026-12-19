// @vitest-environment jsdom
import { cleanup, fireEvent, render, screen, waitFor } from '@testing-library/react';
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest';
import App from './App';
import type { ApiDonationSettings, ApiIdleState, ApiModel, ApiPowerState } from './lib/daemon';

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

let settings: ApiDonationSettings;
let models: ApiModel[];
let idleState: ApiIdleState;
let powerState: ApiPowerState;
let fetchMock: ReturnType<typeof vi.fn>;

beforeEach(() => {
  window.localStorage.clear();
  settings = { ...baseSettings };
  models = sampleModels.map((model) => ({ ...model }));
  idleState = { known: true, seconds: 600, source: 'os', idle: true };
  powerState = { known: true, onBattery: false, source: 'os' };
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
      });
    }
    if (url.endsWith('/api/catalog')) return jsonResponse(models);
    if (url.endsWith('/api/settings')) {
      if (init?.method === 'PUT') {
        const next = JSON.parse(String(init.body)) as ApiDonationSettings;
        if (!next.sharedMode) {
          next.seeding = false;
          next.storageCache = false;
          next.cpu = false;
          next.gpu = false;
          next.paused = false;
        }
        if (next.uploadCapPct > settings.uploadCapPct) {
          return jsonResponse({ error: 'caps can only be lowered through this API' }, 403);
        }
        settings = next;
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
});
