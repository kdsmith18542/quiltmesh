import type { ApiSeedStatus } from './daemon';

const reasonText: Record<string, string> = {
  shared_mode_off: 'Shared mode is off.',
  seeding_off: '"Share models I downloaded" is off.',
  paused: 'Sharing is paused.',
  no_transfer_helper: 'The transfer helper is not running. Reinstalling the app usually fixes this.',
  no_governor: 'The resource governor is not running, so nothing is shared.',
  upload_cap_zero: 'The upload limit is 0%.',
  upload_cap_reached: 'This month\'s upload cap is reached.',
  no_lease: 'Waiting for the resource governor to allow sharing.',
  lease_required: 'Waiting for the resource governor to allow sharing.',
  lease_expired: 'Waiting for the resource governor to allow sharing.',
  lease_unknown: 'Waiting for the resource governor to allow sharing.',
  governor_unavailable: 'The resource governor is not responding.',
  guards_stale: 'Waiting for a fresh idle and power reading.',
  idle_not_met: 'Waiting until this PC has been idle for 5 minutes.',
  idle_unknown: 'Idle time can\'t be read while "idle only" is on.',
  on_battery: 'Paused while this PC runs on battery.',
  power_unknown: 'The power source can\'t be read.',
  metered: 'Paused on a metered connection.',
  metered_unknown: "Paused: the connection's metering can't be read.",
  foreground: 'Paused while you are using this PC.',
  resource_disabled: 'Network sharing is turned off.',
  no_complete_models: 'No downloaded model to share yet. Only finished downloads are shared.',
  license_not_shareable: 'Your downloaded models\' licences don\'t allow sharing them.',
  seed_failed: 'Preparing a model for sharing failed.',
};

function plural(n: number, word: string): string {
  return `${n} ${word}${n === 1 ? '' : 's'}`;
}

function ago(iso: string | undefined, now: Date): string {
  if (!iso) return '';
  const at = Date.parse(iso);
  if (Number.isNaN(at)) return '';
  const mins = Math.max(0, Math.round((now.getTime() - at) / 60000));
  if (mins < 1) return 'just now';
  if (mins < 60) return `${plural(mins, 'minute')} ago`;
  return `${plural(Math.round(mins / 60), 'hour')} ago`;
}

export interface SeedStatusView {
  tone: 'on' | 'waiting' | 'off' | 'error';
  headline: string;
  detail?: string;
}

/** Words the daemon's real seeding state for the Share & donate screen. */
export function describeSeedStatus(status: ApiSeedStatus | null | undefined, now = new Date()): SeedStatusView | null {
  if (!status) return null;
  const reason = status.reason ? reasonText[status.reason] ?? `Waiting (${status.reason}).` : undefined;
  const announce = (() => {
    if (status.trackers === 0) return 'No tracker is configured, so other people can\'t find this PC.';
    if (!status.lastAnnounce) return 'Not announced to the tracker yet.';
    if (!status.announceOk) return `Couldn't reach the tracker (${ago(status.lastAnnounce, now)}).`;
    return `Listed on the tracker ${ago(status.lastAnnounce, now)}.`;
  })();
  switch (status.state) {
    case 'seeding':
      if (status.reach === 'home' || status.reach === 'blocked') {
        return {
          tone: 'waiting',
          headline: `Sharing ${plural(status.seeding, 'model')} at home only`,
          detail:
            status.reach === 'blocked'
              ? "Others can't connect yet. Your internet provider or a second router is in the way."
              : "Others can't connect yet. Try turning on UPnP in your router.",
        };
      }
      return {
        tone: status.announceOk ? 'on' : 'error',
        headline: `Sharing ${plural(status.seeding, 'model')}`,
        detail: announce,
      };
    case 'starting':
      return { tone: 'waiting', headline: `Preparing ${plural(status.starting, 'model')} for sharing`, detail: announce };
    case 'waiting':
      return {
        tone: status.reason === 'seed_failed' || status.reason === 'no_transfer_helper' ? 'error' : 'waiting',
        headline: 'Not sharing anything right now',
        detail: [reason, status.reason === 'seed_failed' ? status.lastError : undefined].filter(Boolean).join(' '),
      };
    default:
      return { tone: 'off', headline: 'Not sharing', detail: reason };
  }
}
