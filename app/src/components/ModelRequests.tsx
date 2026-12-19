import { useEffect, useMemo, useState } from 'react';
import {
  DaemonError,
  daemonApi,
  type ApiModelRequest,
  type ApiRequestStatus,
} from '../lib/daemon';
import { Icon } from './Icons';

const STATUS_LABELS: Record<ApiRequestStatus, string> = {
  open: 'Open',
  duplicate: 'Duplicate',
  under_review: 'Under review',
  accepted: 'Accepted',
  declined: 'Declined',
  blocked: 'Blocked',
  tombstoned: 'Tombstoned',
  withdrawn: 'Withdrawn',
};

const STATUS_FILTERS: { value: '' | ApiRequestStatus; label: string }[] = [
  { value: '', label: 'All statuses' },
  { value: 'open', label: 'Open' },
  { value: 'under_review', label: 'Under review' },
  { value: 'accepted', label: 'Accepted' },
  { value: 'declined', label: 'Declined' },
  { value: 'duplicate', label: 'Duplicate' },
  { value: 'blocked', label: 'Blocked' },
  { value: 'tombstoned', label: 'Tombstoned' },
  { value: 'withdrawn', label: 'Withdrawn' },
];

interface RequestFormState {
  modelName: string;
  host: string;
  repo: string;
  commit: string;
  file: string;
  url: string;
  spdx: string;
  evidenceUrl: string;
  variants: string;
  notes: string;
}

const emptyForm: RequestFormState = {
  modelName: '',
  host: '',
  repo: '',
  commit: '',
  file: '',
  url: '',
  spdx: '',
  evidenceUrl: '',
  variants: '',
  notes: '',
};

function errorMessage(err: unknown): string {
  return err instanceof Error ? err.message : String(err);
}

function upstreamLink(request: ApiModelRequest): { href?: string; label: string } {
  const { host, repo, file, url } = request.upstream;
  const parts: string[] = [];
  if (repo) parts.push(repo);
  if (host) parts.push(host);
  if (file) parts.push(file);
  const label = parts.join(' · ') || url || 'Upstream';
  let href = url;
  if (!href && host && repo) href = `https://${host}/${repo}`;
  if (!href && host) href = `https://${host}`;
  return { href, label };
}

export function ModelRequests() {
  const [statusFilter, setStatusFilter] = useState<'' | ApiRequestStatus>('');
  const [sort, setSort] = useState<'votes' | 'recent'>('votes');
  const [queryInput, setQueryInput] = useState('');
  const [query, setQuery] = useState('');
  const [reloadKey, setReloadKey] = useState(0);
  const [requests, setRequests] = useState<ApiModelRequest[]>([]);
  const [nextCursor, setNextCursor] = useState<string | undefined>(undefined);
  const [loading, setLoading] = useState(true);
  const [loadingMore, setLoadingMore] = useState(false);
  const [loadError, setLoadError] = useState<string | null>(null);
  const [notice, setNotice] = useState<string | null>(null);
  const [actionError, setActionError] = useState<string | null>(null);
  const [voted, setVoted] = useState<Set<string>>(new Set());
  const [reportingId, setReportingId] = useState<string | null>(null);
  const [reportReason, setReportReason] = useState('');
  const [reportNote, setReportNote] = useState('');
  const [reportError, setReportError] = useState<string | null>(null);
  const [form, setForm] = useState<RequestFormState>(emptyForm);
  const [submitting, setSubmitting] = useState(false);
  const [formError, setFormError] = useState<string | null>(null);

  const params = useMemo(
    () => ({
      status: statusFilter || undefined,
      q: query || undefined,
      sort,
      limit: 20,
    }),
    [statusFilter, query, sort],
  );

  useEffect(() => {
    let alive = true;
    setLoading(true);
    setLoadError(null);
    daemonApi
      .requests(params)
      .then((page) => {
        if (!alive) return;
        setRequests(page.requests);
        setNextCursor(page.nextCursor);
      })
      .catch((err: unknown) => {
        if (!alive) return;
        setRequests([]);
        setNextCursor(undefined);
        setLoadError(errorMessage(err));
      })
      .finally(() => {
        if (alive) setLoading(false);
      });
    return () => {
      alive = false;
    };
  }, [params, reloadKey]);

  const loadMore = async () => {
    if (!nextCursor || loadingMore) return;
    setLoadingMore(true);
    setActionError(null);
    try {
      const page = await daemonApi.requests({ ...params, cursor: nextCursor });
      setRequests((prev) => [...prev, ...page.requests]);
      setNextCursor(page.nextCursor);
    } catch (err) {
      setActionError(errorMessage(err));
    } finally {
      setLoadingMore(false);
    }
  };

  const vote = async (request: ApiModelRequest) => {
    setActionError(null);
    setNotice(null);
    try {
      const res = await daemonApi.voteRequest(request.id);
      setRequests((prev) => prev.map((item) => (item.id === request.id ? { ...item, votes: res.votes } : item)));
      setVoted((prev) => new Set(prev).add(request.id));
    } catch (err) {
      if (err instanceof DaemonError && err.status === 409) {
        setVoted((prev) => new Set(prev).add(request.id));
        setNotice('You already voted for this request in this session.');
        return;
      }
      setActionError(errorMessage(err));
    }
  };

  const openReport = (id: string) => {
    setReportingId(id);
    setReportReason('');
    setReportNote('');
    setReportError(null);
  };

  const submitReport = async (event: React.FormEvent, id: string) => {
    event.preventDefault();
    setReportError(null);
    if (!reportReason.trim()) {
      setReportError('A short reason is required.');
      return;
    }
    try {
      await daemonApi.reportRequest(id, { reason: reportReason.trim(), note: reportNote.trim() });
      setReportingId(null);
      setNotice('Report sent to maintainers. Reports stay private and never include chat content.');
    } catch (err) {
      setReportError(errorMessage(err));
    }
  };

  const setField = (field: keyof RequestFormState, value: string) =>
    setForm((prev) => ({ ...prev, [field]: value }));

  const submitRequest = async (event: React.FormEvent) => {
    event.preventDefault();
    setFormError(null);
    setNotice(null);
    setActionError(null);
    const modelName = form.modelName.trim();
    const spdx = form.spdx.trim();
    const host = form.host.trim();
    const repo = form.repo.trim();
    const url = form.url.trim();
    if (!modelName) {
      setFormError('Model name is required.');
      return;
    }
    if (!spdx) {
      setFormError('License SPDX identifier is required.');
      return;
    }
    if (!repo && !url) {
      setFormError('Enter an upstream repo or an upstream HTTPS URL.');
      return;
    }
    if (repo && !host && !url) {
      setFormError('Enter the upstream host for the repo (for example huggingface.co).');
      return;
    }
    const variants = form.variants
      .split(',')
      .map((v) => v.trim())
      .filter(Boolean);
    setSubmitting(true);
    try {
      const { request, merged } = await daemonApi.createRequest({
        modelName,
        upstream: {
          host,
          repo,
          commit: form.commit.trim(),
          file: form.file.trim(),
          url,
        },
        license: {
          spdx,
          evidenceUrl: form.evidenceUrl.trim(),
        },
        wantedVariants: variants,
        notes: form.notes.trim(),
      });
      setNotice(merged ? `Merged into existing request ${request.id}.` : `Request ${request.id} added for review.`);
      setForm(emptyForm);
      setQueryInput('');
      setQuery('');
      setStatusFilter('');
      setReloadKey((n) => n + 1);
    } catch (err) {
      setFormError(errorMessage(err));
    } finally {
      setSubmitting(false);
    }
  };

  return (
    <div className="page requests-page">
      <header className="page-head">
        <div>
          <span className="eyebrow">Model requests</span>
          <h1>Ask for a model.</h1>
          <p className="page-lead">
            Request a model or vote on someone else&apos;s request. Voting is advisory and never guarantees acceptance.
            Only metadata is submitted — never upload weights or include personal data.
          </p>
        </div>
      </header>

      <section className="card notice-card">
        <div className="notice-icon"><Icon name="shield" size={20} /></div>
        <div>
          <strong>Public metadata only. No account needed.</strong>
          <p>
            Requests are reviewed by maintainers for license, upstream provenance, safety and tiling before any model is
            signed, mirrored or served in Shared mode. Accepted requests appear in Discover only after signed catalogue
            publication.
          </p>
        </div>
      </section>

      {notice && (
        <div className="request-banner is-ok" role="status">
          <span>{notice}</span>
          <button type="button" className="icon-btn" aria-label="Dismiss notice" onClick={() => setNotice(null)}>
            <Icon name="x" size={14} />
          </button>
        </div>
      )}
      {actionError && (
        <div className="request-banner is-error" role="alert">
          <span>{actionError}</span>
          <button type="button" className="icon-btn" aria-label="Dismiss error" onClick={() => setActionError(null)}>
            <Icon name="x" size={14} />
          </button>
        </div>
      )}

      <div className="requests-toolbar">
        <form
          className="request-search"
          onSubmit={(event) => {
            event.preventDefault();
            setQuery(queryInput.trim());
          }}
        >
          <label className="search-box">
            <Icon name="search" size={18} />
            <input
              type="search"
              value={queryInput}
              onChange={(event) => setQueryInput(event.target.value)}
              placeholder="Search model, upstream or license"
              aria-label="Search model requests"
            />
          </label>
          <button type="submit" className="btn btn-secondary">Search</button>
        </form>
        <div className="requests-selects">
          <label>
            <span>Status</span>
            <select
              aria-label="Filter request status"
              value={statusFilter}
              onChange={(event) => setStatusFilter(event.target.value as '' | ApiRequestStatus)}
            >
              {STATUS_FILTERS.map((item) => (
                <option key={item.value} value={item.value}>{item.label}</option>
              ))}
            </select>
          </label>
          <label>
            <span>Sort</span>
            <select
              aria-label="Sort model requests"
              value={sort}
              onChange={(event) => setSort(event.target.value as 'votes' | 'recent')}
            >
              <option value="votes">Most votes</option>
              <option value="recent">Newest</option>
            </select>
          </label>
        </div>
      </div>

      <div className="requests-grid">
        <section className="request-list" aria-live="polite">
          {loading && requests.length === 0 && (
            <div className="card request-empty">Loading model requests…</div>
          )}
          {!loading && loadError && (
            <div className="card request-empty">
              <h2>Request board unavailable</h2>
              <p>{loadError}</p>
              <p className="fine-print">
                Run the metadata-only <code>qm-requests</code> service and point the daemon at it with
                <code> -requests-url</code> (or <code>QUILTMESH_REQUESTS_URL</code>). Your local models and chats are
                unaffected.
              </p>
              <button type="button" className="btn btn-secondary" onClick={() => setReloadKey((n) => n + 1)}>
                Retry
              </button>
            </div>
          )}
          {!loading && !loadError && requests.length === 0 && (
            <div className="card request-empty">
              <h2>No model requests match yet</h2>
              <p>Be the first to ask for a model using the form beside this list.</p>
            </div>
          )}
          {requests.map((request) => {
            const link = upstreamLink(request);
            const licenseHref = request.license.evidenceUrl;
            const isVoted = voted.has(request.id);
            return (
              <article key={request.id} className="card request-card">
                <div className="request-card-head">
                  <div>
                    <div className="request-id">{request.id}</div>
                    <h2>{request.modelName}</h2>
                  </div>
                  <span className={`pill request-status status-${request.status}`}>{STATUS_LABELS[request.status] ?? request.status}</span>
                </div>

                <dl className="request-meta">
                  <div>
                    <dt>Upstream</dt>
                    <dd>
                      {link.href ? (
                        <a href={link.href} target="_blank" rel="noreferrer noopener">{link.label}</a>
                      ) : (
                        link.label
                      )}
                    </dd>
                  </div>
                  <div>
                    <dt>License</dt>
                    <dd>
                      {licenseHref ? (
                        <a href={licenseHref} target="_blank" rel="noreferrer noopener">{request.license.spdx}</a>
                      ) : (
                        request.license.spdx
                      )}
                    </dd>
                  </div>
                  {request.wantedVariants.length > 0 && (
                    <div>
                      <dt>Wanted variants</dt>
                      <dd>{request.wantedVariants.join(', ')}</dd>
                    </div>
                  )}
                </dl>

                {request.notes && <p className="request-notes">{request.notes}</p>}
                {request.statusNote && (
                  <p className="request-status-note"><strong>Reviewer note:</strong> {request.statusNote}</p>
                )}
                {request.duplicateOf && (
                  <p className="request-status-note">
                    Duplicate of <span className="mono">{request.duplicateOf}</span>
                  </p>
                )}
                {request.manifests && request.manifests.length > 0 && (
                  <div className="request-manifests">
                    <strong>Accepted signed manifest{request.manifests.length > 1 ? 's' : ''}:</strong>
                    <ul>
                      {request.manifests.map((manifest) => (
                        <li key={manifest.manifest}>
                          <code>{manifest.manifest}</code>
                          {manifest.variants && manifest.variants.length > 0 ? ` · ${manifest.variants.join(', ')}` : ''}
                        </li>
                      ))}
                    </ul>
                  </div>
                )}

                <div className="request-card-foot">
                  <div className="request-votes">
                    <strong>{request.votes}</strong>
                    <span>{request.votes === 1 ? 'vote' : 'votes'} · advisory</span>
                  </div>
                  <div className="request-actions">
                    <button
                      type="button"
                      className="btn btn-secondary btn-sm"
                      onClick={() => void vote(request)}
                      disabled={isVoted}
                      aria-label={`Vote for ${request.modelName}`}
                    >
                      <Icon name={isVoted ? 'check' : 'heart'} size={14} /> {isVoted ? 'Voted' : 'Vote'}
                    </button>
                    <button
                      type="button"
                      className="btn btn-ghost btn-sm"
                      onClick={() => openReport(request.id)}
                      aria-expanded={reportingId === request.id}
                      aria-label={`Report ${request.modelName}`}
                    >
                      Report
                    </button>
                  </div>
                </div>

                {reportingId === request.id && (
                  <form className="request-report" onSubmit={(event) => void submitReport(event, request.id)}>
                    <label>
                      <span>Reason (kept private to maintainers)</span>
                      <input
                        value={reportReason}
                        onChange={(event) => setReportReason(event.target.value)}
                        placeholder="License, safety or abuse concern"
                        aria-label={`Report reason for ${request.modelName}`}
                        maxLength={200}
                      />
                    </label>
                    <label>
                      <span>Note for maintainers (optional, never include personal data)</span>
                      <textarea
                        value={reportNote}
                        onChange={(event) => setReportNote(event.target.value)}
                        rows={2}
                        aria-label={`Report note for ${request.modelName}`}
                        maxLength={1000}
                      />
                    </label>
                    {reportError && <p className="form-error" role="alert">{reportError}</p>}
                    <div className="request-form-actions">
                      <button type="submit" className="btn btn-secondary btn-sm">Send report</button>
                      <button type="button" className="btn btn-ghost btn-sm" onClick={() => setReportingId(null)}>
                        Cancel
                      </button>
                    </div>
                  </form>
                )}
              </article>
            );
          })}
          {nextCursor && !loadError && (
            <button type="button" className="btn btn-secondary request-load-more" onClick={() => void loadMore()} disabled={loadingMore}>
              {loadingMore ? 'Loading…' : 'Load more requests'}
            </button>
          )}
        </section>

        <section className="card request-form-card">
          <h2 className="card-title">Request a model</h2>
          <p className="fine-print request-form-note">
            Submissions are public metadata. Do not upload model weights or include personal data. Maintainer review
            and acceptance are not guaranteed; votes only help prioritise advisory review. An anonymous per-session
            token is used for rate limiting and is not an account or device key.
          </p>
          <form className="request-form" onSubmit={(event) => void submitRequest(event)}>
            <label className="form-field">
              <span>Model name *</span>
              <input
                value={form.modelName}
                onChange={(event) => setField('modelName', event.target.value)}
                placeholder="DeepSeek-R1-Distill-Qwen-14B"
                aria-label="Model name"
                maxLength={200}
                required
              />
            </label>
            <div className="form-row">
              <label className="form-field">
                <span>Upstream host</span>
                <input
                  value={form.host}
                  onChange={(event) => setField('host', event.target.value)}
                  placeholder="huggingface.co"
                  aria-label="Upstream host"
                  maxLength={253}
                />
              </label>
              <label className="form-field">
                <span>Upstream repo</span>
                <input
                  value={form.repo}
                  onChange={(event) => setField('repo', event.target.value)}
                  placeholder="org/repo"
                  aria-label="Upstream repo"
                  maxLength={200}
                />
              </label>
            </div>
            <div className="form-row">
              <label className="form-field">
                <span>Pinned commit (optional)</span>
                <input
                  value={form.commit}
                  onChange={(event) => setField('commit', event.target.value)}
                  placeholder="abc1234"
                  aria-label="Pinned commit"
                  maxLength={128}
                />
              </label>
              <label className="form-field">
                <span>GGUF file path (optional)</span>
                <input
                  value={form.file}
                  onChange={(event) => setField('file', event.target.value)}
                  placeholder="Q4_K_M/model.gguf"
                  aria-label="Upstream file"
                  maxLength={256}
                />
              </label>
            </div>
            <label className="form-field">
              <span>Upstream HTTPS URL (alternative to repo)</span>
              <input
                value={form.url}
                onChange={(event) => setField('url', event.target.value)}
                placeholder="https://huggingface.co/org/repo/resolve/..."
                aria-label="Upstream URL"
                maxLength={2048}
              />
            </label>
            <div className="form-row">
              <label className="form-field">
                <span>License SPDX *</span>
                <input
                  value={form.spdx}
                  onChange={(event) => setField('spdx', event.target.value)}
                  placeholder="Apache-2.0"
                  aria-label="License SPDX"
                  maxLength={80}
                  required
                />
              </label>
              <label className="form-field">
                <span>License evidence URL (optional)</span>
                <input
                  value={form.evidenceUrl}
                  onChange={(event) => setField('evidenceUrl', event.target.value)}
                  placeholder="https://..."
                  aria-label="License evidence URL"
                  maxLength={2048}
                />
              </label>
            </div>
            <label className="form-field">
              <span>Wanted variants (optional, comma separated)</span>
              <input
                value={form.variants}
                onChange={(event) => setField('variants', event.target.value)}
                placeholder="Q4_K_M, Q8_0"
                aria-label="Wanted variants"
              />
            </label>
            <label className="form-field">
              <span>Notes (optional, public)</span>
              <textarea
                value={form.notes}
                onChange={(event) => setField('notes', event.target.value)}
                rows={3}
                placeholder="Why this model would be useful"
                aria-label="Request notes"
                maxLength={2000}
              />
            </label>
            {formError && <p className="form-error" role="alert">{formError}</p>}
            <button type="submit" className="btn btn-primary" disabled={submitting}>
              {submitting ? 'Submitting…' : 'Submit request'}
            </button>
          </form>
        </section>
      </div>
    </div>
  );
}
