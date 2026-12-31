import { getFit, type FitDevice } from '../data/catalog';
import type { Model } from '../types';
import type { ApiCapacity, ApiCapacityModel } from './daemon';

// chainplan enables shared models in a fixed fill order, which the
// tracker's capacity list follows.
const PLANNED_MODEL_IDS = ['qwen3-8b-q4km', 'qwen4-35b-a3b-q4km', 'glm-4.7-flash-q4km', 'muse-glimmer-1.5-30b-q4k', 'qwen3.5-9b-q4km', 'kimi-linear-48b-a3b-q4km', 'inkling-2-mini-iq4nl'];

export interface AvailabilityView {
  ready: boolean;
  label: string;
}

/** Words the tracker's capacity for one model on Discover and model pages. */
export function describeAvailability(m: ApiCapacityModel | undefined): AvailabilityView {
  if (!m) return { ready: false, label: 'Shared mode unavailable' };
  const needed = Number.isFinite(m.needed) ? Math.max(0, Math.trunc(m.needed)) : 0;
  const incomplete = m.layers > 0 && m.covered < m.layers;
  const missing = Math.max(needed, incomplete ? 1 : 0);
  if (missing > 0) {
    return { ready: false, label: `Needs ${missing} more donor${missing === 1 ? '' : 's'}` };
  }
  if (!m.free) {
    return { ready: false, label: 'Shared mode is busy right now' };
  }
  return { ready: true, label: 'Ready in Shared mode · may be slow' };
}

/** The tracker's capacity entry for a planned-chain catalogue model. */
export function capacityForModel(
  modelId: string,
  capacity: ApiCapacity | null | undefined,
): ApiCapacityModel | undefined {
  const index = PLANNED_MODEL_IDS.indexOf(modelId);
  if (index < 0 || !capacity) return undefined;
  return capacity.models?.[index];
}

export function describeWaiting(position: number): string {
  return `Busy, you're number ${position} in line`;
}

export function describeSharedError(
  code: string | undefined,
  needed?: number,
  fallback?: string,
): string {
  switch (code) {
    case 'full':
      return 'Shared mode is full right now, try again soon';
    case 'no_route': {
      const count = needed && needed > 0 ? Math.trunc(needed) : 1;
      return `Needs ${count} more donor${count === 1 ? '' : 's'}`;
    }
    case 'partial':
      return 'The reply stopped before it finished.';
    case 'failed':
      return fallback || 'The Shared mode request failed.';
    default:
      return fallback || 'The Shared mode request failed.';
  }
}

/** The daemon's Shared embeddings errors in plain words. */
export function describeSharedEmbedError(message: string): string {
  if (message.includes('no eligible shared route')) return 'Nobody is sharing this model right now.';
  if (message.includes('max_seq_len') || message.includes('input too long')) {
    return 'This text is too long for the model. Shorten it and try again.';
  }
  if (message.includes('busy')) return 'The donor is busy right now. Try again in a moment.';
  if (message.includes('timed out')) return 'The donor took too long to answer. Try again.';
  if (message.includes('Shared mode is not enabled')) return 'Shared mode is off.';
  return `The Shared mode request failed (${message}).`;
}

/** The largest chat catalogue model that fits this PC for Local mode. */
export function largestLocalFit(
  models: Model[],
  device?: FitDevice | null,
): Model | null {
  const fits = models.filter(
    (model) => model.class !== 'embedding' && getFit(model, device).tone !== 'bad',
  );
  if (fits.length === 0) return null;
  return fits.reduce((best, next) => (next.sizeBytes > best.sizeBytes ? next : best));
}
