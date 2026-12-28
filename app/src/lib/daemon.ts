import { anonymousBucket } from './anonymous';

export type DaemonConfig = { url: string; token: string };

export interface DeviceProfile {
  os: string;
  arch: string;
  cpuCores: number;
  ramTotalBytes: number;
  ramAvailableBytes: number;
  diskFreeBytes: number;
  diskTotalBytes?: number;
  gpu: string;
  vramGb: number;
}

export interface ApiJob {
  modelId: string;
  /** 'queued': waiting for its draft model to finish downloading first. */
  status: 'queued' | 'downloading' | 'paused' | 'done' | 'error';
  progress: number;
  bytesDone: number;
  totalBytes: number;
  speedMbps: number;
  peerShare: number;
  error?: string;
}

export interface ApiDraft {
  modelId: string;
  name: string;
  ready: boolean;
  job?: ApiJob;
}

/** Which model actually answered a local chat (the daemon decides, never the UI). */
export interface ApiAnsweredBy {
  modelId: string;
  name: string;
  draft: boolean;
  forModelId: string;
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
  sharedReady?: boolean;
  job?: ApiJob;
  /** "chat" (default) or "embedding" — never offer chat on an embedding model. */
  class?: string;
  /** Set while a draft-first download is pending: chat answers on this smaller draft. */
  draft?: ApiDraft;
  pooling?: string;
  outputDim?: number;
  maxSeqLen?: number;
  normalize?: boolean;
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

export interface ApiDutySnapshot {
  dutyPct: number;
  window: number;
  burst: number;
  windowBudget: number;
  hardWindowLimit: number;
  tokens: number;
  available: number;
  debt: number;
  windowSpent: number;
  lastOvershoot: number;
  totalOvershoot: number;
  refillRate: number;
}

export interface ApiResourceSnapshot {
  sampledAt?: string;
  available: boolean;
  source?: string;
  reason?: string;
  gpuBusy?: number;
  gpuDutyOvershoot?: number;
  gpuUtilPct?: number;
  vramUsedBytes?: number;
  vramTrackedBytes?: number;
  vramTotalBytes?: number;
  vramLimitBytes?: number;
  vramOvershootBytes?: number;
  processesAttributed?: boolean;
  approximate?: boolean;
  uncertainty?: number;
  counterResets?: number;
  trackedProcesses?: number;
  killCount?: number;
  killFailures?: number;
  lastKillReason?: string;
  lastKillAt?: string;
  lastKillBytes?: number;
}

export interface ApiGovernorSnapshot {
  envelope: ApiGovernorEnvelope;
  cpu: ApiDutySnapshot;
  gpu: ApiDutySnapshot;
  activeLeases: number;
  resources?: ApiResourceSnapshot | null;
}

export interface ApiActivityEvent {
  time: string;
  kind: string;
  outcome: string;
  reason?: string;
  manifest?: string;
  lease?: string;
  bytes?: number;
  durationMs?: number;
  tokens?: number;
  tiles?: number;
  steps?: number;
}

export interface ApiActivityList {
  events: ApiActivityEvent[];
}

export interface ApiTrustVerification {
  manifest: string;
  operatorRole: boolean;
  spotCheck: string;
}

export interface ApiTrustLabels {
  operatorProvenance: string;
  contentReadability: string;
  verification: ApiTrustVerification;
}

export interface ApiCacheStats {
  cacheBytes: number;
  entries: number;
  maxBytes: number;
  maxFreePct: number;
  diskTotalBytes: number;
  diskFreeBytes: number;
}

export interface ApiReciprocitySummary {
  peerCount: number;
  totalBalance: number;
}

export interface ApiReciprocityPeer {
  node_id: string;
  verified_units: number;
  served_us_units: number;
  served_by_us_units: number;
  balance: number;
  daily_credited: number;
  last_receipts: string[];
  updated_at: string;
}

export interface ApiReciprocityList {
  peers: ApiReciprocityPeer[];
  peerCount: number;
  totalBalance: number;
}

export interface ApiPortableRedemptionSummary {
  receiptCount: number;
  unitsByKind: Record<string, number>;
  weighted: number;
  credited: number;
  capReached: boolean;
  requesterLimited?: boolean;
}

export interface ApiPortableStatus {
  receiptCount: number;
  maxReceipts: number;
  receiptIds: string[];
  unitsByKind: Record<string, number>;
  totalSignedBytes: number;
  persistent: boolean;
  issuerConfigured: boolean;
  lastRedemption?: ApiPortableRedemptionSummary;
}

export interface ApiPortableRedeemOutcome {
  redeemedCount: number;
  remaining: number;
  result: {
    receiptIds: string[];
    receiptCount: number;
    unitsByKind: Record<string, number>;
    weighted: number;
    credited: number;
    capReached: boolean;
    requesterLimited?: boolean;
  };
}

export type ApiHelpState =
  | 'off'
  | 'waiting'
  | 'fetching'
  | 'helping'
  | 'paused'
  | 'too_small'
  | 'no_disk'
  | 'unsupported'
  | 'unseen'
  | (string & {});

export interface ApiHelpStatus {
  state: ApiHelpState;
  model?: string;
  layerStart?: number;
  layerEnd?: number;
  bytes?: number;
  fetchedBytes?: number;
  reason?: string;
  seenAt?: string;
}

export interface ApiCapacityModel {
  manifest: string;
  layers: number;
  covered: number;
  free: boolean;
  waiting: number;
  needed: number;
}

export interface ApiCapacityDonors {
  helping: number;
  busy: number;
  fetching: number;
  waiting: number;
}

export interface ApiCapacity {
  models: ApiCapacityModel[];
  donors: ApiCapacityDonors;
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
  downloadBytes?: number;
  linkSpeed?: ApiLinkSpeed | null;
  idle?: ApiIdleState | null;
  power?: ApiPowerState | null;
  sandbox?: ApiSandboxReport | null;
  governor?: ApiGovernorSnapshot | null;
  activity?: ApiActivityEvent[];
  cache?: ApiCacheStats | null;
  labels?: ApiTrustLabels | null;
  reciprocity?: ApiReciprocitySummary | null;
  portable?: ApiPortableStatus | null;
  seedStatus?: ApiSeedStatus | null;
  help?: ApiHelpStatus | null;
}

/** The connection that the internet limits are a percentage of. */
export interface ApiLinkSpeed {
  /** Mbit/s; assumed values until measuredAt is set. */
  upMbit: number;
  downMbit: number;
  measuredAt?: string;
  measuring: boolean;
  failed: boolean;
}

/** What the daemon is really seeding (not just the settings). */
export interface ApiSeedStatus {
  state: 'off' | 'waiting' | 'starting' | 'seeding';
  reason?: string;
  seeding: number;
  starting: number;
  trackers: number;
  lastAnnounce?: string;
  announceOk: boolean;
  announceError?: string;
  lastError?: string;
  /** Who the announced addresses let in; absent from older daemons. */
  reach?: 'public' | 'home' | 'blocked';
}

export interface ApiDonationSettings {
  sharedMode: boolean;
  seeding: boolean;
  storageCache: boolean;
  cpu: boolean;
  gpu: boolean;
  /** Donation slider (06 #60): share 0-100 of CPU/GPU time, RAM and VRAM. */
  sharePct: number;
  uploadCapPct: number;
  downCapPct: number;
  /** Monthly upload limit; absent from older daemons. */
  uploadCapBytes?: number;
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
  /** Network stays on outside Shared mode, for the user's own downloads. */
  shareDownloads?: boolean;
  operator?: boolean;
  /** Volunteer share 0-100 (06 #60); absent in older envelopes means 0. */
  sharePct?: number;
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

export interface ApiSharedChatResult {
  reply: string;
  manifest: string;
  requestId: string;
  leaseId: string;
  donorId: string;
  receiptId: string;
  receipt?: unknown;
  labels?: ApiTrustLabels;
}

export interface ApiSharedChatStreamResult extends Partial<ApiSharedChatResult> {
  projectServers: boolean;
}

export interface SharedChatHandlers {
  onLabels?: (labels: ApiTrustLabels) => void;
  onWaiting?: (position: number) => void;
  onConnecting?: () => void;
  onThinking?: () => void;
  onDelta?: (delta: string) => void;
}

function isTrustLabels(value: unknown): value is ApiTrustLabels {
  if (!value || typeof value !== 'object') return false;
  const labels = value as Partial<ApiTrustLabels>;
  return Boolean(
    labels.verification &&
      typeof labels.operatorProvenance === 'string' &&
      typeof labels.contentReadability === 'string' &&
      typeof labels.verification.manifest === 'string' &&
      typeof labels.verification.operatorRole === 'boolean' &&
      typeof labels.verification.spotCheck === 'string',
  );
}

export interface ApiEmbeddingsResult {
  model: string;
  dim: number;
  pooling: string;
  vectors: number[][];
  truncate?: boolean;
  /** Who computed a Shared mode result; absent for Local. */
  labels?: ApiTrustLabels;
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

export class SharedChatError extends DaemonError {
  code: string;
  needed?: number;

  constructor(message: string, code = 'failed', needed?: number) {
    super(message);
    this.name = 'SharedChatError';
    this.code = code;
    this.needed = needed;
  }
}

let configCache: Promise<DaemonConfig> | null = null;

export function isTauriRuntime(): boolean {
  return typeof window !== 'undefined' && '__TAURI_INTERNALS__' in window;
}

function isTauri(): boolean {
  return isTauriRuntime();
}

function getConfig(): Promise<DaemonConfig> {
  if (!configCache) {
    const pending = (async () => {
      if (!isTauri()) {
        // Vite dev middleware proxies /api and injects the daemon token.
        return { url: '', token: '' };
      }
      const { invoke } = await import('@tauri-apps/api/core');
      return await invoke<DaemonConfig>('daemon_config');
    })();
    configCache = pending;
    pending.catch(() => forgetConfig(pending));
  }
  return configCache;
}

/** Ask for the daemon's address again next time, unless that already happened. */
function forgetConfig(used: Promise<DaemonConfig> | null): void {
  if (configCache === used) configCache = null;
}

export function resetDaemonConfigCache(): void {
  configCache = null;
}

async function apiFetch(path: string, init: RequestInit = {}): Promise<Response> {
  const used = getConfig();
  const cfg = await used;
  const headers = new Headers(init.headers);
  if (cfg.token) headers.set('Authorization', `Bearer ${cfg.token}`);
  if (init.body && !headers.has('Content-Type')) headers.set('Content-Type', 'application/json');
  let res: Response;
  try {
    res = await fetch(`${cfg.url}${path}`, { ...init, headers });
  } catch (err) {
    // A restarted daemon has a new address and token.
    if (!init.signal?.aborted) forgetConfig(used);
    throw new DaemonError(err instanceof Error ? `Cannot reach Quiltmesh daemon: ${err.message}` : 'Cannot reach Quiltmesh daemon');
  }
  if (!res.ok) {
    if (res.status === 401) forgetConfig(used);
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

/**
 * For requests that are harmless to send twice: with no answer, or a token from
 * before a restart, ask once more with the daemon's current address.
 */
async function apiFetchRepeatable(path: string, init: RequestInit = {}): Promise<Response> {
  try {
    return await apiFetch(path, init);
  } catch (err) {
    if (init.signal?.aborted) throw err;
    if (!(err instanceof DaemonError) || (err.status !== 0 && err.status !== 401)) throw err;
    return apiFetch(path, init);
  }
}

async function getJson<T>(path: string): Promise<T> {
  return (await (await apiFetchRepeatable(path)).json()) as T;
}

export interface ApiMemory {
  id: string;
  text: string;
  /** Edited outside the app past the length chats use. */
  tooLong?: boolean;
}

export interface ApiMemories {
  enabled: boolean;
  folder: string;
  memories: ApiMemory[];
}

export const daemonApi = {
  status: () => getJson<ApiStatus>('/api/status'),
  activity: (limit = 50) => getJson<ApiActivityList>(`/api/activity?limit=${limit}`),
  reciprocity: (limit = 50) => getJson<ApiReciprocityList>(`/api/reciprocity?limit=${limit}`),
  redeemPortable: async (): Promise<ApiPortableRedeemOutcome> => {
    const res = await apiFetch('/api/reciprocity/portable/redeem', { method: 'POST' });
    return (await res.json()) as ApiPortableRedeemOutcome;
  },
  catalog: () => getJson<ApiModel[]>('/api/catalog'),
  settings: () => getJson<ApiDonationSettings>('/api/settings'),
  governor: () => getJson<ApiGovernorEnvelope>('/api/governor'),
  updateSettings: async (settings: ApiDonationSettings): Promise<ApiDonationSettings> => {
    const res = await apiFetch('/api/settings', { method: 'PUT', body: JSON.stringify(settings) });
    return (await res.json()) as ApiDonationSettings;
  },
  measureLink: async (): Promise<ApiLinkSpeed> => {
    const res = await apiFetch('/api/link-speed', { method: 'POST' });
    return (await res.json()) as ApiLinkSpeed;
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
  memories: () => getJson<ApiMemories>('/api/memories'),
  setMemoryEnabled: async (enabled: boolean): Promise<void> => {
    await apiFetch('/api/memories', { method: 'PUT', body: JSON.stringify({ enabled }) });
  },
  addMemory: async (text: string): Promise<ApiMemory> => {
    const res = await apiFetch('/api/memories', { method: 'POST', body: JSON.stringify({ text }) });
    return (await res.json()) as ApiMemory;
  },
  updateMemory: async (id: string, text: string): Promise<ApiMemory> => {
    const res = await apiFetch(`/api/memories/${encodeURIComponent(id)}`, { method: 'PUT', body: JSON.stringify({ text }) });
    return (await res.json()) as ApiMemory;
  },
  deleteMemory: async (id: string): Promise<void> => {
    await apiFetch(`/api/memories/${encodeURIComponent(id)}`, { method: 'DELETE' });
  },
  /** Memories to send with a Local chat message, without those in skip. */
  pickMemories: async (message: string, skip: string[], signal?: AbortSignal): Promise<ApiMemory[]> => {
    const res = await apiFetchRepeatable('/api/memories/pick', { method: 'POST', body: JSON.stringify({ message, skip }), signal });
    return ((await res.json()) as { memories: ApiMemory[] }).memories;
  },
  removeModel: async (id: string): Promise<void> => {
    await apiFetch(`/api/models/${encodeURIComponent(id)}`, { method: 'DELETE' });
  },
  chat: async (
    id: string,
    messages: ApiChatMessage[],
    onDelta: (delta: string) => void,
    signal?: AbortSignal,
    onLabels?: (labels: ApiTrustLabels) => void,
    onAnsweredBy?: (answeredBy: ApiAnsweredBy) => void,
    onThinking?: () => void,
    onShortened?: () => void,
  ): Promise<void> => {
    // A Local reply changes nothing on the daemon, so it can be asked for again.
    const res = await apiFetchRepeatable(`/api/models/${encodeURIComponent(id)}/chat`, {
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
          let parsed: { delta?: string; thinking?: boolean; shortened?: boolean; error?: string; labels?: ApiTrustLabels; answeredBy?: ApiAnsweredBy };
          try {
            parsed = JSON.parse(payload) as typeof parsed;
          } catch {
            continue;
          }
          if (parsed.error) throw new DaemonError(parsed.error);
          if (
            parsed.answeredBy &&
            typeof parsed.answeredBy.modelId === 'string' &&
            typeof parsed.answeredBy.draft === 'boolean'
          ) {
            onAnsweredBy?.(parsed.answeredBy);
            continue;
          }
          if (
            parsed.labels &&
            typeof parsed.labels.operatorProvenance === 'string' &&
            typeof parsed.labels.contentReadability === 'string' &&
            parsed.labels.verification &&
            typeof parsed.labels.verification.manifest === 'string' &&
            typeof parsed.labels.verification.operatorRole === 'boolean' &&
            typeof parsed.labels.verification.spotCheck === 'string'
          ) {
            onLabels?.(parsed.labels);
            continue;
          }
          if (parsed.shortened) {
            onShortened?.();
            continue;
          }
          if (parsed.thinking) {
            onThinking?.();
            continue;
          }
          if (parsed.delta) onDelta(parsed.delta);
        }
      }
    }
  },
  sharedChat: async (
    id: string,
    messages: ApiChatMessage[],
    signal?: AbortSignal,
    handlers: SharedChatHandlers = {},
    chat?: string,
  ): Promise<ApiSharedChatStreamResult> => {
    const res = await apiFetch(`/api/models/${encodeURIComponent(id)}/shared-chat`, {
      method: 'POST',
      body: JSON.stringify({ messages, stream: true, chat }),
      signal,
    });
    const contentType = res.headers?.get?.('content-type') ?? '';
    const isSse =
      contentType.includes('text/event-stream') ||
      (!contentType && Boolean(res.body && typeof res.body.getReader === 'function'));
    if (!isSse) {
      const body = (await res.json()) as ApiSharedChatResult & { projectServers?: boolean };
      return { ...body, projectServers: Boolean(body.projectServers) };
    }
    if (!res.body) throw new DaemonError('streaming response unavailable');
    const reader = res.body.getReader();
    const decoder = new TextDecoder();
    const outcome: ApiSharedChatStreamResult = { projectServers: false };
    let buffer = '';
    const handleEvent = (event: string): boolean => {
      for (const line of event.split(/\r?\n/)) {
        if (!line.startsWith('data:')) continue;
        const payload = line.slice(5).trim();
        if (!payload) continue;
        if (payload === '[DONE]') return true;
        let parsed: {
          labels?: unknown;
          waiting?: { position?: unknown };
          connecting?: unknown;
          thinking?: unknown;
          delta?: unknown;
          done?: unknown;
          projectServers?: unknown;
          error?: unknown;
          code?: unknown;
          needed?: unknown;
        };
        try {
          parsed = JSON.parse(payload) as typeof parsed;
        } catch {
          continue;
        }
        if (isTrustLabels(parsed.labels)) {
          outcome.labels = parsed.labels;
          handlers.onLabels?.(parsed.labels);
          continue;
        }
        if (parsed.waiting && typeof parsed.waiting.position === 'number') {
          handlers.onWaiting?.(parsed.waiting.position);
          continue;
        }
        if (parsed.connecting === true) {
          handlers.onConnecting?.();
          continue;
        }
        if (typeof parsed.thinking === 'string') {
          handlers.onThinking?.();
          continue;
        }
        if (typeof parsed.delta === 'string') {
          if (parsed.delta) handlers.onDelta?.(parsed.delta);
          continue;
        }
        if (parsed.done === true) {
          outcome.projectServers = Boolean(parsed.projectServers);
          return true;
        }
        if (typeof parsed.error === 'string') {
          throw new SharedChatError(
            parsed.error,
            typeof parsed.code === 'string' ? parsed.code : 'failed',
            typeof parsed.needed === 'number' ? parsed.needed : undefined,
          );
        }
      }
      return false;
    };
    for (;;) {
      const { value, done } = await reader.read();
      if (done) break;
      buffer += decoder.decode(value, { stream: true });
      const events = buffer.split(/\r?\n\r?\n/);
      buffer = events.pop() ?? '';
      for (const event of events) {
        if (handleEvent(event)) {
          await reader.cancel?.();
          return outcome;
        }
      }
    }
    if (buffer.trim()) handleEvent(buffer);
    return outcome;
  },
  sharedCapacity: () => getJson<ApiCapacity>('/api/shared/capacity'),
  embed: async (
    id: string,
    body: { input: string[]; truncate?: boolean },
    signal?: AbortSignal,
  ): Promise<ApiEmbeddingsResult> => {
    const res = await apiFetch(`/api/models/${encodeURIComponent(id)}/embeddings`, {
      method: 'POST',
      body: JSON.stringify(body),
      signal,
    });
    return (await res.json()) as ApiEmbeddingsResult;
  },
  sharedEmbed: async (id: string, input: string[], signal?: AbortSignal): Promise<ApiEmbeddingsResult> => {
    const res = await apiFetch(`/api/models/${encodeURIComponent(id)}/shared-embeddings`, {
      method: 'POST',
      body: JSON.stringify({ input }),
      signal,
    });
    return (await res.json()) as ApiEmbeddingsResult;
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
  reportSharedAnswer: async (modelId: string, report: { reason: string; note?: string }): Promise<void> => {
    await apiFetch('/api/shared/reports', {
      method: 'POST',
      body: JSON.stringify({ bucket: anonymousBucket(), model: modelId, ...report }),
    });
  },
};
