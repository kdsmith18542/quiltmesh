import { useState } from 'react';
import type { Model } from '../types';
import type { ApiEmbeddingsResult } from '../lib/daemon';
import { daemonApi } from '../lib/daemon';
import { Icon } from './Icons';

interface EmbedViewProps {
  model: Model;
  sharedMode: boolean;
  onBack: () => void;
}

/**
 * Local embeddings for a class=embedding model. The vector is returned only
 * to this view and never written to storage, logs or receipts (08).
 */
export function EmbedView({ model, sharedMode, onBack }: EmbedViewProps) {
  const [input, setInput] = useState('');
  const [truncate, setTruncate] = useState(false);
  const [busy, setBusy] = useState(false);
  const [error, setError] = useState<string | null>(null);
  const [result, setResult] = useState<ApiEmbeddingsResult | null>(null);

  const runEmbed = async () => {
    const text = input.trim();
    if (!text || busy) return;
    setBusy(true);
    setError(null);
    setResult(null);
    try {
      const res = await daemonApi.embed(model.id, { input: [text], truncate });
      setResult(res);
    } catch (err) {
      setError(err instanceof Error ? err.message : 'Embedding failed');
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
          <p className="muted-text small-text">
            Runs on this device. Vectors are shown here only — never logged, stored or sent anywhere
            {sharedMode ? ' (Shared embeddings would let the donor read the input; this view is Local)' : ''}.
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
            <label className="muted-text small-text">
              <input type="checkbox" checked={truncate} onChange={(e) => setTruncate(e.target.checked)} />{' '}
              Truncate over-long input
            </label>
          </div>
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
            <p className="fine-print">
              Metadata only in activity records (model, token count, dim) — never the vector itself.
            </p>
          </section>
        )}
      </div>
    </div>
  );
}
