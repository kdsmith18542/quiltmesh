import { useMemo, useState } from 'react';
import { filterCatalogue, getFit, type CatalogueFilter, hasGraphicsCard } from '../data/catalog';
import type { DownloadJob, Model } from '../types';
import type { ApiCapacity, DeviceProfile } from '../lib/daemon';
import { formatBytes } from '../lib/format';
import { capacityForModel, describeAvailability } from '../lib/sharedModels';
import { Icon } from './Icons';

interface DiscoverProps {
  models: Model[];
  downloadedIds: string[];
  jobs: Record<string, DownloadJob>;
  device: DeviceProfile | null;
  onOpenModel: (modelId: string) => void;
  onOpenChat: (modelId: string) => void;
  onOpenEmbed: (modelId: string) => void;
  sharedMode?: boolean;
  capacity?: ApiCapacity | null;
}

const filters: { id: CatalogueFilter; label: string }[] = [
  { id: 'all', label: 'All models' },
  { id: 'fits', label: 'Fits this PC' },
  { id: 'starter', label: 'Starter lineup' },
  { id: 'small', label: 'Small & fast' },
  { id: 'quality', label: 'Best quality' },
  { id: 'downloaded', label: 'Downloaded' },
];

export function Discover({ models, downloadedIds, jobs, device, onOpenModel, onOpenChat, onOpenEmbed, sharedMode = false, capacity = null }: DiscoverProps) {
  const [query, setQuery] = useState('');
  const [filter, setFilter] = useState<CatalogueFilter>('all');

  const results = useMemo(
    () => filterCatalogue(models, query, filter, downloadedIds, device),
    [models, query, filter, downloadedIds, device],
  );

  return (
    <div className="page">
      <header className="page-head">
        <div>
          <span className="eyebrow">Discover</span>
          <h1>Find a model for your PC.</h1>
          <p className="page-lead">
            Pick a model, click once, and Quiltmesh handles the download. It tells you plainly whether it fits.
          </p>
        </div>
        <div className="device-chip" title="Detected by the local daemon">
          <span className="device-dot" />
          <div>
            <strong>This PC</strong>
            <span>
              {device
                ? `${hasGraphicsCard(device) ? device.gpu : 'No graphics card'}${device.vramGb ? ` · ${Math.round(device.vramGb)} GB VRAM` : ''} · ${formatBytes(device.ramTotalBytes)} RAM`
                : 'Detecting hardware…'}
            </span>
          </div>
        </div>
      </header>

      <div className="search-row">
        <label className="search-box">
          <Icon name="search" size={19} />
          <input
            type="search"
            value={query}
            onChange={(event) => setQuery(event.target.value)}
            placeholder="Search models, sizes or licenses"
            aria-label="Search models"
          />
        </label>
      </div>

      <div className="filter-row" role="group" aria-label="Filter models">
        {filters.map((item) => (
          <button
            key={item.id}
            type="button"
            className={`filter-chip${filter === item.id ? ' is-active' : ''}`}
            aria-pressed={filter === item.id}
            onClick={() => setFilter(item.id)}
          >
            {item.label}
          </button>
        ))}
      </div>

      {results.length === 0 ? (
        <div className="empty-card">
          <div className="empty-icon"><Icon name="search" size={22} /></div>
          <h2>No models match that yet</h2>
          <p>Try a different search, or show all models.</p>
          <button
            type="button"
            className="btn btn-secondary"
            onClick={() => {
              setQuery('');
              setFilter('all');
            }}
          >
            Show all models
          </button>
        </div>
      ) : (
        <div className="model-grid">
          {results.map((model) => {
            const fit = getFit(model, device);
            const downloaded = downloadedIds.includes(model.id);
            const job = jobs[model.id];
            const cap = sharedMode && model.sharedReady && model.class !== 'embedding'
              ? capacityForModel(model.id, capacity)
              : undefined;
            const availability = cap ? describeAvailability(cap) : null;
            const sharedChatAvailable = sharedMode && model.sharedReady && model.class !== 'embedding' &&
              (!cap || (cap.needed === 0 && cap.covered >= cap.layers));
            return (
              <article key={model.id} className="model-card">
                <div className="model-card-top">
                  <div className={`model-avatar avatar-${model.id.length % 4}`} aria-hidden="true">
                    {model.family.slice(0, 2).toUpperCase()}
                  </div>
                  <div className="model-title-block">
                    <h2>{model.name}</h2>
                    <p className="model-variant">{model.family} · {model.variant}</p>
                  </div>
                  {model.class === 'embedding' && <span className="badge-class"><Icon name="grid" size={12} /> Embedding</span>}
                  <span className={`fit-pill tone-${fit.tone}`}>{fit.label}</span>
                </div>

                <p className="model-description">{model.description}</p>

                <div className="tag-row">
                  <span className="pill pill-quiet"><Icon name="shield" size={13} /> {model.trust}</span>
                  {model.tags.map((tag) => (
                    <span key={tag} className="pill pill-quiet">{tag}</span>
                  ))}
                </div>

                <dl className="model-meta">
                  <div>
                    <dt>Download</dt>
                    <dd>{formatBytes(model.sizeBytes)}</dd>
                  </div>
                  <div>
                    <dt>License</dt>
                    <dd>{model.license}</dd>
                  </div>
                  <div>
                    <dt>Context</dt>
                    <dd>{model.context}</dd>
                  </div>
                </dl>

                {availability && (
                  <p className={`shared-availability${availability.ready ? ' is-ready' : ''}`}>
                    <Icon name="heart" size={13} /> {availability.label}
                  </p>
                )}

                <div className="model-card-foot">
                  <span className="fit-note">{fit.note}</span>
                  {downloaded ? (
                    model.class === 'embedding' ? (
                      <button type="button" className="btn btn-primary" onClick={() => onOpenEmbed(model.id)}>
                        Embed text <Icon name="arrow-right" size={16} />
                      </button>
                    ) : (
                      <button type="button" className="btn btn-primary" onClick={() => onOpenChat(model.id)}>
                        Open chat <Icon name="arrow-right" size={16} />
                      </button>
                    )
                  ) : sharedChatAvailable ? (
                    <button type="button" className="btn btn-primary" onClick={() => onOpenChat(model.id)}>
                      Chat using Shared mode <Icon name="arrow-right" size={16} />
                    </button>
                  ) : job && job.status !== 'done' ? (
                    <button type="button" className="btn btn-secondary" onClick={() => onOpenModel(model.id)}>
                      {job.status === 'error'
                        ? 'Download failed'
                        : job.status === 'paused'
                          ? 'Paused'
                          : job.status === 'queued'
                            ? 'Getting draft first'
                            : `Downloading ${Math.round(job.progress)}%`}
                    </button>
                  ) : (
                    <button type="button" className="btn btn-secondary" onClick={() => onOpenModel(model.id)}>
                      View model
                    </button>
                  )}
                </div>
              </article>
            );
          })}
        </div>
      )}
    </div>
  );
}
