import { deviceProfile } from '../data/catalog';
import { Icon } from './Icons';

interface SettingsProps {
  onReviewConsent: () => void;
  onResetPreview: () => void;
}

export function Settings({ onReviewConsent, onResetPreview }: SettingsProps) {
  return (
    <div className="page">
      <header className="page-head">
        <div>
          <span className="eyebrow">Settings</span>
          <h1>Quiltmesh settings</h1>
          <p className="page-lead">A small, local-first app. Preview controls for the Phase 0 UI shell.</p>
        </div>
      </header>

      <div className="settings-grid">
        <section className="card">
          <h2 className="card-title">This PC</h2>
          <dl className="detail-list">
            <div><dt>Device profile</dt><dd>{deviceProfile.name}</dd></div>
            <div><dt>GPU</dt><dd>{deviceProfile.gpu}</dd></div>
            <div><dt>Memory</dt><dd>{deviceProfile.ram}</dd></div>
            <div><dt>OS preview</dt><dd>{deviceProfile.os}</dd></div>
          </dl>
          <p className="fine-print">Hardware detection will be implemented by the daemon in Phase 0/1.</p>
        </section>

        <section className="card">
          <h2 className="card-title">Preview controls</h2>
          <p className="muted-text small-text">
            These buttons only affect this browser prototype. No files are stored on your computer by this preview.
          </p>
          <div className="settings-actions">
            <button type="button" className="btn btn-secondary" onClick={onReviewConsent}>
              <Icon name="heart" size={16} /> Review welcome &amp; sharing choices
            </button>
            <button type="button" className="btn btn-ghost" onClick={onResetPreview}>
              Reset preview data
            </button>
          </div>
        </section>

        <section className="card">
          <h2 className="card-title">About</h2>
          <div className="about-row">
            <div className="brand-mark brand-mark-small" aria-hidden="true">
              <span className="brand-tile tile-a" />
              <span className="brand-tile tile-b" />
              <span className="brand-tile tile-c" />
              <span className="brand-tile tile-d" />
            </div>
            <div>
              <strong>Quiltmesh</strong>
              <p className="muted-text small-text">Phase 0 UI prototype · v0.1.0 · Apache-2.0</p>
            </div>
          </div>
          <p className="fine-print">
            Open models, together. No accounts, no tokens, no paywall on local use.
          </p>
        </section>
      </div>
    </div>
  );
}
