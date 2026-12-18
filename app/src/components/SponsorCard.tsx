import { Icon } from './Icons';

export function SponsorCard() {
  return (
    <aside className="sponsor-card" aria-label="Sponsored">
      <div className="sponsor-label">
        <span>Sponsored</span>
        <span className="sponsor-static">static · no tracking</span>
      </div>
      <p className="sponsor-title">A quiet corner for a supporter.</p>
      <p className="sponsor-body">
        One small sponsor slot helps keep mirrors and relays free for everyone. Never in your chat.
      </p>
      <button type="button" className="sponsor-link" disabled title="Prototype placeholder">
        Sponsor slot <Icon name="arrow-right" size={14} />
      </button>
    </aside>
  );
}
