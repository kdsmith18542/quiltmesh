import { useEffect, useMemo, useRef, useState, type FormEvent } from 'react';
import { daemonApi, type ApiTrustLabels } from '../lib/daemon';
import { downloadChatExport } from '../lib/export';
import { detectSensitiveContent, sensitiveCategoryLabel } from '../lib/sensitive';
import { describeWaiting } from '../lib/sharedModels';
import type { ChatMessage, Model } from '../types';
import { Icon } from './Icons';
import { MemorySuggestions } from './MemorySuggestions';

interface ChatViewProps {
  model: Model | undefined;
  downloaded: boolean;
  /** Shown while a smaller draft model answers for a model still downloading. */
  draftNote?: string;
  messages: ChatMessage[];
  labels?: ApiTrustLabels;
  sharedMode?: boolean;
  /** The user turned memory on; only Local chats use it. */
  memoryOn?: boolean;
  /** Largest catalogue model that fits this PC, offered when Shared mode is full. */
  localFallback?: Model | null;
  /** Why Shared mode cannot run this model now, if it cannot. */
  unavailable?: string;
  streaming: boolean;
  onSend: (text: string) => void;
  /** A Shared message has been started. */
  onTyping?: () => void;
  onRetry?: (assistantId: string) => void;
  onUseLocal?: (modelId: string) => void;
  onOpenShare?: () => void;
  onStop: () => void;
  onClear: () => void;
  onOpenModel: (modelId: string) => void;
  onBrowse: () => void;
}

const READABILITY_LABELS: Record<string, string> = {
  'local-private': 'Local · private on this device',
  'shared-donor-readable': 'can read what you send',
  'operator-readable': 'operator-readable',
  'relay-only': 'relay-only',
  'attested-private': 'attested-private',
};

const PROVENANCE_LABELS: Record<string, string> = {
  none: 'Local',
  'ordinary-donor': 'Volunteer PCs',
  'project-boost': 'Project boost',
  'project-premium': 'Project premium',
  'project-relay': 'Project relay',
  'third-party-boost': 'Third-party boost',
  'third-party-premium': 'Third-party premium',
  'third-party-relay': 'Third-party relay',
};

export function trustLabelText(labels: ApiTrustLabels | undefined, sharedMode: boolean): string {
  if (!labels) return sharedMode ? 'Shared mode · helping PCs can read it' : 'Local · private on this device';
  const readability = READABILITY_LABELS[labels.contentReadability];
  if (!readability) return 'Trust label unavailable';
  if (labels.contentReadability === 'local-private') return readability;
  const parts = [PROVENANCE_LABELS[labels.operatorProvenance] ?? 'Unlabelled donor', readability];
  if (labels.verification.manifest === 'signed') parts.push('signed manifest');
  if (labels.verification.operatorRole) parts.push('operator role verified');
  if (labels.verification.spotCheck && labels.verification.spotCheck !== 'none') {
    parts.push(`spot-check ${labels.verification.spotCheck}`);
  }
  return parts.join(' · ');
}

const suggestions = [
  'Write a short birthday message',
  'Explain how sharing works',
  'Help me plan a simple weeknight dinner',
];

export function ChatView({ model, downloaded, draftNote, messages, labels, sharedMode = false, memoryOn = false, localFallback = null, unavailable, streaming, onSend, onTyping, onRetry, onUseLocal, onOpenShare, onStop, onClear, onOpenModel, onBrowse }: ChatViewProps) {
  const [draft, setDraft] = useState('');
  const [suggesting, setSuggesting] = useState(false);
  const [copiedId, setCopiedId] = useState<string | null>(null);
  const [exportNotice, setExportNotice] = useState<string | null>(null);
  const [reportingId, setReportingId] = useState<string | null>(null);
  const [reportReason, setReportReason] = useState('');
  const [reportNote, setReportNote] = useState('');
  const [reportError, setReportError] = useState<string | null>(null);
  const [reportSending, setReportSending] = useState(false);
  const [reportedIds, setReportedIds] = useState<Set<string>>(new Set());
  const bottomRef = useRef<HTMLDivElement | null>(null);
  const sensitive = useMemo(() => detectSensitiveContent(draft), [draft]);
  const typing = useRef(false);

  // Once for each message, when it is first typed and no reply is running.
  useEffect(() => {
    if (!draft.trim()) typing.current = false;
    else if (sharedMode && !streaming && !typing.current) {
      typing.current = true;
      onTyping?.();
    }
  }, [draft, sharedMode, streaming, onTyping]);

  useEffect(() => {
    bottomRef.current?.scrollIntoView?.({ behavior: 'smooth', block: 'end' });
  }, [messages]);

  useEffect(() => {
    setReportingId(null);
    setReportError(null);
    setReportSending(false);
  }, [model?.id]);

  if (!model) {
    return (
      <div className="page">
        <div className="empty-card">
          <div className="empty-icon"><Icon name="chat" size={22} /></div>
          <h2>Pick a model to chat with</h2>
          <p>Download a model first, then it runs privately on this PC.</p>
          <button type="button" className="btn btn-primary" onClick={onBrowse}>Browse models</button>
        </div>
      </div>
    );
  }

  if (!downloaded && !sharedMode) {
    return (
      <div className="page">
        <div className="empty-card">
          <div className="empty-icon"><Icon name="download" size={22} /></div>
          <h2>{model.name} isn’t on this PC yet</h2>
          <p>Get it once and it opens straight into a private chat on this computer.</p>
          <button type="button" className="btn btn-primary" onClick={() => onOpenModel(model.id)}>
            View model <Icon name="arrow-right" size={16} />
          </button>
        </div>
      </div>
    );
  }

  const submit = () => {
    const text = draft.trim();
    if (!text || streaming) return;
    onSend(text);
    setDraft('');
  };

  const copyMessage = async (message: ChatMessage) => {
    try {
      await navigator.clipboard.writeText(message.content);
      setCopiedId(message.id);
      window.setTimeout(() => setCopiedId((current) => (current === message.id ? null : current)), 1500);
    } catch {
      setCopiedId(null);
    }
  };

  const openReportForm = (id: string) => {
    setReportingId(id);
    setReportReason('');
    setReportNote('');
    setReportError(null);
  };

  const submitReport = async (event: FormEvent, messageId: string) => {
    event.preventDefault();
    setReportError(null);
    const reason = reportReason.trim();
    if (!reason) {
      setReportError('Choose a reason before sending the report.');
      return;
    }
    if (!model) return;
    setReportSending(true);
    try {
      await daemonApi.reportSharedAnswer(model.id, { reason, note: reportNote.trim() });
      setReportingId(null);
      setReportedIds((prev) => new Set(prev).add(messageId));
    } catch (err) {
      setReportError(err instanceof Error ? err.message : String(err));
    } finally {
      setReportSending(false);
    }
  };

  const trustLabel = trustLabelText(labels, sharedMode);

  const exportChat = () => {
    if (messages.length === 0) return;
    const confirmed = typeof window.confirm !== 'function' || window.confirm(
      'Download this conversation as a file? The exported file will contain your prompts and replies. Store it somewhere safe.',
    );
    if (!confirmed) return;
    try {
      downloadChatExport({
        modelName: model.name,
        modelVariant: model.variant,
        trustLabel,
        messages,
      });
      setExportNotice('Downloaded a local export file. This conversation is still memory-only in the app.');
    } catch {
      setExportNotice('File export is not available in this environment.');
    }
  };

  const sensitiveNotice = sensitive.length > 0
    ? sharedMode
      ? `This message looks like it may contain ${sensitiveCategoryLabel(sensitive)}. Shared mode donors can read prompts; detected personal details are masked locally, but use Local inference or private network mode for sensitive details.`
      : `This message looks like it may contain ${sensitiveCategoryLabel(sensitive)}. Local inference keeps it on this PC; use private network mode for attested Shared use.`
    : null;

  return (
    <div className="chat-page">
      <header className="chat-head">
        <div className="chat-model">
          <div className={`model-avatar avatar-${model.id.length % 4}`} aria-hidden="true">
            {model.family.slice(0, 2).toUpperCase()}
          </div>
          <div>
            <h1>{model.name}</h1>
            <span className="muted-text">{model.variant}</span>
          </div>
        </div>
        <div className="chat-badges">
          <span className="pill pill-verified"><Icon name="shield" size={13} /> {trustLabel}</span>
          {memoryOn && !sharedMode && (
            <button
              type="button"
              className="btn btn-ghost btn-sm"
              onClick={() => setSuggesting(true)}
              disabled={messages.length === 0 || streaming || suggesting}
              title="Ask the model on this PC for facts worth remembering. You choose which to save."
            >
              <Icon name="memory" size={14} /> Suggest memories
            </button>
          )}
          <button
            type="button"
            className="btn btn-ghost btn-sm"
            onClick={exportChat}
            disabled={messages.length === 0 || streaming}
            aria-label="Export this conversation to a local file"
            title="Download this conversation to a file you choose (contains prompts and replies)"
          >
            <Icon name="download" size={14} /> Export
          </button>
          <button
            type="button"
            className="btn btn-ghost btn-sm"
            onClick={onClear}
            disabled={messages.length === 0 && !streaming}
            aria-label="New chat (clear this conversation from memory)"
          >
            <Icon name="trash" size={14} /> New chat
          </button>
        </div>
      </header>

      {draftNote && !sharedMode && (
        <div className="draft-note" role="status">
          <Icon name="download" size={14} /> {draftNote}
        </div>
      )}
      <div className="chat-scroll" aria-live="polite">
        {messages.length === 0 ? (
          <div className="chat-welcome">
            <div className="welcome-orb"><Icon name="sparkle" size={25} /></div>
            <h2>{unavailable ? `${model.name}: ${unavailable}` : `${model.name} is ready.`}</h2>
            <p>
              {sharedMode
                ? 'Only the PCs that help with a reply can read it. Personal details we detect are hidden from them.'
                : 'It runs on this computer. Nothing you type is sent anywhere. If the daemon cannot start the executor, the reason appears here in plain language.'}
            </p>
            <div className="suggestion-row">
              {suggestions.map((suggestion) => (
                <button
                  key={suggestion}
                  type="button"
                  className="suggestion-chip"
                  onClick={() => onSend(suggestion)}
                >
                  {suggestion}
                </button>
              ))}
            </div>
          </div>
        ) : (
          <div className="message-list">
            {messages.map((message) => (
              <div key={message.id} className={`message-row role-${message.role}`}>
                {message.role === 'assistant' && (
                  <div className="assistant-mark" aria-hidden="true">Q</div>
                )}
                <div className={`message-bubble${message.streaming ? ' is-streaming' : ''}`}>
                  {message.role === 'assistant' && message.streaming && (sharedMode || message.thinking || !message.content) && (
                    <span className="shared-chat-status" role="status">
                      {typeof message.waitingPosition === 'number' && message.waitingPosition > 0 ? (
                        <>
                          <span>{describeWaiting(message.waitingPosition)}</span>
                          <span className="shared-chat-wait-note"> · Retrying automatically while you wait.</span>
                        </>
                      ) : message.thinking ? (
                        'Thinking…'
                      ) : !sharedMode ? (
                        'Reading your message…'
                      ) : (
                        'Connecting to donors…'
                      )}
                    </span>
                  )}
                  <p>{message.content}</p>
                  {message.memories && message.memories.length > 0 && (
                    <details className="used-memories">
                      <summary>
                        Used {message.memories.length} {message.memories.length === 1 ? 'memory' : 'memories'}
                      </summary>
                      <ul>
                        {message.memories.map((memory) => <li key={memory}>{memory}</li>)}
                      </ul>
                    </details>
                  )}
                  {message.role === 'assistant' && message.projectServers && (
                    <span className="shared-project-label">helped by project servers</span>
                  )}
                  {message.role === 'assistant' && message.error && (
                    <div className="shared-chat-error" role="alert">
                      <span>{message.error}</span>
                      <div className="shared-chat-error-actions">
                        {message.errorCode === 'full' && localFallback && onUseLocal && (
                          <button
                            type="button"
                            className="btn btn-secondary btn-sm"
                            onClick={() => onUseLocal(localFallback.id)}
                          >
                            Use {localFallback.name} in Local mode
                          </button>
                        )}
                        {(message.errorCode === 'full' || message.errorCode === 'no_route') && onOpenShare && (
                          <button
                            type="button"
                            className="btn btn-secondary btn-sm"
                            onClick={onOpenShare}
                          >
                            Open Share &amp; donate
                          </button>
                        )}
                      </div>
                    </div>
                  )}
                  {message.role === 'assistant' && !message.streaming && message.retryable && onRetry && (
                    <button
                      type="button"
                      className="btn btn-secondary btn-sm shared-retry-btn"
                      onClick={() => onRetry(message.id)}
                    >
                      Try again
                    </button>
                  )}
                  {message.role === 'assistant' && message.shortened && !message.error && (
                    <span className="answered-by">Long chat: the oldest messages were left out.</span>
                  )}
                  {message.role === 'assistant' && message.answeredByDraft && (
                    <span className="answered-by">Answered by {message.answeredByDraft} (smaller draft model)</span>
                  )}
                  {message.role === 'assistant' && sharedMode && !message.streaming && message.content && (
                    <div className="shared-report">
                      {reportedIds.has(message.id) ? (
                        <span className="shared-report-sent" role="status">Report sent to maintainers</span>
                      ) : (
                        <button
                          type="button"
                          className="shared-report-toggle"
                          onClick={() => openReportForm(message.id)}
                          aria-label={`Report this answer from ${model.name}`}
                          aria-expanded={reportingId === message.id}
                        >
                          Report abuse
                        </button>
                      )}
                      {reportingId === message.id && (
                        <form className="shared-report-form" onSubmit={(event) => void submitReport(event, message.id)}>
                          <label>
                            <span>What is wrong with this answer?</span>
                            <select
                              value={reportReason}
                              onChange={(event) => setReportReason(event.target.value)}
                              aria-label={`Report reason for ${model.name}`}
                              required
                            >
                              <option value="">Choose a reason</option>
                              <option>Sexual content involving minors</option>
                              <option>Illegal or dangerous content</option>
                              <option>Harassment or hate</option>
                              <option>Copyright or license concern</option>
                              <option>Other</option>
                            </select>
                          </label>
                          <label>
                            <span>Optional note for maintainers (do not include the prompt, reply or personal data)</span>
                            <textarea
                              value={reportNote}
                              onChange={(event) => setReportNote(event.target.value)}
                              rows={2}
                              maxLength={1000}
                              aria-label={`Report note for ${model.name}`}
                            />
                          </label>
                          {reportError && <p className="form-error" role="alert">{reportError}</p>}
                          <div className="shared-report-actions">
                            <button type="submit" className="btn btn-secondary btn-sm" disabled={reportSending}>
                              {reportSending ? 'Sending…' : 'Send report'}
                            </button>
                            <button
                              type="button"
                              className="btn btn-ghost btn-sm"
                              onClick={() => setReportingId(null)}
                              disabled={reportSending}
                            >
                              Cancel
                            </button>
                          </div>
                        </form>
                      )}
                    </div>
                  )}
                  {message.role === 'assistant' && !message.streaming && message.content && reportingId !== message.id && (
                    <button
                      type="button"
                      className="copy-btn"
                      onClick={() => void copyMessage(message)}
                      aria-label="Copy response"
                    >
                      <Icon name={copiedId === message.id ? 'check' : 'copy'} size={14} />
                      {copiedId === message.id ? 'Copied' : 'Copy'}
                    </button>
                  )}
                </div>
              </div>
            ))}
            <div ref={bottomRef} />
          </div>
        )}
      </div>

      <div className="composer-wrap">
        {suggesting && memoryOn && !sharedMode && (
          <MemorySuggestions modelId={model.id} messages={messages} onClose={() => setSuggesting(false)} />
        )}
        <form
          className="composer"
          onSubmit={(event) => {
            event.preventDefault();
            submit();
          }}
        >
          <textarea
            value={draft}
            onChange={(event) => setDraft(event.target.value)}
            onKeyDown={(event) => {
              if (event.key === 'Enter' && !event.shiftKey) {
                event.preventDefault();
                submit();
              }
            }}
            rows={2}
            placeholder={`Message ${model.name}…`}
            aria-label={`Message ${model.name}`}
          />
          {streaming ? (
            <button type="button" className="btn btn-secondary send-btn" onClick={onStop}>
              <Icon name="pause" size={16} /> Stop
            </button>
          ) : (
            <button type="submit" className="btn btn-primary send-btn" disabled={!draft.trim()}>
              Send <Icon name="send" size={16} />
            </button>
          )}
        </form>
        {sensitiveNotice && (
          <div className="chat-sensitive-warning" role="status">
            <Icon name="shield" size={14} />
            <span>{sensitiveNotice}</span>
          </div>
        )}
        {exportNotice && (
          <p className="chat-export-notice" role="status">{exportNotice}</p>
        )}
        <p className="chat-fineprint">
          {sharedMode
            ? 'Only the PCs that help with a reply can read it. Quiltmesh never logs or stores your chats. New chat clears this one from memory.'
            : 'Replies stream from the local daemon. Prompts stay on this PC, are never logged, and this chat clears from memory when you close the app or start a new chat. Export only downloads a file when you ask.'}{memoryOn ? sharedMode ? ' Your saved memories are not used in Shared mode.' : ' Saved memories that fit are sent to the model on this PC with your messages.' : ''} Press Enter to send, Shift+Enter for a new line.
        </p>
      </div>
    </div>
  );
}
