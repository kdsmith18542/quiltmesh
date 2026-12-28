import type { ApiCapacity } from './daemon';
import { capacityForModel, describeAvailability } from './sharedModels';

// The models this person wants to hear about, kept on this PC only.
const KEY = 'quiltmesh.tell-me-when-ready';

export function loadWatched(): string[] {
  try {
    const ids: unknown = JSON.parse(window.localStorage.getItem(KEY) ?? '[]');
    return Array.isArray(ids) ? ids.filter((id): id is string => typeof id === 'string') : [];
  } catch {
    return [];
  }
}

export function saveWatched(ids: string[]): void {
  try {
    if (ids.length === 0) window.localStorage.removeItem(KEY);
    else window.localStorage.setItem(KEY, JSON.stringify(ids));
  } catch {
    // Without storage the choice lasts until the app closes.
  }
}

/** The first watched model that Shared mode can answer with now. */
export function firstReady(
  watched: string[],
  capacity: ApiCapacity | null | undefined,
): string | undefined {
  return watched.find((id) => describeAvailability(capacityForModel(id, capacity)).ready);
}
