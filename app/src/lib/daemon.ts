import { anonymousBucket } from './anonymous';

export type DaemonConfig = { url: string; token: string };

export interface DeviceProfile {
  os: string;
  arch: string;
  cpuCores: number;
  ramTotalBytes: number;
  ramAvailableBytes: number;
  diskFreeBytes: number;
  gpu: string;
  vramGb: number;
}

export interface ApiJob {
  modelId: string;
  status: 'downloading' | 'paused' | 'done' | 'error';
  progress: number;
  bytesDone: number;
  totalBytes: number;
  speedMbps: number;
  peerShare: number;
  error?: string;
}

export interface ApiModel {
  id: string;
  name: string;
  family: string;
  variant: string;
  description: string;
  sizeBytes: number;
  vramGb: number;
  ramGb: number;
  context: string;
  license: string;
  source: string;
  trust: string;
  tags: string[];
  downloaded: boolean;
  job?: ApiJob;
}

export interface ApiIdleState {
  known: boolean;
  seconds: number;
  source: 'report' | 'os' | 'assumed' | 'unknown';
  idle: boolean;
}

export interface ApiPowerState {
  known: boolean;
  onBattery: boolean;
  source: 'report' | 'os' | 'unknown';
}

export interface ApiSandboxLayer {
  name: string;
  status: 'enforced' | 'degraded' | 'unavailable' | string;
  reason?: string;
}

export interface ApiSandboxReport {
  platform: string;
  mode: 'enforced' | 'degraded' | 'unavailable' | string;
  layers: ApiSandboxLayer[];
  landlockAbi?: number;
  cpuLimitPct?: number;
  memoryLimitMiB?: number;
  tasksMax?: number;
  gpu?: boolean;
  supervised?: boolean;
}

export interface ApiStatus {
  version: string;
  mode?: 'local' | 'shared';
  device: DeviceProfile;
  sharing: ApiDonationSettings;
  activeDownloads: number;
  downloaded: number;
  uploadMonth: string;
  uploadBytes: number;
  uploadCapBytes: number;
  idle?: ApiIdleState | null;
  power?: ApiPowerState | null;
  sandbox?: ApiSandboxReport | null;
}

export interface ApiDonationSettings {
  sharedMode: boolean;
  seeding: boolean;
  storageCache: boolean;
  cpu: boolean;
  gpu: boolean;
  uploadCapPct: number;
  diskCapGb: number;
  idleOnly: boolean;
  paused: boolean;
}

export interface ApiGovernorDutyResource {
  enabled: boolean;
  dutyPct: number;
  windowMs: number;
  burstMs: number;
}

export interface ApiGovernorEnvelope {
  v: number;
  sharedMode: boolean;
  resources: {
    cpu: ApiGovernorDutyResource;
    gpu: ApiGovernorDutyResource & { vramBytes: number };
    ram: { enabled: boolean; maxBytes: number };
    disk: { enabled: boolean; maxBytes: number; maxFreePct: number };
    network: {
      enabled: boolean;
      upPct: number;
      downPct: number;
      upKbpsOverride: number | null;
      downKbpsOverride: number | null;
    };
    uploadBytesMonth: number;
  };
  guards: {
    idleOnly: boolean;
    idleThresholdSec: number;
    pauseOnBattery: boolean;
    pauseOnMetered: boolean;
    foregroundEvict: boolean;
  };
  leaseMs: number;
}

export interface ApiChatMessage {
  role: 'system' | 'user' | 'assistant';
  content: string;
}

export type ApiRequestStatus =
  | 'open'
  | 'duplicate'
  | 'under_review'
  | 'accepted'
  | 'declined'
  | 'blocked'
  | 'tombstoned'
  | 'withdrawn';

export interface ApiRequestUpstream {
  host: string;
  repo?: string;
  commit?: string;
  file?: string;
  url?: string;
}

export interface ApiRequestLicense {
  spdx: string;
  evidenceUrl?: string;
}

export interface ApiRequestManifest {
  manifest: string;
  variants?: string[];
}

export interface ApiModelRequest {
  id: string;
  modelName: string;
  upstream: ApiRequestUpstream;
  license: ApiRequestLicense;
  wantedVariants: string[];
  notes: string;
  status: ApiRequestStatus;
  statusNote: string;
  duplicateOf?: string;
  manifests?: ApiRequestManifest[];
  createdAt: string;
  updatedAt: string;
  votes: number;
}

export interface ApiRequestList {
  requests: ApiModelRequest[];
  nextCursor?: string;
}

export interface NewModelRequestInput {
  modelName: string;
  upstream: ApiRequestUpstream;
  license: ApiRequestLicense;
  wantedVariants: string[];
  notes: string;
}

export interface ApiRequestQuery {
  status?: ApiRequestStatus;
  q?: string;
  sort?: 'votes' | 'recent';
  limit?: number;
  cursor?: string;
}

export class DaemonError extends Error {
  status: number;
  constructor(message: string, status = 0) {
    super(message);
    this.name = 'DaemonError';
    this.status = status;
  }
}

let configCache: Promise<DaemonConfig> | null = null;

export function isTauriRuntime(): boolean {
  return typeof window !== 'undefined' && '__TAURI_INTERNALS__' in window;
}

function isTauri(): boolean {
  return isTauriRuntime();
}

async function getConfig(): Promise<DaemonConfig> {
  if (!configCache) {
    configCache = (async () => {
      if (!isTauri()) {
        // Vite dev middleware proxies /api and injects the daemon token.
        return { url: '', token: '' };
      }
      const { invoke } = await import('@tauri-apps/api/core');
      return await invoke<DaemonConfig>('daemon_config');
    })();
  }
  return configCache;
}

export function resetDaemonConfigCache(): void {
  configCache = null;
}

async function apiFetch(path: string, init: RequestInit = {}): Promise<Response> {
  const cfg = await getConfig();
  const headers = new Headers(init.headers);
  if (cfg.token) headers.set('Authorization', `Bearer ${cfg.token}`);
  if (init.body && !headers.has('Content-Type')) headers.set('Content-Type', 'application/json');
  let res: Response;
  try {
    res = await fetch(`${cfg.url}${path}`, { ...init, headers });
  } catch (err) {
    throw new DaemonError(err instanceof Error ? `Cannot reach Quiltmesh daemon: ${err.message}` : 'Cannot reach Quiltmesh daemon');
  }
  if (!res.ok) {
    let message = `Request failed (${res.status})`;
    try {
      const body = (await res.json()) as { error?: string };
      if (body.error) message = body.error;
    } catch {
      // keep status text
    }
    throw new DaemonError(message, res.status);
  }
  return res;
}

async function getJson<T>(path: string): Promise<T> {
  const res = await apiFetch(path);
  return (await res.json()) as T;
}

export const daemonApi = {
  status: () => getJson<ApiStatus>('/api/status'),
  catalog: () => getJson<ApiModel[]>('/api/catalog'),
  settings: () => getJson<ApiDonationSettings>('/api/settings'),
  governor: () => getJson<ApiGovernorEnvelope>('/api/governor'),
  updateSettings: async (settings: ApiDonationSettings): Promise<ApiDonationSettings> => {
    const res = await apiFetch('/api/settings', { method: 'PUT', body: JSON.stringify(settings) });
    return (await res.json()) as ApiDonationSettings;
  },
  startDownload: async (id: string): Promise<ApiJob> => {
    const res = await apiFetch(`/api/models/${encodeURIComponent(id)}/download`, { method: 'POST' });
    return (await res.json()) as ApiJob;
  },
  pauseDownload: async (id: string): Promise<ApiJob> => {
    const res = await apiFetch(`/api/models/${encodeURIComponent(id)}/pause`, { method: 'POST' });
    return (await res.json()) as ApiJob;
  },
  cancelDownload: async (id: string): Promise<void> => {
    await apiFetch(`/api/models/${encodeURIComponent(id)}/cancel`, { method: 'POST' });
  },
  removeModel: async (id: string): Promise<void> => {
    await apiFetch(`/api/models/${encodeURIComponent(id)}`, { method: 'DELETE' });
  },
  chat: async (
    id: string,
    messages: ApiChatMessage[],
    onDelta: (delta: string) => void,
    signal?: AbortSignal,
  ): Promise<void> => {
    const res = await apiFetch(`/api/models/${encodeURIComponent(id)}/chat`, {
      method: 'POST',
      body: JSON.stringify({ messages }),
      signal,
    });
    if (!res.body) throw new DaemonError('streaming response unavailable');
    const reader = res.body.getReader();
    const decoder = new TextDecoder();
    let buffer = '';
    for (;;) {
      const { value, done } = await reader.read();
      if (done) break;
      buffer += decoder.decode(value, { stream: true });
      const events = buffer.split('\n\n');
      buffer = events.pop() ?? '';
      for (const event of events) {
        for (const line of event.split('\n')) {
          if (!line.startsWith('data:')) continue;
          const payload = line.slice(5).trim();
          if (!payload) continue;
          if (payload === '[DONE]') return;
          let parsed: { delta?: string; error?: string };
          try {
            parsed = JSON.parse(payload) as { delta?: string; error?: string };
          } catch {
            continue;
          }
          if (parsed.error) throw new DaemonError(parsed.error);
          if (parsed.delta) onDelta(parsed.delta);
        }
      }
    }
  },
  requests: async (params: ApiRequestQuery = {}, signal?: AbortSignal): Promise<ApiRequestList> => {
    const qs = new URLSearchParams();
    if (params.status) qs.set('status', params.status);
    if (params.q) qs.set('q', params.q);
    if (params.sort) qs.set('sort', params.sort);
    if (params.limit) qs.set('limit', String(params.limit));
    if (params.cursor) qs.set('cursor', params.cursor);
    const query = qs.toString();
    const res = await apiFetch(`/api/requests${query ? `?${query}` : ''}`, { signal });
    return (await res.json()) as ApiRequestList;
  },
  createRequest: async (input: NewModelRequestInput): Promise<{ request: ApiModelRequest; merged: boolean }> => {
    const res = await apiFetch('/api/requests', {
      method: 'POST',
      body: JSON.stringify({ bucket: anonymousBucket(), ...input }),
    });
    return { request: (await res.json()) as ApiModelRequest, merged: res.status === 200 };
  },
  voteRequest: async (id: string): Promise<{ id: string; votes: number }> => {
    const res = await apiFetch(`/api/requests/${encodeURIComponent(id)}/vote`, {
      method: 'POST',
      body: JSON.stringify({ bucket: anonymousBucket() }),
    });
    return (await res.json()) as { id: string; votes: number };
  },
  reportRequest: async (id: string, report: { reason: string; note?: string }): Promise<void> => {
    await apiFetch(`/api/requests/${encodeURIComponent(id)}/report`, {
      method: 'POST',
      body: JSON.stringify({ bucket: anonymousBucket(), ...report }),
    });
  },
};
