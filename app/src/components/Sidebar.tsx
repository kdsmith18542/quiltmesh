import type { View } from '../types';
import { Icon, type IconName } from './Icons';
import { SponsorCard } from './SponsorCard';
import { APP_VERSION } from '../lib/version';

interface SidebarProps {
  view: View;
  onNavigate: (view: View) => void;
  activeDownloads: number;
  hasLocalModel: boolean;
  sharingState: 'off' | 'paused' | 'on';
}

interface NavItem {
  key: string;
  label: string;
  icon: IconName;
  active: boolean;
  badge?: number;
  onClick: () => void;
}

export function Sidebar({ view, onNavigate, activeDownloads, hasLocalModel, sharingState }: SidebarProps) {
  const navItems: NavItem[] = [
    {
      key: 'discover',
      label: 'Discover',
      icon: 'compass',
      active: view.name === 'discover' || view.name === 'model',
      onClick: () => onNavigate({ name: 'discover' }),
    },
    {
      key: 'requests',
      label: 'Model requests',
      icon: 'requests',
      active: view.name === 'requests',
      onClick: () => onNavigate({ name: 'requests' }),
    },
    {
      key: 'chat',
      label: 'Chat',
      icon: 'chat',
      active: view.name === 'chat',
      onClick: () => onNavigate(hasLocalModel ? { name: 'chat', modelId: '' } : { name: 'discover' }),
    },
    {
      key: 'memory',
      label: 'Memory',
      icon: 'memory',
      active: view.name === 'memory',
      onClick: () => onNavigate({ name: 'memory' }),
    },
    {
      key: 'downloads',
      label: 'Library & downloads',
      icon: 'download',
      active: view.name === 'downloads',
      badge: activeDownloads > 0 ? activeDownloads : undefined,
      onClick: () => onNavigate({ name: 'downloads' }),
    },
    {
      key: 'share',
      label: 'Share & donate',
      icon: 'heart',
      active: view.name === 'share',
      onClick: () => onNavigate({ name: 'share' }),
    },
  ];

  const sharingLabel = sharingState === 'on' ? 'Shared mode on' : sharingState === 'paused' ? 'Shared mode paused' : 'Local inference';

  return (
    <aside className="sidebar">
      <button type="button" className="brand" onClick={() => onNavigate({ name: 'discover' })} aria-label="Quiltmesh home">
        <span className="brand-mark" aria-hidden="true">
          <span className="brand-tile tile-a" />
          <span className="brand-tile tile-b" />
          <span className="brand-tile tile-c" />
          <span className="brand-tile tile-d" />
        </span>
        <span className="brand-copy">
          <span className="brand-name">Quiltmesh</span>
          <span className="brand-tag">Open models, together.</span>
        </span>
      </button>

      <nav className="nav" aria-label="Main navigation">
        {navItems.map((item) => (
          <button
            key={item.key}
            type="button"
            className={`nav-item${item.active ? ' is-active' : ''}`}
            aria-current={item.active ? 'page' : undefined}
            onClick={item.onClick}
          >
            <Icon name={item.icon} size={18} />
            <span className="nav-label">{item.label}</span>
            {item.badge !== undefined && <span className="nav-badge">{item.badge}</span>}
          </button>
        ))}

        <div className="nav-divider" />

        <button
          type="button"
          className={`nav-item${view.name === 'settings' ? ' is-active' : ''}`}
          aria-current={view.name === 'settings' ? 'page' : undefined}
          onClick={() => onNavigate({ name: 'settings' })}
        >
          <Icon name="settings" size={18} />
          <span className="nav-label">Settings</span>
        </button>
      </nav>

      <div className="sidebar-spacer" />

      <div className="sidebar-status">
        <span className="status-line">
          <span className={`status-dot status-${sharingState}`} />
          {sharingLabel}
        </span>
        <span className="device-line">Local daemon · loopback API</span>
      </div>

      <SponsorCard />

      <div className="sidebar-foot">
        <span>Early test version</span>
        <span>v{APP_VERSION}</span>
      </div>
    </aside>
  );
}

export function ChatNavTarget({ lastModelId }: { lastModelId?: string }): View {
  return lastModelId ? { name: 'chat', modelId: lastModelId } : { name: 'discover' };
}
