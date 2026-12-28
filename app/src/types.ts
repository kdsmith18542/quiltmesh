export type View =
  | { name: 'discover' }
  | { name: 'model'; id: string }
  | { name: 'chat'; modelId: string }
  | { name: 'embed'; modelId: string }
  | { name: 'requests' }
  | { name: 'downloads' }
  | { name: 'share' }
  | { name: 'memory' }
  | { name: 'settings' };

export type FitTone = 'good' | 'warn' | 'bad';

export interface Model {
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
  sharedReady?: boolean;
  /** "chat" (default) or "embedding" (signed manifest class). */
  class?: string;
  pooling?: string;
  outputDim?: number;
  maxSeqLen?: number;
  normalize?: boolean;
}

export type Appearance = 'system' | 'light' | 'dark';

export type DownloadStatus = 'queued' | 'downloading' | 'paused' | 'done' | 'error';

export interface DownloadJob {
  modelId: string;
  progress: number;
  status: DownloadStatus;
  speedMbps: number;
  peerShare: number;
  bytesDone?: number;
  totalBytes?: number;
  error?: string;
}

export interface ChatMessage {
  id: string;
  role: 'user' | 'assistant';
  content: string;
  /** Local chats: the saved memories that went with this message. */
  memories?: string[];
  streaming?: boolean;
  /** Local chats: the oldest messages did not fit the model and were left out. */
  shortened?: boolean;
  /** Set when a smaller draft model answered instead of the chosen model. */
  answeredByDraft?: string;
  /** Shared mode: this reply's place in the waiting line. */
  waitingPosition?: number;
  /** The model is reasoning, or was when the reply ended. */
  thinking?: boolean;
  /** Shared mode: waiting for the donor chain to load. */
  connecting?: boolean;
  /** Shared mode: the reply used project servers. */
  projectServers?: boolean;
  /** Shared mode: plain-language failure shown with the reply. */
  error?: string;
  errorCode?: string;
  needed?: number;
  partial?: boolean;
  retryable?: boolean;
}

export interface DonationSettings {
  sharedMode: boolean;
  seeding: boolean;
  storageCache: boolean;
  cpu: boolean;
  gpu: boolean;
  sharePct: number;
  uploadCapPct: number;
  downCapPct: number;
  /** Monthly upload limit; absent from older daemons. */
  uploadCapBytes?: number;
  diskCapGb: number;
  idleOnly: boolean;
  paused: boolean;
}
