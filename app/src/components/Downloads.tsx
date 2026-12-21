import { getFit, type FitDevice } from '../data/catalog';
import type { DownloadJob, Model } from '../types';
import { etaSeconds, formatBytes, formatEta, formatSpeed } from '../lib/format';
import { Icon } from './Icons';

interface DownloadsProps {
  models: Model[];
  jobs: Record<string, DownloadJob>;
  downloadedIds: string[];
  onOpenChat: (modelId: string) => void;
  onOpenModel: (modelId: string) => void;
  onPause: (modelId: string) => void;
  onResume: (modelId: string) => void;
  onCancel: (modelId: string) => void;
  onRemove: (modelId: string) => void;
  onBrowse: () => void;
  device?: FitDevice | null;
}

export function Downloads({
  models,
  jobs,
  downloadedIds,
  onOpenChat,
  onOpenModel,
  onPause,
  onResume,
  onCancel,
  onRemove,
  onBrowse,
  device = null,
}: DownloadsProps) {
  const activeJobs = Object.values(jobs).filter((job) => job.status !== 'done');
  const localModels = downloadedIds
    .map((id) => models.find((model) => model.id === id))
    .filter((model): model is Model => Boolean(model));

  return (
    <div className="page">
      <header className="page-head">
        <div>
          <span className="eyebrow">Library &amp; downloads</span>
          <h1>Everything on this PC.</h1>
          <p className="page-lead">
            Downloads are written into one verified file per model. Nothing is stored for other people unless you opted in.
          </p>
        </div>
        <button type="button" className="btn btn-secondary" onClick={onBrowse}>
          <Icon name="compass" size={16} /> Find more models
        </button>
      </header>

      <section className="section-block">
        <div className="section-title-row">
          <h2>In progress</h2>
          <span className="count-pill">{activeJobs.length}</span>
        </div>
        {activeJobs.length === 0 ? (
          <div className="empty-card compact">
            <div className="empty-icon"><Icon name="download" size={20} /></div>
            <h3>No downloads right now</h3>
            <p>Pick a model from Discover and it will show up here while it downloads.</p>
          </div>
        ) : (
          <div className="stack">
            {activeJobs.map((job) => {
              const model = models.find((item) => item.id === job.modelId);
              if (!model) return null;
              const remaining = model.sizeBytes * (1 - job.progress / 100);
              const failed = job.status === 'error';
              const eta = job.status === 'paused' || failed ? '—' : formatEta(etaSeconds(remaining, job.speedMbps));
              return (
                <article key={job.modelId} className="card download-card">
                  <div className="download-card-head">
                    <div className="download-title">
                      <div className={`model-avatar avatar-${model.id.length % 4}`} aria-hidden="true">
                        {model.family.slice(0, 2).toUpperCase()}
                      </div>
                      <div>
                        <h3>{model.name}</h3>
                        <span className="muted-text">{model.variant} · {formatBytes(model.sizeBytes)}</span>
                      </div>
                    </div>
                    <div className="download-actions">
                      {failed ? (
                        <button type="button" className="btn btn-secondary btn-sm" onClick={() => onResume(job.modelId)}>
                          <Icon name="play" size={15} /> Retry
                        </button>
                      ) : job.status === 'downloading' ? (
                        <button type="button" className="btn btn-secondary btn-sm" onClick={() => onPause(job.modelId)}>
                          <Icon name="pause" size={15} /> Pause
                        </button>
                      ) : (
                        <button type="button" className="btn btn-secondary btn-sm" onClick={() => onResume(job.modelId)}>
                          <Icon name="play" size={15} /> Resume
                        </button>
                      )}
                      <button type="button" className="icon-btn" aria-label={`Cancel ${model.name} download`} onClick={() => onCancel(job.modelId)}>
                        <Icon name="x" size={17} />
                      </button>
                    </div>
                  </div>

                  <div className="progress-head">
                    <div>
                      <strong>{failed ? 'Download failed' : job.status === 'paused' ? 'Paused' : 'Downloading safely'}</strong>
                      <span className="muted-text">
                        {failed
                          ? job.error ?? 'The daemon could not finish this download.'
                          : `${formatBytes(model.sizeBytes * (job.progress / 100))} of ${formatBytes(model.sizeBytes)}${job.status === 'downloading' ? ` · ${formatSpeed(job.speedMbps)} · ${eta} left` : ''}`}
                      </span>
                    </div>
                    <span className="progress-number">{Math.round(job.progress)}%</span>
                  </div>
                  <div className="progress-track">
                    <div className="progress-fill" style={{ width: `${job.progress}%` }} />
                  </div>
                  <div className="source-split">
                    <div className="source-bar" aria-hidden="true">
                      <span className="source-peer" style={{ width: `${job.peerShare}%` }} />
                      <span className="source-https" style={{ width: `${100 - job.peerShare}%` }} />
                    </div>
                    <div className="source-legend">
                      <span><i className="dot-peer" /> Peers {job.peerShare}%</span>
                      <span><i className="dot-https" /> HTTPS {100 - job.peerShare}%</span>
                      <button type="button" className="text-link" onClick={() => onOpenModel(model.id)}>Details</button>
                    </div>
                  </div>
                </article>
              );
            })}
          </div>
        )}
      </section>

      <section className="section-block">
        <div className="section-title-row">
          <h2>On this PC</h2>
          <span className="count-pill">{localModels.length}</span>
        </div>
        {localModels.length === 0 ? (
          <div className="empty-card compact">
            <div className="empty-icon"><Icon name="drive" size={20} /></div>
            <h3>No local models yet</h3>
            <p>Models you download will live here. You can delete them at any time.</p>
            <button type="button" className="btn btn-primary" onClick={onBrowse}>Browse models</button>
          </div>
        ) : (
          <div className="stack">
            {localModels.map((model) => {
              const fit = getFit(model, device);
              return (
                <article key={model.id} className="card local-card">
                  <div className="download-title">
                    <div className={`model-avatar avatar-${model.id.length % 4}`} aria-hidden="true">
                      {model.family.slice(0, 2).toUpperCase()}
                    </div>
                    <div>
                      <h3>{model.name}</h3>
                      <span className="muted-text">
                        {formatBytes(model.sizeBytes)} · {model.license} · <span className={`inline-tone tone-${fit.tone}`}>{fit.label}</span>
                      </span>
                    </div>
                  </div>
                  <div className="download-actions">
                    <button type="button" className="btn btn-primary" onClick={() => onOpenChat(model.id)}>
                      Chat <Icon name="arrow-right" size={16} />
                    </button>
                    <button type="button" className="icon-btn" aria-label={`Remove ${model.name} from this PC`} onClick={() => onRemove(model.id)}>
                      <Icon name="trash" size={17} />
                    </button>
                  </div>
                </article>
              );
            })}
          </div>
        )}
      </section>
    </div>
  );
}
