import { useEffect, useState } from 'react';
import type {
  ApiActivityEvent,
  ApiCacheStats,
  ApiDutySnapshot,
  ApiGovernorSnapshot,
  ApiHelpStatus,
  ApiIdleState,
  ApiPortableStatus,
  ApiPowerState,
  ApiReciprocitySummary,
  ApiSandboxReport,
  ApiSeedStatus,
  DeviceProfile,
} from '../lib/daemon';
import type { DonationSettings } from '../types';
import { formatBytes } from '../lib/format';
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
      ? 'Seeding is waiting: this PC is running on battery power.'
      : "Seeding is waiting: this PC's power source can't be determined.";
  }
  if (settings.idleOnly && idle && !idle.idle) {
    return idle.known
      ? 'Seeding waits until you have been idle for 5 minutes.'
      : "Seeding is waiting: idle time can't be determined while idle-only is on.";
  }
  return null;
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
  const anyEnabled = settings.seeding || settings.storageCache || settings.cpu || settings.gpu;
  const seedView = describeSeedStatus(seedStatus);
  const helpView = settings.sharedMode ? describeHelp(help, new Date()) : null;
  const stateLabel = !settings.sharedMode
    ? seedStatus?.state === 'seeding'
      ? `Local inference · sharing ${seedStatus.seeding}`
      : 'Local inference'
    : settings.paused
      ? 'Shared mode paused'
      : seedStatus?.state === 'seeding'
        ? `Shared mode on · sharing ${seedStatus.seeding}`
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
  const gpuUnavailable = Boolean(resources && !resources.available);
  const gpuNote = resources
    ? resources.available
      ? `VRAM ${formatBytes(resources.vramTrackedBytes ?? 0)} / ${formatBytes(resources.vramLimitBytes ?? governor?.envelope.resources.gpu.vramBytes ?? 0)}${resources.killCount ? ` · ${resources.killCount} limit kill${resources.killCount === 1 ? '' : 's'}` : ''}`
      : `GPU meter unavailable${resources.reason ? ` (${resources.reason.replace(/_/g, ' ')})` : ''}`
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
          <span className="eyebrow">Local inference / Shared mode</span>
          <h1>Local by default. Shared only if you choose.</h1>
          <p className="page-lead">
            Local inference is private and shares nothing unless you choose to share your downloads. Shared mode is an explicit opt-in for shared inference
            and/or capped donation.
          </p>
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
            <strong>
              OS sandbox is {sandbox.mode === 'degraded' ? 'partially available' : 'unavailable'} on this PC.
            </strong>
            <p>
              {sandbox.layers
                .filter((layer) => layer.status !== 'enforced')
                .map((layer) => `${layer.name}: ${layer.status}${layer.reason ? ` (${layer.reason})` : ''}`)
                .join('; ')}.
              {' '}Local inference still works, but kernel limits and isolation may be weaker than reported by a fully enforced sandbox.
            </p>
          </div>
        </section>
      )}

      <section className="card notice-card">
        <div className="notice-icon"><Icon name="shield" size={20} /></div>
        <div>
          <strong>Your files stay yours.</strong>
          <p>
            Quiltmesh stores only models you chose to download or explicitly opted to cache. There are no background
            downloads for other people, and you can delete local models anytime in Library &amp; downloads.
          </p>
        </div>
      </section>

      <section className="card">
        <div className="toggle-card">
          <Toggle
            checked={settings.sharedMode}
            onChange={setSharedMode}
            label="Enable Shared mode"
            description="Off: Local inference — private, no donation, and no peer-to-peer traffic unless you share your downloads below. On: opt in to Shared mode shared inference and/or contribution; ordinary donors can read prompts, answers and embedding inputs they compute, and you can lower every limit or leave anytime. Enabling Shared mode or raising limits opens a native confirmation dialog."
          />
        </div>
        {settings.sharedMode && (
          <p className="fine-print">
            Shared mode warning: requests can be computed by other people's machines, which can read what they compute —
            prompts, answers and embedding inputs alike. Embeddings are derived from the input and can reveal topic and
            similarity, so treat them like the text they come from.
            Local inference remains the private option. Turning Shared mode off stops all Shared work, seeds, listeners
            and port mappings immediately. Enabling Shared mode, enabling seeding or raising a cap requires native
            confirmation on this PC; lowering limits and leaving Shared mode do not.
          </p>
        )}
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
                ? 'Shares after 5 minutes without keyboard or mouse input, and stops when you come back.'
                : 'Shares while you use the PC too, never more than the limits you set below.'}
              {' '}Sharing always pauses on battery power and on metered connections when detected.
            </p>
          </div>

          <div className="toggle-card-list">
            <div className="toggle-card">
              <Toggle
                checked={settings.seeding && !settings.paused}
                onChange={(next) => update({ seeding: next, paused: false })}
                label="Share models I downloaded"
                description="Help other people download files you already chose to keep on this PC. Only these files, never other models. Works in Local inference too. The people downloading and the tracker can see your IP address and which models you share."
              />
              {settings.seeding && !settings.paused && (
                <div className="cap-control">
                  <label htmlFor="upload-cap">Upload limit</label>
                  <div className="range-row">
                    <input
                      id="upload-cap"
                      type="range"
                      min={1}
                      max={10}
                      step={1}
                      value={settings.uploadCapPct}
                      onChange={(event) => update({ uploadCapPct: Number(event.target.value) })}
                    />
                    <span className="range-value">{settings.uploadCapPct}% max</span>
                  </div>
                  <p className="fine-print">
                    Hard ceiling is 10% of your upload connection. When enabled, completed downloads are shared from this PC by the local transfer sidecar. Only the models you
                    chose to download are served; no other model is fetched for other users.
                  </p>
                  <label htmlFor="download-cap">Download limit</label>
                  <div className="range-row">
                    <input
                      id="download-cap"
                      type="range"
                      min={1}
                      max={10}
                      step={1}
                      value={settings.downCapPct}
                      onChange={(event) => update({ downCapPct: Number(event.target.value) })}
                    />
                    <span className="range-value">{settings.downCapPct}% max</span>
                  </div>
                  <p className="fine-print">
                    Caps peer-to-peer piece downloads at this percentage of your downlink connection. HTTPS fallback
                    remains available, and Local mode is never rate-limited by donation caps.
                  </p>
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

            <div className="toggle-card is-later">
              <Toggle
                checked={settings.sharedMode && settings.storageCache}
                onChange={(next) => update({ storageCache: next })}
                label="Store a small cache for others"
                description="Shared mode: a separate opt-in for caching pieces of models you agree to hold. Never stores models without permission."
                badge="Later phase"
                disabled
              />
            </div>

            <div className={`toggle-card${settings.sharedMode ? '' : ' is-later'}`}>
              <div className={`toggle-row${settings.sharedMode ? '' : ' is-disabled'}`}>
                <div className="toggle-copy">
                  <div className="toggle-label-line">
                    <span className="toggle-label">Share this PC's computing power</span>
                  </div>
                  <p className="toggle-description">
                    {settings.sharedMode
                      ? 'Choose how much of your CPU time, GPU time, memory and graphics memory Shared mode may use. Your PC only ever holds pieces of a model. People whose requests run on your PC may be readable by you, and yours by them.'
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
                    : `Up to ${shareDraft}% of CPU and GPU time, memory and graphics memory. Raising it asks you to confirm; lowering takes effect at once.`}
                </p>
              </div>
            </div>
          </div>
        </section>

        <div className="share-side">
          <section className="card">
            <h2 className="card-title">Hard caps</h2>
            <p className="muted-text small-text">
              These are ceilings, not usage targets. You can lower them or pause sharing; nothing remote can raise them.
            </p>
            <ul className="cap-list">
              <li><span><Icon name="cpu" size={15} /> CPU</span><strong>≤ {envShare}% (your choice)</strong></li>
              <li><span><Icon name="zap" size={15} /> GPU</span><strong>≤ {envShare}% (your choice)</strong></li>
              <li><span><Icon name="drive" size={15} /> Disk cache</span><strong>≤ 10% · max 50 GB</strong></li>
              <li><span><Icon name="wifi" size={15} /> Bandwidth</span><strong>≤ 10% up/down · 50 GiB/month upload</strong></li>
              <li><span><Icon name="clock" size={15} /> Hours</span><strong>{settings.idleOnly ? 'When idle' : 'Always'}</strong></li>
            </ul>
          </section>

          <section className="card">
            <h2 className="card-title">Live usage</h2>
            <div className="meter-list">
              <div>
                <div className="meter-head">
                  <span>Upload{upload ? ` · ${upload.month}` : ''}</span>
                  <span>{upload ? `${formatBytes(upload.bytes)} of ${formatBytes(upload.capBytes)} this month` : 'Unavailable'}</span>
                </div>
                <div className="meter-track"><span style={{ width: `${uploadPercent}%` }} /></div>
              </div>
              <div>
                <div className="meter-head">
                  <span>CPU duty</span>
                  <span>{governor ? `${cpuUsedPct.toFixed(1)}% of window · cap ${cpuCapPct}%` : `cap ${cpuCapPct}%`}</span>
                </div>
                <div className="meter-track">
                  <span style={{ width: `${capRelativeWidth(cpuUsedPct, cpuCapPct)}%` }} />
                </div>
              </div>
              <div>
                <div className="meter-head">
                  <span>GPU duty</span>
                  <span>
                    {governor && !gpuUnavailable
                      ? `${gpuUsedPct.toFixed(1)}% of window · cap ${gpuCapPct}%`
                      : gpuUnavailable
                        ? `cap ${gpuCapPct}% · unavailable`
                        : `cap ${gpuCapPct}%`}
                  </span>
                </div>
                <div className="meter-track">
                  <span style={{ width: `${gpuUnavailable ? 0 : capRelativeWidth(gpuUsedPct, gpuCapPct)}%` }} />
                </div>
                {gpuNote && <p className="meter-note">{gpuNote}</p>}
              </div>
              <div>
                <div className="meter-head">
                  <span>RAM</span>
                  <span>
                    {device && ramTotal > 0
                      ? `${formatBytes(ramUsed)} used of ${formatBytes(ramTotal)}${ramCap ? ` · donation cap ${formatBytes(ramCap)}` : ''}`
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
                        ? `${formatBytes(diskFree)} free of ${formatBytes(diskTotal)}${diskCap ? ` · cache cap ${formatBytes(diskCap)}` : ''}${cache ? ` · cached ${formatBytes(cache.cacheBytes)}` : ''}`
                        : `${formatBytes(diskFree)} free${diskCap ? ` · cache cap ${formatBytes(diskCap)}` : ''}${cache ? ` · cached ${formatBytes(cache.cacheBytes)}` : ''}`
                      : 'Unavailable'}
                  </span>
                </div>
                <div className="meter-track"><span style={{ width: `${diskUsedPct}%` }} /></div>
              </div>
              <div>
                <div className="meter-head">
                  <span>Peer downloads · session</span>
                  <span>{formatBytes(downloadBytes)}</span>
                </div>
                <div className="meter-track"><span style={{ width: downloadBytes > 0 ? '100%' : '0%' }} /></div>
              </div>
              <div>
                <div className="meter-head">
                  <span>Reciprocity · local ledger</span>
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
                  <span>Portable receipts · earned</span>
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
                        ? `Metadata-only receipts stored ${portable.persistent ? 'privately on this device' : 'in memory'}.${portable.issuerConfigured ? ' Redeem with the configured issuer for portable credit.' : ' No redemption issuer is configured.'}`
                        : `No earned receipts collected yet.${portable.issuerConfigured ? ' Serve Shared work to earn portable credit.' : ' No redemption issuer is configured.'}`
                      : 'Portable receipt wallet unavailable.'}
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
            <p className="fine-print">
              Upload shows the persisted monthly seeding total; peer downloads are session bytes fetched through the sidecar.
              CPU/GPU duty, RAM, disk and VRAM meters come from local hardware/governor metadata, and Local inference is never
              charged or killed. Activity entries are metadata only — no prompts, answers or tensors.
            </p>
          </section>

          <section className="card">
            <h2 className="card-title">Recent activity</h2>
            <p className="muted-text small-text">
              What the daemon did locally (metadata only).
            </p>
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
          </section>
        </div>
      </div>
    </div>
  );
}
