import type { FitTone, Model } from '../types';
import { formatBytes } from '../lib/format';

/** Subset of the daemon device profile used for plain-language fit guidance. */
export interface FitDevice {
  vramGb?: number;
  ramTotalBytes?: number;
  ramAvailableBytes?: number;
  diskFreeBytes?: number;
}

export function getFit(model: Model, device?: FitDevice | null): { label: string; note: string; tone: FitTone } {
  const vramGb = device?.vramGb ?? 0;
  const ramGb = device?.ramTotalBytes ? device.ramTotalBytes / 1024 ** 3 : 0;
  if (device && (vramGb > 0 || ramGb > 0)) {
    if (vramGb > 0 && model.vramGb <= vramGb) {
      if (model.vramGb <= vramGb * 0.8) {
        return { label: 'Fits easily', note: `Fits this PC's ${Math.round(vramGb)} GB GPU with room for context`, tone: 'good' };
      }
      return { label: 'Tight fit', note: `Uses most of this PC's ${Math.round(vramGb)} GB VRAM; lower context if needed`, tone: 'warn' };
    }
    if (ramGb > 0 && model.ramGb <= ramGb) {
      if (vramGb >= 2) {
        return {
          label: 'Partly on GPU',
          note: `Part of the model runs on this PC's ${Math.round(vramGb)} GB GPU and the rest on the CPU, so expect slower replies`,
          tone: 'warn',
        };
      }
      return {
        label: 'CPU only',
        note: `Fits in this PC's ${Math.round(ramGb)} GB RAM; no usable GPU was found, so expect CPU speeds`,
        tone: 'warn',
      };
    }
    if (ramGb > 0) {
      const shared = model.sharedReady ? ' or Shared mode' : '';
      return {
        label: 'Too large for this PC',
        note: `Needs about ${model.ramGb} GB RAM${shared}; this PC has ${Math.round(ramGb)} GB`,
        tone: 'bad',
      };
    }
  }
  if (model.vramGb <= 3.5) {
    return { label: 'Fits easily', note: 'Comfortable on this PC', tone: 'good' };
  }
  if (model.vramGb <= 7) {
    return { label: 'Tight fit', note: 'Use a 4K context on 8 GB VRAM', tone: 'warn' };
  }
  return { label: 'Too large for GPU', note: 'Would be slow on CPU', tone: 'bad' };
}

/** Returns a user-facing warning when the model will not fit in free disk space. */
export function getStorageWarning(model: Model, device?: FitDevice | null): string | null {
  if (!device?.diskFreeBytes) return null;
  const workingRoom = Math.max(1_000_000_000, Math.ceil(model.sizeBytes * 0.05));
  if (device.diskFreeBytes >= model.sizeBytes + workingRoom) return null;
  return `Needs ${formatBytes(model.sizeBytes)} plus working room; only ${formatBytes(device.diskFreeBytes)} is free.`;
}

function trustDisclosure(trust: string): string {
  if (trust.startsWith('Signed manifest')) {
    return 'This manifest came from a configured signed catalogue and was verified with hybrid Ed25519 + ML-DSA-65 signatures before use.';
  }
  if (trust.toLowerCase().includes('starter')) {
    return 'Maintainer-approved starter manifest. Built-in manifests are unsigned; configured signed catalogues use hybrid signatures. Transparency-log proofs are pending S7.';
  }
  return 'Source allowlist and tile/file hashes are checked before running. Built-in preview manifests are unsigned; configured signed catalogues use hybrid signatures. Transparency-log proofs are pending S7.';
}

export { trustDisclosure };

export type CatalogueFilter = 'all' | 'fits' | 'small' | 'quality' | 'starter' | 'downloaded';

export function filterCatalogue(
  models: Model[],
  query: string,
  filter: CatalogueFilter,
  downloadedIds: string[],
  device?: FitDevice | null,
): Model[] {
  const q = query.trim().toLowerCase();
  return models.filter((model) => {
    if (q) {
      const haystack = `${model.name} ${model.family} ${model.variant} ${model.description} ${model.tags.join(' ')} ${model.license}`.toLowerCase();
      if (!haystack.includes(q)) return false;
    }
    switch (filter) {
      case 'fits':
        return getFit(model, device).tone !== 'bad';
      case 'small':
        return model.sizeBytes <= 2_500_000_000;
      case 'quality':
        return model.tags.includes('Best quality') || model.tags.includes('Balanced');
      case 'starter':
        return model.tags.some((tag) => tag.toLowerCase() === 'starter');
      case 'downloaded':
        return downloadedIds.includes(model.id);
      case 'all':
      default:
        return true;
    }
  });
}
