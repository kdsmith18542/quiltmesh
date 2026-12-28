import { getFit, getStorageWarning, trustDisclosure, type FitDevice } from '../data/catalog';
import type { DownloadJob, Model } from '../types';
import type { ApiCapacity } from '../lib/daemon';
import { etaSeconds, formatBytes, formatEta, formatSpeed } from '../lib/format';
import { capacityForModel, describeAvailability } from '../lib/sharedModels';
import { Icon } from './Icons';

interface ModelDetailProps {
  model: Model;
  downloaded: boolean;
  job?: DownloadJob;
  /** Name of a downloaded draft model that can answer while this model downloads. */
  draftReadyName?: string;
  onBack: () => void;
  onGetAndRun: (model: Model) => void;
  onOpenChat: (modelId: string) => void;
  onOpenEmbed: (modelId: string) => void;
  onOpenDownloads: () => void;
  sharedMode?: boolean;
  device?: FitDevice | null;
  capacity?: ApiCapacity | null;
  /** Whether this person asked to hear when the model is ready in Shared mode. */
  watched?: boolean;
  onWatch?: (on: boolean) => void;
}

export function ModelDetail({ model, downloaded, job, draftReadyName, onBack, onGetAndRun, onOpenChat, onOpenEmbed, onOpenDownloads, sharedMode = false, device = null, capacity = null, watched = false, onWatch }: ModelDetailProps) {
  const fit = getFit(model, device);
  const storageWarning = getStorageWarning(model, device);
  const isEmbedding = model.class === 'embedding';
  const cap = sharedMode && model.sharedReady && !isEmbedding
    ? capacityForModel(model.id, capacity)
    : undefined;
  const availability = cap ? describeAvailability(cap) : null;
  const sharedChatAvailable = sharedMode && model.sharedReady && !isEmbedding &&
    (!cap || (cap.needed === 0 && cap.covered >= cap.layers));
  const activeJob = job && (job.status === 'downloading' || job.status === 'paused' || job.status === 'queued') ? job : undefined;
  const remainingBytes = model.sizeBytes * (1 - (activeJob?.progress ?? 0) / 100);
  const eta = activeJob
    ? formatEta(etaSeconds(remainingBytes, activeJob.status === 'paused' ? 0 : activeJob.speedMbps))
    : '—';

  return (
    <div className="page">
      <button type="button" className="back-link" onClick={onBack}>
        <Icon name="arrow-left" size={16} /> All models
      </button>

      <header className="detail-head">
        <div className="detail-title">
          <div className={`model-avatar model-avatar-lg avatar-${model.id.length % 4}`} aria-hidden="true">
            {model.family.slice(0, 2).toUpperCase()}
          </div>
          <div>
            <div className="title-badges">
              <span className="pill pill-quiet"><Icon name="shield" size={13} /> {model.trust}</span>
              <span className={`fit-pill tone-${fit.tone}`}>{fit.label}</span>
              {isEmbedding && <span className="badge-class"><Icon name="grid" size={12} /> Embedding</span>}
              {availability?.ready && (
                <span className="pill pill-verified"><Icon name="heart" size={13} /> {availability.label}</span>
              )}
            </div>
            <h1>{model.name}</h1>
            <p className="detail-subtitle">{model.family} · {model.variant} · {model.license}</p>
          </div>
        </div>
        <div className="detail-action">
          {downloaded ? (
            isEmbedding ? (
              <button type="button" className="btn btn-primary btn-lg" onClick={() => onOpenEmbed(model.id)}>
                Open embeddings <Icon name="arrow-right" size={17} />
              </button>
            ) : (
              <button type="button" className="btn btn-primary btn-lg" onClick={() => onOpenChat(model.id)}>
                Open chat <Icon name="arrow-right" size={17} />
              </button>
            )
          ) : sharedChatAvailable ? (
            <button type="button" className="btn btn-primary btn-lg" onClick={() => onOpenChat(model.id)}>
              Chat using Shared mode <Icon name="arrow-right" size={17} />
            </button>
          ) : activeJob && draftReadyName && !isEmbedding ? (
            <button type="button" className="btn btn-primary btn-lg" onClick={() => onOpenChat(model.id)}>
              Start chatting with {draftReadyName} <Icon name="arrow-right" size={17} />
            </button>
          ) : activeJob ? (
            <button type="button" className="btn btn-secondary btn-lg" onClick={onOpenDownloads}>
              {activeJob.status === 'paused' ? 'Paused' : 'Downloading'} · {Math.round(activeJob.progress)}%
            </button>
          ) : job?.status === 'error' ? (
            <button type="button" className="btn btn-primary btn-lg" onClick={() => onGetAndRun(model)}>
              Try again <Icon name="arrow-right" size={17} />
            </button>
          ) : (
            <button type="button" className="btn btn-primary btn-lg" onClick={() => onGetAndRun(model)}>
              Get &amp; run <Icon name="arrow-right" size={17} />
            </button>
          )}
          {isEmbedding && !downloaded && sharedMode && model.sharedReady && (
            <button type="button" className="btn btn-secondary btn-lg" onClick={() => onOpenEmbed(model.id)}>
              Use in Shared mode
            </button>
          )}
        </div>
      </header>

      <p className="detail-description">{model.description}</p>

      {availability && !availability.ready && (
        <section className="fit-callout tone-warn">
          <Icon name="info" size={18} />
          <div>
            <strong>{availability.label}</strong>
            <span>Shared mode is not ready for this model yet. You can still download and run it locally.</span>
          </div>
          {onWatch && (
            <button type="button" className="btn btn-secondary btn-sm" aria-pressed={watched} onClick={() => onWatch(!watched)}>
              {watched ? "We'll tell you here" : 'Tell me when ready'}
            </button>
          )}
        </section>
      )}

      {storageWarning && (
        <section className="fit-callout tone-bad" role="alert">
          <Icon name="info" size={18} />
          <div>
            <strong>Not enough free disk space</strong>
            <span>{storageWarning} Free up space before downloading this model.</span>
          </div>
        </section>
      )}

      {sharedMode && !isEmbedding && !model.sharedReady && !downloaded && (
        <section className="fit-callout tone-warn">
          <Icon name="info" size={18} />
          <div>
            <strong>Local download only for now</strong>
            <span>Shared mode chat is not available for this model. You can still download and run it locally.</span>
          </div>
        </section>
      )}

      {job?.status === 'error' && (
        <section className="card progress-card error-card" role="alert">
          <div className="progress-head">
            <div>
              <strong>Download failed</strong>
              <span className="muted-text">{job.error ?? 'The daemon could not finish this download.'}</span>
            </div>
            <button type="button" className="btn btn-secondary btn-sm" onClick={() => onGetAndRun(model)}>
              Try again
            </button>
          </div>
        </section>
      )}

      {activeJob && (
        <section className="card progress-card" aria-label="Download progress">
          <div className="progress-head">
            <div>
              <strong>
                {activeJob.status === 'paused'
                  ? 'Download paused'
                  : activeJob.status === 'queued'
                    ? 'Getting a smaller draft model first so you can start chatting sooner'
                    : 'Downloading safely'}
              </strong>
              <span className="muted-text">
                {formatBytes(model.sizeBytes * (activeJob.progress / 100))} of {formatBytes(model.sizeBytes)}
                {activeJob.status === 'downloading' && ` · ${formatSpeed(activeJob.speedMbps)} · ${eta} left`}
              </span>
            </div>
            <span className="progress-number">{Math.round(activeJob.progress)}%</span>
          </div>
          <div className="progress-track">
            <div className="progress-fill" style={{ width: `${activeJob.progress}%` }} />
          </div>
          <div className="source-split">
            <div className="source-bar" aria-hidden="true">
              <span className="source-peer" style={{ width: `${activeJob.peerShare}%` }} />
              <span className="source-https" style={{ width: `${100 - activeJob.peerShare}%` }} />
            </div>
            <div className="source-legend">
              <span><i className="dot-peer" /> Peers {activeJob.peerShare}%</span>
              <span><i className="dot-https" /> HTTPS fallback {100 - activeJob.peerShare}%</span>
              <button type="button" className="text-link" onClick={onOpenDownloads}>Manage download</button>
            </div>
          </div>
        </section>
      )}

      <div className="detail-grid">
        <section className="card">
          <h2 className="card-title">What you get</h2>
          <dl className="detail-list">
            <div>
              <dt>Download size</dt>
              <dd>{formatBytes(model.sizeBytes)}</dd>
            </div>
            <div>
              <dt>Memory fit</dt>
              <dd>{fit.note} <span className="muted-text">({model.vramGb} GB VRAM target)</span></dd>
            </div>
            <div>
              <dt>Context</dt>
              <dd>{model.context}</dd>
            </div>
            <div>
              <dt>License</dt>
              <dd>{model.license} · redistribution allowed</dd>
            </div>
            <div>
              <dt>Source</dt>
              <dd>{model.source}</dd>
            </div>
          </dl>
          <div className={`fit-callout tone-${fit.tone}`}>
            <Icon name={fit.tone === 'good' ? 'check' : 'info'} size={18} />
            <div>
              <strong>{fit.label.endsWith('this PC') ? fit.label : `${fit.label} on this PC`}</strong>
              <span>{fit.note}. You can lower the context in chat settings if you see memory pressure.</span>
            </div>
          </div>
        </section>

        <section className="card">
          <h2 className="card-title">How “Get &amp; run” works</h2>
          <ol className="steps-list">
            <li>
              <span className="step-num">1</span>
              <div>
                <strong>Download verified pieces</strong>
                <span>Peers and HTTPS work side by side. Every piece is checked before it is written.</span>
              </div>
            </li>
            <li>
              <span className="step-num">2</span>
              <div>
                <strong>Run privately on this PC</strong>
                <span>The model loads locally. Your prompts stay on this device.</span>
              </div>
            </li>
            <li>
              <span className="step-num">3</span>
              <div>
                <strong>Sharing stays off unless you chose it</strong>
                <span>Downloading a model never downloads extra models for other people.</span>
              </div>
            </li>
          </ol>
          <div className="trust-box">
            <Icon name="shield" size={18} />
            <div>
              <strong>{model.trust}</strong>
              <span>{trustDisclosure(model.trust)}</span>
            </div>
          </div>
        </section>
      </div>
    </div>
  );
}
