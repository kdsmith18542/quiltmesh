import { getFit } from '../data/catalog';
import type { Appearance, DownloadJob, Model } from '../types';
import type { DeviceProfile } from '../lib/daemon';
import { formatBytes } from '../lib/format';
import type { Updates } from '../lib/updates';
import { APP_VERSION } from '../lib/version';
import { Icon } from './Icons';
import { Toggle } from './Toggle';

interface SettingsProps {
  device: DeviceProfile | null;
  appearance: Appearance;
  onAppearanceChange: (appearance: Appearance) => void;
  onReviewConsent: () => void;
  onReload: () => void;
  updates: Updates;
}

export function Settings({ device, appearance, onAppearanceChange, onReviewConsent, onReload, updates }: SettingsProps) {
  const update = updates.state;
  return (
    <div className="page">
      <header className="page-head">
        <div>
          <span className="eyebrow">Settings</span>
          <h1>Quiltmesh settings</h1>
          <p className="page-lead">A small, local-first app. Hardware facts come from the local daemon.</p>
        </div>
      </header>

      <div className="settings-grid">
        <section className="card">
          <h2 className="card-title">Appearance</h2>
          <p className="muted-text small-text">
            Match your system, or choose light or dark. Stored on this device only.
          </p>
          <div className="appearance-row" role="radiogroup" aria-label="Appearance">
            {([['system', 'System'], ['light', 'Light'], ['dark', 'Dark']] as const).map(([value, label]) => (
              <button
                key={value}
                type="button"
                role="radio"
                aria-checked={appearance === value}
                className={`btn ${appearance === value ? 'btn-primary' : 'btn-secondary'}`}
                onClick={() => onAppearanceChange(value)}
              >
                <Icon name={value === 'dark' ? 'moon' : value === 'light' ? 'sun' : 'grid'} size={16} />
                {label}
              </button>
            ))}
          </div>
        </section>

        <section className="card">
          <h2 className="card-title">This PC</h2>
          <dl className="detail-list">
            <div><dt>Platform</dt><dd>{device ? `${device.os} · ${device.arch}` : 'Unavailable'}</dd></div>
            <div><dt>CPU</dt><dd>{device ? `${device.cpuCores} cores` : 'Unavailable'}</dd></div>
            <div><dt>GPU</dt><dd>{device ? device.gpu : 'Unavailable'}</dd></div>
            <div><dt>VRAM</dt><dd>{device ? `${device.vramGb.toFixed(0)} GB` : 'Unavailable'}</dd></div>
            <div><dt>RAM</dt><dd>{device ? `${formatBytes(device.ramTotalBytes)} total · ${formatBytes(device.ramAvailableBytes)} available` : 'Unavailable'}</dd></div>
            <div><dt>State disk free</dt><dd>{device ? formatBytes(device.diskFreeBytes) : 'Unavailable'}</dd></div>
          </dl>
          <p className="fine-print">No GPU context is started for detection; only plain hardware facts are read.</p>
        </section>

        <section className="card">
          <h2 className="card-title">Controls</h2>
          <p className="muted-text small-text">
            Mode and sharing choices are stored by the local daemon. Reload to read the current daemon state.
          </p>
          <div className="settings-actions">
            <button type="button" className="btn btn-secondary" onClick={onReviewConsent}>
              <Icon name="heart" size={16} /> Review welcome &amp; sharing choices
            </button>
            <button type="button" className="btn btn-ghost" onClick={onReload}>
              Reload from daemon
            </button>
          </div>
        </section>

        <section className="card">
          <h2 className="card-title">Updates</h2>
          {updates.supported ? (
            <>
              <Toggle
                checked={updates.choice === true}
                onChange={updates.choose}
                label="Check for new versions"
                description="Asks quiltmesh.com at each start. Nothing installs unless you press Update."
              />
              <div className="settings-actions">
                <button
                  type="button"
                  className="btn btn-secondary"
                  onClick={updates.check}
                  disabled={update.step === 'checking' || update.step === 'installing'}
                >
                  Check now
                </button>
                {update.step === 'available' && (
                  <button type="button" className="btn btn-primary" onClick={updates.install}>
                    Update to {update.version}
                  </button>
                )}
              </div>
              <p className="fine-print" role="status">
                {update.step === 'checking' && 'Checking…'}
                {update.step === 'current' && 'You have the newest version.'}
                {update.step === 'available' && `Version ${update.version} is available.`}
                {update.step === 'installing' && `Installing ${update.version}…`}
                {update.step === 'failed' && update.message}
              </p>
            </>
          ) : (
            <p className="muted-text small-text">
              This install does not update itself. New versions are on the download page at quiltmesh.com.
            </p>
          )}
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
              <p className="muted-text small-text">Early test version · v{APP_VERSION} · AGPL-3.0-or-later</p>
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
