import type { FitTone, Model } from '../types';

export function getFit(model: Model): { label: string; note: string; tone: FitTone } {
  if (model.vramGb <= 3.5) {
    return { label: 'Fits easily', note: 'Comfortable on this PC', tone: 'good' };
  }
  if (model.vramGb <= 7) {
    return { label: 'Tight fit', note: 'Use a 4K context on 8 GB VRAM', tone: 'warn' };
  }
  return { label: 'Too large for GPU', note: 'Would be slow on CPU', tone: 'bad' };
}

export type CatalogueFilter = 'all' | 'fits' | 'small' | 'quality' | 'downloaded';

export function filterCatalogue(
  models: Model[],
  query: string,
  filter: CatalogueFilter,
  downloadedIds: string[],
): Model[] {
  const q = query.trim().toLowerCase();
  return models.filter((model) => {
    if (q) {
      const haystack = `${model.name} ${model.family} ${model.variant} ${model.description} ${model.tags.join(' ')} ${model.license}`.toLowerCase();
      if (!haystack.includes(q)) return false;
    }
    switch (filter) {
      case 'fits':
        return model.vramGb <= 7;
      case 'small':
        return model.sizeBytes <= 2_500_000_000;
      case 'quality':
        return model.tags.includes('Best quality') || model.tags.includes('Balanced');
      case 'downloaded':
        return downloadedIds.includes(model.id);
      case 'all':
      default:
        return true;
    }
  });
}
