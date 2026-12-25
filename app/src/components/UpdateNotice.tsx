import type { Updates } from '../lib/updates';
import { Icon } from './Icons';

/** The first-run question about checking, and the offer of a newer version. */
export function UpdateNotice({ updates }: { updates: Updates }) {
  const { supported, choice, state } = updates;
  if (!supported) return null;

  if (choice === null) {
    return (
      <div className="update-notice" role="region" aria-label="Updates">
        <div>
          <strong>Check for new versions?</strong>
          <p>Quiltmesh can ask quiltmesh.com at each start. Nothing installs unless you say so.</p>
        </div>
        <div className="update-actions">
          <button type="button" className="btn btn-primary btn-sm" onClick={() => updates.choose(true)}>
            Yes, check
          </button>
          <button type="button" className="btn btn-ghost btn-sm" onClick={() => updates.choose(false)}>
            No
          </button>
        </div>
      </div>
    );
  }

  if (state.step === 'installing') {
    return (
      <div className="update-notice" role="status">
        <div>
          <strong>Installing version {state.version}…</strong>
          <p>Quiltmesh restarts when it is ready. Keep it open.</p>
        </div>
      </div>
    );
  }

  if (state.step === 'failed' && state.install) {
    return (
      <div className="update-notice" role="alert">
        <div>
          <strong>The update was not installed</strong>
          <p>{state.message}</p>
        </div>
        <div className="update-actions">
          <button type="button" className="btn btn-ghost btn-sm" onClick={updates.dismiss}>
            Close
          </button>
        </div>
      </div>
    );
  }

  if (state.step !== 'available' || state.dismissed) return null;
  return (
    <div className="update-notice" role="region" aria-label="Updates">
      <div>
        <strong>Version {state.version} is available</strong>
        <p>Updating downloads it and restarts Quiltmesh. A running chat or download is interrupted.</p>
      </div>
      <div className="update-actions">
        <button type="button" className="btn btn-primary btn-sm" onClick={updates.install}>
          <Icon name="download" size={14} /> Update
        </button>
        <button type="button" className="btn btn-ghost btn-sm" onClick={updates.dismiss}>
          Later
        </button>
      </div>
    </div>
  );
}
