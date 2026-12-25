import { useState } from 'react';
import type { Model } from '../types';
import type { ApiEmbeddingsResult } from '../lib/daemon';
import { daemonApi } from '../lib/daemon';
import { detectSensitiveContent, sensitiveCategoryLabel } from '../lib/sensitive';
import { describeSharedEmbedError } from '../lib/sharedModels';
import { trustLabelText } from './ChatView';
import { Icon } from './Icons';

interface EmbedViewProps {
  model: Model;
  downloaded: boolean;
  sharedMode: boolean;
  onBack: () => void;
}

/**
 * Embeddings for a class=embedding model, on this device or, when the user
 * picks it, by a Shared mode donor. The vector is returned only to this view
 * and never written to storage, logs or receipts (08).
 */
export function EmbedView({ model, downloaded, sharedMode, onBack }: EmbedViewProps) {
  const [input, setInput] = useState('');
  const [truncate, setTruncate] = useState(false);
  const [busy, setBusy] = useState(false);
  const [error, setError] = useState<string | null>(null);
  const [result, setResult] = useState<ApiEmbeddingsResult | null>(null);
  const [wantShared, setWantShared] = useState(false);
  const canShare = sharedMode && Boolean(model.sharedReady);
  // Text leaves this PC only by choice; without a download Shared is the only way.
  const shared = canShare && (wantShared || !downloaded);
  const sensitive = shared ? detectSensitiveContent(input) : [];

  const runEmbed = async () => {
    const text = input.trim();
    if (!text || busy) return;
    setBusy(true);
    setError(null);
    setResult(null);
    try {
      const res = shared
        ? await daemonApi.sharedEmbed(model.id, [text])
        : await daemonApi.embed(model.id, { input: [text], truncate });
      setResult(res);
    } catch (err) {
      const message = err instanceof Error ? err.message : 'Embedding failed';
      setError(shared ? describeSharedEmbedError(message) : message);
    } finally {
      setBusy(false);
    }
  };

  const clear = () => {
    setInput('');
    setResult(null);
    setError(null);
  };

  const vector = result?.vectors?.[0] ?? [];
  const preview = vector.slice(0, 16);

  return (
    <div className="page">
      <header className="page-head">
        <div>
          <span className="eyebrow">Embeddings</span>
          <h1>{model.name}</h1>
          <p className="page-lead">
            {model.pooling} pooling · {model.outputDim ?? '—'} dimensions
            {model.normalize ? ' · L2-normalized' : ''}
            {model.maxSeqLen ? ` · ${model.maxSeqLen} tokens max` : ''}
          </p>
        </div>
        <div className="detail-action">
          <button type="button" className="btn btn-ghost" onClick={onBack}>
            <Icon name="arrow-left" size={16} /> Back
          </button>
        </div>
      </header>

      <div className="embed-box">
        <section className="card">
          <h2 className="card-title">Text to embed</h2>
          {canShare && (
            <div className="appearance-row" role="radiogroup" aria-label="Where to run">
              {([[false, 'This device'], [true, 'Shared mode']] as const).map(([value, label]) => (
                <button
                  key={label}
                  type="button"
                  role="radio"
                  aria-checked={shared === value}
                  className={`btn ${shared === value ? 'btn-primary' : 'btn-secondary'}`}
                  disabled={busy || (!value && !downloaded)}
                  onClick={() => {
                    setWantShared(value);
                    setError(null);
                    setResult(null);
                  }}
                >
                  {label}
                </button>
              ))}
            </div>
          )}
          <p className="muted-text small-text">
            {shared
              ? 'Sent over an encrypted relay to a donor, who can read the text and its vector. Nothing is hidden or replaced first. The vector is shown here only and not stored.'
              : 'Runs on this device. Vectors are shown here only — never logged, stored or sent anywhere.'}
            {canShare && !downloaded ? ' Download the model to run it on this device.' : ''}
          </p>
          <textarea
            className="chat-input"
            value={input}
            onChange={(e) => setInput(e.target.value)}
            placeholder="Paste the text you want to embed…"
            rows={4}
            aria-label="Text to embed"
          />
          <div className="settings-actions">
            <button
              type="button"
              className="btn btn-primary"
              onClick={() => void runEmbed()}
              disabled={busy || !input.trim()}
            >
              <Icon name="zap" size={16} /> {busy ? 'Embedding…' : 'Embed'}
            </button>
            <button type="button" className="btn btn-secondary" onClick={clear} disabled={busy || (!input && !result)}>
              Clear
            </button>
            {!shared && (
              <label className="muted-text small-text">
                <input type="checkbox" checked={truncate} onChange={(e) => setTruncate(e.target.checked)} />{' '}
                Truncate over-long input
              </label>
            )}
          </div>
          {sensitive.length > 0 && (
            <div className="chat-sensitive-warning" role="status">
              <Icon name="shield" size={14} />
              <span>
                This text looks like it may contain {sensitiveCategoryLabel(sensitive)}. The donor can read it
                {downloaded ? '; choose This device to keep it on this PC' : ''}.
              </span>
            </div>
          )}
          {error && (
            <p className="fine-print" role="alert" style={{ color: 'var(--red)' }}>
              {error}
            </p>
          )}
        </section>

        {result && (
          <section className="card">
            <h2 className="card-title">Vector</h2>
            <p className="muted-text small-text">
              {result.dim} dimensions · {result.pooling} pooling
              {vector.length > preview.length ? ` · showing first ${preview.length}` : ''}
            </p>
            <div className="embed-output">
              [{preview.map((x) => (Number.isFinite(x) ? x.toFixed(6) : String(x))).join(', ')}
              {vector.length > preview.length ? ', …' : ''}]
            </div>
            {shared && <p className="muted-text small-text">{trustLabelText(result.labels, true)}</p>}
            <p className="fine-print">
              Metadata only in activity records (model, token count, dim) — never the vector itself.
            </p>
          </section>
        )}
      </div>
    </div>
  );
}
