import { useEffect, useState } from 'react';
import type {
  ApiActivityEvent,
  ApiCacheStats,
  ApiDutySnapshot,
  ApiGovernorSnapshot,
  ApiHelpStatus,
  ApiIdleState,
  ApiLinkSpeed,
  ApiPortableStatus,
  ApiPowerState,
  ApiReciprocitySummary,
  ApiSandboxReport,
  ApiSeedStatus,
  DeviceProfile,
} from '../lib/daemon';
import type { DonationSettings } from '../types';
import { hasGraphicsCard } from '../data/catalog';
import { formatBytes, formatSpeed } from '../lib/format';
import { describeHelp } from '../lib/helpStatus';
import { describeSeedStatus } from '../lib/seedStatus';
import { Icon } from './Icons';
import { Toggle } from './Toggle';

export interface UploadMeter {
  month: string;
  bytes: number;
  capBytes: number;
}

interface ShareDonateProps {
  settings: DonationSettings;
  upload?: UploadMeter | null;
  idle?: ApiIdleState | null;
  power?: ApiPowerState | null;
  sandbox?: ApiSandboxReport | null;
  governor?: ApiGovernorSnapshot | null;
  activity?: ApiActivityEvent[] | null;
  device?: DeviceProfile | null;
  downloadBytes?: number;
  linkSpeed?: ApiLinkSpeed | null;
  onMeasureLink?: () => void;
  cache?: ApiCacheStats | null;
  reciprocity?: ApiReciprocitySummary | null;
  portable?: ApiPortableStatus | null;
  seedStatus?: ApiSeedStatus | null;
  help?: ApiHelpStatus | null;
  onRedeemPortable?: () => Promise<void>;
  onChange: (next: DonationSettings) => void;
}

function dutyWindowPercent(duty?: ApiDutySnapshot | null): number {
  if (!duty || !Number.isFinite(duty.window) || duty.window <= 0) return 0;
  const spent = Number.isFinite(duty.windowSpent) ? Math.max(0, duty.windowSpent) : 0;
  return Math.max(0, Math.min(100, (spent / duty.window) * 100));
}

function capRelativeWidth(usedPct: number, capPct: number): number {
  if (!Number.isFinite(capPct) || capPct <= 0) return 0;
  return Math.max(0, Math.min(100, (usedPct / capPct) * 100));
}

function activitySummary(event: ApiActivityEvent): string {
  const parts = [event.outcome.replace(/_/g, ' ')];
  if (event.reason) parts.push(event.reason.replace(/_/g, ' '));
  if (event.manifest) parts.push(`${event.manifest.slice(0, 12)}…`);
  if (event.tiles) parts.push(`${event.tiles} tile${event.tiles === 1 ? '' : 's'}`);
  if (event.tokens) parts.push(`${event.tokens} token${event.tokens === 1 ? '' : 's'}`);
  if (event.bytes) parts.push(formatBytes(event.bytes));
  if (event.durationMs) parts.push(`${event.durationMs} ms`);
  return parts.join(' · ');
}

function activityTime(iso: string): string {
  try {
    return new Date(iso).toLocaleTimeString([], { hour: '2-digit', minute: '2-digit' });
  } catch {
    return '';
  }
}

function waitingReason(
  settings: DonationSettings,
  idle?: ApiIdleState | null,
  power?: ApiPowerState | null,
): string | null {
  if (!settings.seeding || settings.paused) return null;
  if (power?.onBattery) {
    return power.known
      ? 'Waiting: this PC is running on battery power.'
      : "Waiting: this PC's power source can't be determined.";
  }
  if (settings.idleOnly && idle && !idle.idle) {
    return idle.known
      ? 'Waiting until you have been idle for 5 minutes.'
      : "Waiting: can't tell if you are away. Choose Always to share anyway.";
  }
  return null;
}

/** The daemon's highest monthly limit, 1 PiB, which no home reaches. */
const NO_MONTHLY_LIMIT = 2 ** 50;
const MONTHLY_CHOICES = [10e9, 50e9, 100e9, 250e9, 500e9, 1000e9, NO_MONTHLY_LIMIT];

function monthlyChoices(current: number): number[] {
  return [...new Set([...MONTHLY_CHOICES, current])].sort((a, b) => a - b);
}

function monthlyLabel(bytes: number): string {
  return bytes >= NO_MONTHLY_LIMIT ? 'No limit' : `${Math.round(bytes / 1e9)} GB`;
}

function internetSummary(settings: DonationSettings, monthlyCap: number): string {
  const limits = `${settings.uploadCapPct}% up, ${settings.downCapPct}% down`;
  if (!monthlyCap || monthlyCap >= NO_MONTHLY_LIMIT) return limits;
  return `${limits}, ${monthlyLabel(monthlyCap)} upload a month`;
}

function linkSpeedText(speed: ApiLinkSpeed): string {
  if (speed.measuring) return 'Measuring…';
  const speeds = `${formatSpeed(speed.upMbit)} up, ${formatSpeed(speed.downMbit)} down`;
  if (speed.failed) return `Could not measure. Using ${speeds}.`;
  return speed.measuredAt ? speeds : `Not measured yet. Assuming ${speeds}.`;
}

interface LimitSliderProps {
  id: string;
  label: string;
  value: number;
  /** The whole connection in Mbit/s, if known. */
  mbit?: number;
  disabled?: boolean;
  onCommit: (value: number) => void;
}

/**
 * A 0-100% slider that reports its value when it is released, so that a raise
 * opens one confirmation dialog rather than one per step.
 */
function LimitSlider({ id, label, value, mbit, disabled, onCommit }: LimitSliderProps) {
  const [draft, setDraft] = useState(value);
  useEffect(() => setDraft(value), [value]);
  const commit = () => {
    if (draft !== value) onCommit(draft);
  };
  const text = mbit && draft > 0 ? `${draft}% · ${formatSpeed((mbit * draft) / 100)}` : `${draft}%`;
  return (
    <>
      <label htmlFor={id}>{label}</label>
      <div className="range-row">
        <input
          id={id}
          type="range"
          min={0}
          max={100}
          step={1}
          value={draft}
          disabled={disabled}
          aria-valuetext={text}
          onChange={(event) => setDraft(Number(event.target.value))}
          onPointerUp={commit}
          onKeyUp={commit}
          onBlur={commit}
        />
        <span className="range-value">{text}</span>
      </div>
    </>
  );
}

export function ShareDonate({
  settings,
  upload,
  idle,
  power,
  sandbox,
  governor,
  activity,
  device,
  downloadBytes = 0,
  linkSpeed,
  onMeasureLink,
  cache,
  reciprocity,
  portable,
  seedStatus,
  help,
  onRedeemPortable,
  onChange,
}: ShareDonateProps) {
  const [redeemingPortable, setRedeemingPortable] = useState(false);
  // The slider moves freely; the change is sent when it is released, so a
  // raise opens one confirmation dialog rather than one per step.
  const savedShare = settings.sharePct ?? 0;
  const [shareDraft, setShareDraft] = useState(savedShare);
  useEffect(() => setShareDraft(savedShare), [savedShare]);
  const commitShare = () => {
    if (shareDraft !== savedShare) update({ sharePct: shareDraft, cpu: shareDraft > 0, gpu: shareDraft > 0 });
  };
  const monthlyCap = settings.uploadCapBytes ?? 0;
  const anyEnabled = settings.seeding || settings.storageCache || settings.cpu || settings.gpu;
  const seedView = describeSeedStatus(seedStatus);
  const helpView = settings.sharedMode ? describeHelp(help, new Date()) : null;
  const stateLabel = !settings.sharedMode
    ? seedStatus?.state === 'seeding'
      ? `Local inference · sharing ${seedStatus.seeding}`
      : 'Local inference'
    : settings.paused
      ? 'Shared mode paused'
      : help?.state === 'helping'
        ? 'Shared mode on · helping'
        : seedStatus?.state === 'seeding'
          ? `Shared mode on · sharing ${seedStatus.seeding}`
          : anyEnabled
            ? 'Shared mode on'
            : 'Shared mode on · not sharing';

  const update = (patch: Partial<DonationSettings>) => onChange({ ...settings, ...patch });
  const setSharedMode = (next: boolean) =>
    update(next ? { sharedMode: true } : { sharedMode: false, seeding: false, paused: false });
  const uploadPercent = upload && upload.capBytes > 0
    ? Math.min(100, Math.round((upload.bytes / upload.capBytes) * 100))
    : 0;
  const holdReason = waitingReason(settings, idle, power);
  // Volunteer duty never exceeds the chosen share (06 #60). A daemon that
  // predates the share sends none; its duty setting is then the cap.
  const envSharePct = governor?.envelope.operator ? undefined : governor?.envelope.sharePct;
  const envShare = envSharePct ?? savedShare;
  const cpuDuty = governor?.envelope.resources.cpu.dutyPct ?? 0;
  const gpuDuty = governor?.envelope.resources.gpu.dutyPct ?? 0;
  const cpuCapPct = Math.min(cpuDuty, envSharePct ?? cpuDuty);
  const gpuCapPct = Math.min(gpuDuty, envSharePct ?? gpuDuty);
  const cpuUsedPct = dutyWindowPercent(governor?.cpu);
  const gpuUsedPct = dutyWindowPercent(governor?.gpu);
  const resources = governor?.resources;
  const recentActivity = activity ?? [];
  const hasGpu = !device || hasGraphicsCard(device) || Boolean(resources?.available);
  const gpuUnavailable = Boolean(resources && !resources.available);
  const gpuNote = resources
    ? resources.available
      ? `VRAM ${formatBytes(resources.vramTrackedBytes ?? 0)} / ${formatBytes(resources.vramLimitBytes ?? governor?.envelope.resources.gpu.vramBytes ?? 0)}${resources.killCount ? ` · ${resources.killCount} limit kill${resources.killCount === 1 ? '' : 's'}` : ''}`
      : `Graphics card meter unavailable${resources.reason && resources.reason !== 'gpu_meter_unavailable' ? ` (${resources.reason.replace(/_/g, ' ')})` : ''}`
    : null;
  const ramTotal = device?.ramTotalBytes ?? 0;
  const ramAvailable = Math.min(ramTotal, device?.ramAvailableBytes ?? 0);
  const ramUsed = Math.max(0, ramTotal - ramAvailable);
  const ramUsedPct = ramTotal > 0 ? Math.min(100, (ramUsed / ramTotal) * 100) : 0;
  // The effective donation cap is the envelope limit, never more than the
  // chosen share of this machine's RAM (25% on maintainer nodes), matching
  // the governor.
  const envRamCap = governor?.envelope.resources.ram.maxBytes;
  const ramShare = governor?.envelope.operator ? 0.25 : (envSharePct ?? 10) / 100;
  const ramCap = envRamCap !== undefined && ramTotal > 0
    ? Math.min(envRamCap, Math.floor(ramTotal * ramShare))
    : envRamCap;
  const diskTotal = device?.diskTotalBytes ?? 0;
  const diskFree = Math.min(diskTotal > 0 ? diskTotal : device?.diskFreeBytes ?? 0, device?.diskFreeBytes ?? 0);
  const diskUsedPct = diskTotal > 0 ? Math.min(100, ((diskTotal - diskFree) / diskTotal) * 100) : 0;
  const diskCap = governor?.envelope.resources.disk.maxBytes;
  const portableUnits = Object.values(portable?.unitsByKind ?? {}).reduce(
    (sum, value) => sum + (Number.isFinite(value) ? value : 0),
    0,
  );
  const portablePct = portable && portable.maxReceipts > 0
    ? Math.min(100, Math.round((portable.receiptCount / portable.maxReceipts) * 100))
    : 0;
  const canRedeemPortable = Boolean(
    portable && portable.issuerConfigured && portable.receiptCount > 0 && onRedeemPortable && !redeemingPortable,
  );
  const redeemPortable = async () => {
    if (!onRedeemPortable || redeemingPortable) return;
    setRedeemingPortable(true);
    try {
      await onRedeemPortable();
    } finally {
      setRedeemingPortable(false);
    }
  };

  return (
    <div className="page">
      <header className="page-head">
        <div>
          <h1>Local by default. Shared only if you choose.</h1>
          <p className="page-lead">Everything here is optional. Stop anytime.</p>
        </div>
        <div className={`sharing-state state-${!settings.sharedMode ? 'off' : settings.paused ? 'paused' : 'on'}`}>
          <span className="status-dot" />
          {stateLabel}
        </div>
      </header>

      {helpView && (
        <section
          className={`card notice-card help-status-card${help?.state === 'helping' ? ' is-helping' : ''}`}
          role="status"
        >
          <div className="notice-icon"><Icon name="heart" size={20} /></div>
          <div>
            <strong>{helpView.title}</strong>
            {helpView.detail && <p>{helpView.detail}</p>}
          </div>
        </section>
      )}

      {sandbox && sandbox.mode !== 'enforced' && (
        <section className="card notice-card" role="status">
          <div className="notice-icon"><Icon name="shield" size={20} /></div>
          <div>
            <strong>Some extra protection is off on this PC.</strong>
            <p>Quiltmesh still works, but it is less isolated from the rest of your PC.</p>
            <details className="more">
              <summary>More</summary>
              <p className="fine-print">
                {sandbox.layers
                  .filter((layer) => layer.status !== 'enforced')
                  .map((layer) => `${layer.name}: ${layer.status}${layer.reason ? ` (${layer.reason})` : ''}`)
                  .join('; ')}
              </p>
            </details>
          </div>
        </section>
      )}

      <section className="card">
        <div className="toggle-card">
          <Toggle
            checked={settings.sharedMode}
            onChange={setSharedMode}
            label="Enable Shared mode"
            description="Other people's PCs can help run models. They can read the prompts, answers and embeddings they work on."
          />
        </div>
      </section>

      <div className="share-grid">
        <section className="card">
          <div className="card-title-row">
            <h2 className="card-title">Ways to help</h2>
            {anyEnabled && (
              <button
                type="button"
                className="btn btn-secondary btn-sm"
                onClick={() => update({ paused: !settings.paused })}
              >
                <Icon name={settings.paused ? 'play' : 'pause'} size={15} />
                {settings.paused ? 'Resume sharing' : 'Pause sharing'}
              </button>
            )}
          </div>

          <div className="cap-control" role="radiogroup" aria-labelledby="share-when">
            <span className="toggle-label" id="share-when">When to share</span>
            <div className="share-when">
              {[
                { idleOnly: true, label: 'When idle' },
                { idleOnly: false, label: 'Always' },
              ].map((option) => (
                <button
                  key={option.label}
                  type="button"
                  role="radio"
                  aria-checked={settings.idleOnly === option.idleOnly}
                  className={`btn btn-sm ${settings.idleOnly === option.idleOnly ? 'btn-primary' : 'btn-secondary'}`}
                  onClick={() => settings.idleOnly !== option.idleOnly && update({ idleOnly: option.idleOnly })}
                >
                  {option.label}
                </button>
              ))}
            </div>
            <p className="fine-print">
              {settings.idleOnly
                ? 'Starts after 5 minutes away, and stops when you come back.'
                : 'Shares while you use the PC too.'}
              {' '}Pauses on battery and metered connections.
            </p>
          </div>

          {linkSpeed && (
            <div className="cap-control">
              <span className="toggle-label">Your internet speed</span>
              <div className="range-row link-speed">
                <span role="status">{linkSpeedText(linkSpeed)}</span>
                <button
                  type="button"
                  className="btn btn-secondary btn-sm"
                  disabled={linkSpeed.measuring}
                  onClick={onMeasureLink}
                >
                  {linkSpeed.measuredAt ? 'Measure again' : 'Measure'}
                </button>
              </div>
              <p className="fine-print">
                Limits are a percent of this. Measuring uses up to 200 MB, and repeats weekly while you share.
              </p>
            </div>
          )}

          <div className="toggle-card-list">
            <div className="toggle-card">
              <Toggle
                checked={settings.seeding && !settings.paused}
                onChange={(next) => update({ seeding: next, paused: false })}
                label="Share models I downloaded"
                description="Others can download them from you. They and our servers can see your IP address and what you share."
              />
              {settings.seeding && !settings.paused && (
                <div className="cap-control">
                  <LimitSlider
                    id="upload-cap"
                    label="Upload limit"
                    value={settings.uploadCapPct}
                    mbit={linkSpeed?.upMbit}
                    onCommit={(uploadCapPct) => update({ uploadCapPct })}
                  />
                  {settings.uploadCapPct === 0 && <p className="fine-print">Nothing is uploaded.</p>}
                  {monthlyCap > 0 && (
                    <div className="range-row">
                      <label htmlFor="monthly-cap">Upload a month</label>
                      <select
                        id="monthly-cap"
                        value={monthlyCap}
                        onChange={(event) => update({ uploadCapBytes: Number(event.target.value) })}
                      >
                        {monthlyChoices(monthlyCap).map((bytes) => (
                          <option key={bytes} value={bytes}>{monthlyLabel(bytes)}</option>
                        ))}
                      </select>
                    </div>
                  )}
                  {seedView ? (
                    <div className={`seed-status seed-status-${seedView.tone}`} role="status">
                      <span className="status-dot" />
                      <div>
                        <strong>{seedView.headline}</strong>
                        {seedView.detail && <p className="fine-print">{seedView.detail}</p>}
                      </div>
                    </div>
                  ) : (
                    holdReason && <p className="fine-print" role="status">{holdReason}</p>
                  )}
                </div>
              )}
            </div>

            <div className={`toggle-card${settings.sharedMode ? '' : ' is-later'}`}>
              <div className={`toggle-row${settings.sharedMode ? '' : ' is-disabled'}`}>
                <div className="toggle-copy">
                  <div className="toggle-label-line">
                    <span className="toggle-label">Share this PC's computing power</span>
                  </div>
                  <p className="toggle-description">
                    {settings.sharedMode
                      ? 'How much of your processor, graphics card and memory others may use.'
                      : 'Available in Shared mode.'}
                  </p>
                </div>
              </div>
              <div className="cap-control">
                <label htmlFor="share-pct">Share of this PC</label>
                <div className="range-row">
                  <input
                    id="share-pct"
                    type="range"
                    min={0}
                    max={100}
                    step={5}
                    value={shareDraft}
                    disabled={!settings.sharedMode}
                    aria-valuetext={`${shareDraft}%`}
                    onChange={(event) => setShareDraft(Number(event.target.value))}
                    onPointerUp={commitShare}
                    onKeyUp={commitShare}
                    onBlur={commitShare}
                  />
                  <span className="range-value">{shareDraft}%</span>
                </div>
                <p className="fine-print">
                  {shareDraft === 0
                    ? 'Nothing is shared.'
                    : 'Raising this asks you to confirm.'}
                </p>
                <LimitSlider
                  id="download-cap"
                  label="Download limit"
                  value={settings.downCapPct}
                  mbit={linkSpeed?.downMbit}
                  disabled={!settings.sharedMode}
                  onCommit={(downCapPct) => update({ downCapPct })}
                />
                <p className="fine-print">
                  {settings.downCapPct === 0
                    ? 'This PC downloads nothing to help others.'
                    : 'Only for what this PC downloads to help others. Your own downloads run at full speed.'}
                </p>
              </div>
            </div>
          </div>
        </section>

        <div className="share-side">
          <section className="card">
            <h2 className="card-title">Most it can use</h2>
            <ul className="cap-list">
              <li><span><Icon name="cpu" size={15} /> Processor</span><strong>{envShare}%</strong></li>
              {hasGpu && <li><span><Icon name="zap" size={15} /> Graphics card</span><strong>{envShare}%</strong></li>}
              <li><span><Icon name="wifi" size={15} /> Internet</span><strong>{internetSummary(settings, monthlyCap)}</strong></li>
              <li><span><Icon name="clock" size={15} /> Hours</span><strong>{settings.idleOnly ? 'When idle' : 'Always'}</strong></li>
            </ul>
          </section>

          <section className="card">
            <h2 className="card-title">Live usage</h2>
            <div className="meter-list">
              <div>
                <div className="meter-head">
                  <span>Upload{upload ? ` · ${upload.month}` : ''}</span>
                  <span>{upload ? `${formatBytes(upload.bytes)} of ${monthlyLabel(upload.capBytes)} this month` : 'Unavailable'}</span>
                </div>
                <div className="meter-track"><span style={{ width: `${uploadPercent}%` }} /></div>
              </div>
              <div>
                <div className="meter-head">
                  <span>Processor</span>
                  <span>{governor ? `${cpuUsedPct.toFixed(1)}% · limit ${cpuCapPct}%` : `limit ${cpuCapPct}%`}</span>
                </div>
                <div className="meter-track">
                  <span style={{ width: `${capRelativeWidth(cpuUsedPct, cpuCapPct)}%` }} />
                </div>
              </div>
              {hasGpu && <div>
                <div className="meter-head">
                  <span>Graphics card</span>
                  <span>
                    {governor && !gpuUnavailable
                      ? `${gpuUsedPct.toFixed(1)}% · limit ${gpuCapPct}%`
                      : gpuUnavailable
                        ? `limit ${gpuCapPct}% · unavailable`
                        : `limit ${gpuCapPct}%`}
                  </span>
                </div>
                <div className="meter-track">
                  <span style={{ width: `${gpuUnavailable ? 0 : capRelativeWidth(gpuUsedPct, gpuCapPct)}%` }} />
                </div>
                {gpuNote && <p className="meter-note">{gpuNote}</p>}
              </div>}
              <div>
                <div className="meter-head">
                  <span>Downloaded from others</span>
                  <span>{formatBytes(downloadBytes)}</span>
                </div>
                <div className="meter-track"><span style={{ width: downloadBytes > 0 ? '100%' : '0%' }} /></div>
              </div>
            </div>
            <details className="more">
              <summary>More</summary>
              <div className="meter-list">
              <div>
                <div className="meter-head">
                  <span>RAM</span>
                  <span>
                    {device && ramTotal > 0
                      ? `${formatBytes(ramUsed)} used of ${formatBytes(ramTotal)}${ramCap ? ` · limit ${formatBytes(ramCap)}` : ''}`
                      : 'Unavailable'}
                  </span>
                </div>
                <div className="meter-track"><span style={{ width: `${ramUsedPct}%` }} /></div>
              </div>
              <div>
                <div className="meter-head">
                  <span>Disk</span>
                  <span>
                    {device
                      ? diskTotal > 0
                        ? `${formatBytes(diskFree)} free of ${formatBytes(diskTotal)}${diskCap ? ` · limit ${formatBytes(diskCap)}` : ''}${cache ? ` · cached ${formatBytes(cache.cacheBytes)}` : ''}`
                        : `${formatBytes(diskFree)} free${diskCap ? ` · limit ${formatBytes(diskCap)}` : ''}${cache ? ` · cached ${formatBytes(cache.cacheBytes)}` : ''}`
                      : 'Unavailable'}
                  </span>
                </div>
                <div className="meter-track"><span style={{ width: `${diskUsedPct}%` }} /></div>
              </div>
              <div>
                <div className="meter-head">
                  <span>Credit with other PCs</span>
                  <span>
                    {reciprocity
                      ? `${reciprocity.peerCount} peer${reciprocity.peerCount === 1 ? '' : 's'} · ${formatBytes(reciprocity.totalBalance)} priority`
                      : 'Unavailable'}
                  </span>
                </div>
                <div className="meter-track"><span style={{ width: reciprocity && reciprocity.totalBalance > 0 ? '100%' : '0%' }} /></div>
              </div>
              <div>
                <div className="meter-head">
                  <span>Receipts for helping</span>
                  <span>
                    {portable
                      ? `${portable.receiptCount} collected · ${portableUnits} units`
                      : 'Unavailable'}
                  </span>
                </div>
                <div className="meter-track"><span style={{ width: `${portablePct}%` }} /></div>
                <div className="portable-row">
                  <p className="fine-print">
                    {portable
                      ? portable.receiptCount > 0
                        ? `Stored ${portable.persistent ? 'privately on this device' : 'in memory'}.`
                        : 'None yet.'
                      : 'Unavailable.'}
                    {portable?.lastRedemption
                      ? ` Last redemption: ${portable.lastRedemption.receiptCount} receipt${portable.lastRedemption.receiptCount === 1 ? '' : 's'} · ${portable.lastRedemption.credited.toFixed(2)} credit${portable.lastRedemption.requesterLimited ? ' · requester cap reached' : ''}${portable.lastRedemption.capReached ? ' · daily cap reached' : ''}.`
                      : ''}
                  </p>
                  {canRedeemPortable && (
                    <button
                      type="button"
                      className="btn btn-secondary btn-sm"
                      onClick={() => void redeemPortable()}
                      disabled={redeemingPortable}
                    >
                      {redeemingPortable ? 'Redeeming…' : 'Redeem receipts'}
                    </button>
                  )}
                </div>
              </div>
              </div>
              <h3 className="more-title">Recent activity</h3>
            {recentActivity.length === 0 ? (
              <p className="fine-print">No activity recorded yet.</p>
            ) : (
              <ul className="activity-list">
                {recentActivity.slice(0, 8).map((event, index) => (
                  <li key={`${event.time}-${event.kind}-${index}`} className="activity-item">
                    <span className="activity-time">{activityTime(event.time)}</span>
                    <span className="activity-kind">{event.kind.replace(/_/g, ' ')}</span>
                    <span className="activity-detail">{activitySummary(event)}</span>
                  </li>
                ))}
              </ul>
            )}
            </details>
          </section>
        </div>
      </div>
    </div>
  );
}
