import type { FitTone, Model } from '../types';

export const deviceProfile = {
  name: 'This PC',
  gpu: 'GTX 1080 · 8 GB VRAM',
  ram: '16 GB RAM',
  cpu: '12 CPU cores',
  os: 'Windows 11',
};

/**
 * Sample catalogue for the UX prototype ONLY. Real model data must come from
 * signed manifests (SPEC §4) before any download/run action is enabled.
 */
export const catalogue: Model[] = [
  {
    id: 'qwen3-8b-q4km',
    name: 'Qwen3 8B',
    family: 'Qwen3',
    variant: 'Q4_K_M · 5.03 GB',
    description:
      'Strong general assistant for writing, reasoning and everyday questions. A tight but usable fit on an 8 GB GPU at a 4K context.',
    sizeBytes: 5_027_783_488,
    vramGb: 6.5,
    ramGb: 8,
    context: '32K max · 4K on this PC',
    license: 'Apache-2.0',
    source: 'Qwen official GGUF · pinned commit',
    trust: 'Project index verified',
    tags: ['Best quality', 'General'],
  },
  {
    id: 'qwen3-4b-q4km',
    name: 'Qwen3 4B',
    family: 'Qwen3',
    variant: 'Q4_K_M · ~2.5 GB',
    description:
      'A balanced everyday model: faster and lighter than 8B, with enough capability for summaries, drafts and simple coding help.',
    sizeBytes: 2_500_000_000,
    vramGb: 3.2,
    ramGb: 4,
    context: '32K max · 8K on this PC',
    license: 'Apache-2.0',
    source: 'Qwen official GGUF · pinned commit',
    trust: 'Project index verified',
    tags: ['Balanced', 'Fits this PC'],
  },
  {
    id: 'qwen3-0.6b-q8',
    name: 'Qwen3 0.6B',
    family: 'Qwen3',
    variant: 'Q8_0 · 640 MB',
    description:
      'Tiny and quick. Good for trying the app, quick drafting, or running on CPU when the GPU is busy.',
    sizeBytes: 639_446_688,
    vramGb: 1,
    ramGb: 2,
    context: '32K max · full on this PC',
    license: 'Apache-2.0',
    source: 'Qwen official GGUF · pinned commit',
    trust: 'Project index verified',
    tags: ['Small & fast', 'Fits this PC'],
  },
  {
    id: 'mistral-7b-instruct-q4km',
    name: 'Mistral 7B Instruct',
    family: 'Mistral',
    variant: 'Q4_K_M · 4.37 GB',
    description:
      'A well-known 7B instruction-tuned model with a permissive license. Good all-round writing and question answering.',
    sizeBytes: 4_370_000_000,
    vramGb: 5.6,
    ramGb: 8,
    context: '32K max · 4K on this PC',
    license: 'Apache-2.0',
    source: 'Official GGUF mirror · pinned commit',
    trust: 'Project index verified',
    tags: ['General', 'Tight fit'],
  },
];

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
