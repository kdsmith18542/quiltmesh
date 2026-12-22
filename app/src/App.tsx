import { useCallback, useEffect, useMemo, useRef, useState } from 'react';
import { ChatView } from './components/ChatView';
import { Discover } from './components/Discover';
import { Downloads } from './components/Downloads';
import { EmbedView } from './components/EmbedView';
import { Icon } from './components/Icons';
import { ModelDetail } from './components/ModelDetail';
import { ModelRequests } from './components/ModelRequests';
import { Onboarding } from './components/Onboarding';
import { Settings } from './components/Settings';
import { ShareDonate } from './components/ShareDonate';
import { Sidebar } from './components/Sidebar';
import {
  daemonApi,
  type ApiChatMessage,
  type ApiDonationSettings,
  type ApiModel,
  type ApiStatus,
  type ApiTrustLabels,
} from './lib/daemon';
import { envelopeForSettings, requestNativeGovernorApproval, requiresNativeApproval } from './lib/governor';
import { createPlaceholderVault, type PlaceholderVault } from './lib/placeholder';
import { applyAppearance, loadAppearance, saveAppearance } from './lib/theme';
import type { Appearance, ChatMessage, DownloadJob, Model, View } from './types';

const STORAGE_ONBOARDED = 'qm.preview.onboarded';

const defaultSettings: ApiDonationSettings = {
  sharedMode: false,
  seeding: false,
  storageCache: false,
  cpu: false,
  gpu: false,
  sharePct: 0,
  uploadCapPct: 10,
  downCapPct: 10,
  diskCapGb: 50,
  idleOnly: true,
  paused: false,
};

function loadOnboarded(): boolean {
  try {
    return window.localStorage.getItem(STORAGE_ONBOARDED) === '1';
  } catch {
    return false;
  }
}

function errorMessage(err: unknown): string {
  if (err instanceof Error) return err.message;
  return String(err);
}

export default function App() {
  const [onboarded, setOnboarded] = useState(loadOnboarded);
  const [loading, setLoading] = useState(true);
  const [bootError, setBootError] = useState<string | null>(null);
  const [models, setModels] = useState<ApiModel[]>([]);
  const [status, setStatus] = useState<ApiStatus | null>(null);
  const [settings, setSettings] = useState<ApiDonationSettings>(defaultSettings);
  const [view, setView] = useState<View>({ name: 'discover' });
  const [sessions, setSessions] = useState<Record<string, ChatMessage[]>>({});
  const [trustLabels, setTrustLabels] = useState<Record<string, ApiTrustLabels>>({});
  const [streamingModel, setStreamingModel] = useState<string | null>(null);
  const [pendingChatModel, setPendingChatModel] = useState<string | null>(null);
  const [chatEpoch, setChatEpoch] = useState(0);
  const [notice, setNotice] = useState<string | null>(null);
  const [appearance, setAppearance] = useState<Appearance>(() => loadAppearance());
  const abortRef = useRef<Map<string, AbortController>>(new Map());
  const placeholderVaults = useRef<Map<string, PlaceholderVault>>(new Map());

  useEffect(() => {
    applyAppearance(appearance);
    saveAppearance(appearance);
    if (appearance !== 'system') return;
    const mq = window.matchMedia('(prefers-color-scheme: dark)');
    const onChange = () => applyAppearance('system');
    mq.addEventListener('change', onChange);
    return () => mq.removeEventListener('change', onChange);
  }, [appearance]);

  const load = useCallback(async (showLoading: boolean) => {
    if (showLoading) setLoading(true);
    try {
      const [catalog, apiStatus, apiSettings] = await Promise.all([
        daemonApi.catalog(),
        daemonApi.status(),
        daemonApi.settings(),
      ]);
      setModels(catalog);
      setStatus(apiStatus);
      setSettings(apiSettings);
      setBootError(null);
    } catch (err) {
      const message = errorMessage(err);
      if (showLoading) setBootError(message);
      else setNotice(message);
    } finally {
      if (showLoading) setLoading(false);
    }
  }, []);

  const refresh = useCallback(async () => {
    try {
      const [catalog, apiStatus] = await Promise.all([daemonApi.catalog(), daemonApi.status()]);
      setModels(catalog);
      setStatus(apiStatus);
    } catch (err) {
      setNotice(errorMessage(err));
    }
  }, []);

  useEffect(() => {
    void load(true);
  }, [load]);

  const redeemPortable = useCallback(async () => {
    try {
      const outcome = await daemonApi.redeemPortable();
      await refresh();
      setNotice(
        `Portable receipts redeemed: ${outcome.redeemedCount} receipt${outcome.redeemedCount === 1 ? '' : 's'}, ${outcome.result.credited.toFixed(2)} credit`,
      );
    } catch (err) {
      setNotice(errorMessage(err));
    }
  }, [refresh]);

  useEffect(() => {
    return () => {
      abortRef.current.forEach((controller) => controller.abort());
      abortRef.current.clear();
      placeholderVaults.current.forEach((vault) => vault.clear());
      placeholderVaults.current.clear();
    };
  }, []);

  const hasActiveDownload = models.some((model) => model.job?.status === 'downloading');
  useEffect(() => {
    if (!hasActiveDownload) return;
    const timer = window.setInterval(() => {
      void refresh();
    }, 600);
    return () => window.clearInterval(timer);
  }, [hasActiveDownload, refresh]);

  useEffect(() => {
    if (view.name !== 'share') return;
    const timer = window.setInterval(() => {
      void refresh();
    }, 2000);
    return () => window.clearInterval(timer);
  }, [view.name, refresh]);

  useEffect(() => {
    if (!pendingChatModel) return;
    const model = models.find((item) => item.id === pendingChatModel);
    if (!model) return;
    if (model.downloaded || model.draft?.ready) {
      setView({ name: 'chat', modelId: model.id });
      setPendingChatModel(null);
    } else if (model.job?.status === 'error') {
      setPendingChatModel(null);
    }
  }, [pendingChatModel, models]);

  const downloadedIds = useMemo(() => models.filter((m) => m.downloaded).map((m) => m.id), [models]);
  const jobs = useMemo(() => {
    const out: Record<string, DownloadJob> = {};
    for (const model of models) {
      if (model.job) out[model.id] = model.job;
    }
    return out;
  }, [models]);

  const featuredModel = useMemo(() => {
    if (view.name === 'model') return models.find((model) => model.id === view.id);
    if (view.name === 'chat' || view.name === 'embed') return models.find((model) => model.id === view.modelId);
    return undefined;
  }, [models, view]);

  const lastDownloaded = downloadedIds.length > 0 ? downloadedIds[downloadedIds.length - 1] : undefined;
  const sharedChatIds = useMemo(() => models.filter((m) => m.sharedReady).map((m) => m.id), [models]);
  const preferredChatModel = lastDownloaded ?? (settings.sharedMode ? sharedChatIds[sharedChatIds.length - 1] : undefined);
  const sharingState: 'off' | 'paused' | 'on' = !settings.sharedMode
    ? 'off'
    : settings.paused
      ? 'paused'
      : 'on';

  const navigate = (next: View) => {
    if (next.name === 'chat' && !next.modelId) {
      setView(preferredChatModel ? { name: 'chat', modelId: preferredChatModel } : { name: 'discover' });
      return;
    }
    setView(next);
  };

  const placeholderVaultFor = (modelId: string): PlaceholderVault => {
    let vault = placeholderVaults.current.get(modelId);
    if (!vault) {
      vault = createPlaceholderVault();
      placeholderVaults.current.set(modelId, vault);
    }
    return vault;
  };

  const clearPlaceholderVault = (modelId: string) => {
    const vault = placeholderVaults.current.get(modelId);
    vault?.clear();
    placeholderVaults.current.delete(modelId);
  };

  const clearAllPlaceholderVaults = () => {
    placeholderVaults.current.forEach((vault) => vault.clear());
    placeholderVaults.current.clear();
  };

  const finishOnboarding = () => {
    setOnboarded(true);
    try {
      window.localStorage.setItem(STORAGE_ONBOARDED, '1');
    } catch {
      // ignore
    }
  };

  const showNotice = (err: unknown) => setNotice(errorMessage(err));

  const startDownload = async (model: Model) => {
    const apiModel = models.find((item) => item.id === model.id);
    if (!apiModel) return;
    if (apiModel.downloaded || apiModel.job?.status === 'done') {
      setView({ name: 'chat', modelId: model.id });
      return;
    }
    setPendingChatModel(model.id);
    try {
      await daemonApi.startDownload(model.id);
      await refresh();
    } catch (err) {
      setPendingChatModel(null);
      showNotice(err);
    }
  };

  const pauseDownload = async (modelId: string) => {
    try {
      await daemonApi.pauseDownload(modelId);
      await refresh();
    } catch (err) {
      showNotice(err);
    }
  };

  const resumeDownload = async (modelId: string) => {
    try {
      setPendingChatModel(modelId);
      await daemonApi.startDownload(modelId);
      await refresh();
    } catch (err) {
      setPendingChatModel(null);
      showNotice(err);
    }
  };

  const cancelDownload = async (modelId: string) => {
    try {
      await daemonApi.cancelDownload(modelId);
      setPendingChatModel((current) => (current === modelId ? null : current));
      await refresh();
    } catch (err) {
      showNotice(err);
    }
  };

  const removeModel = async (modelId: string) => {
    try {
      await daemonApi.removeModel(modelId);
      clearPlaceholderVault(modelId);
      setSessions((prev) => {
        const next = { ...prev };
        delete next[modelId];
        return next;
      });
      if (view.name === 'chat' && view.modelId === modelId) setView({ name: 'downloads' });
      if (view.name === 'model' && view.id === modelId) setView({ name: 'discover' });
      await refresh();
    } catch (err) {
      showNotice(err);
    }
  };

  const changeSettings = async (next: ApiDonationSettings) => {
    try {
      if (requiresNativeApproval(settings, next)) {
        const currentEnvelope = await daemonApi.governor();
        const device = status?.device;
        const desiredEnvelope = envelopeForSettings(currentEnvelope, next, device
          ? { ramBytes: device.ramTotalBytes, vramBytes: device.vramGb * 1024 ** 3 }
          : undefined);
        await requestNativeGovernorApproval(desiredEnvelope);
        // Native approval updated the persisted envelope. Sync the legacy
        // settings view (e.g. local pause flag) and refresh the UI.
        let saved: ApiDonationSettings;
        try {
          saved = await daemonApi.updateSettings(next);
        } catch {
          saved = await daemonApi.settings();
        }
        setSettings(saved);
        if (!saved.sharedMode) clearAllPlaceholderVaults();
        setStatus((current) =>
          current ? { ...current, sharing: saved, mode: saved.sharedMode ? 'shared' : 'local' } : current,
        );
        setNotice('Native approval granted. Shared mode settings updated.');
        return;
      }
      const saved = await daemonApi.updateSettings(next);
      setSettings(saved);
      if (!saved.sharedMode) clearAllPlaceholderVaults();
      setStatus((current) =>
        current ? { ...current, sharing: saved, mode: saved.sharedMode ? 'shared' : 'local' } : current,
      );
    } catch (err) {
      showNotice(err);
      try {
        setSettings(await daemonApi.settings());
      } catch {
        // leave current UI state
      }
    }
  };

  const sendMessage = (modelId: string, text: string) => {
    const model = models.find((item) => item.id === modelId);
    const useShared = settings.sharedMode && Boolean(model?.sharedReady);
    const existing = sessions[modelId] ?? [];
    const apiMessages: ApiChatMessage[] = [
      ...existing
        .filter((message) => message.content.trim().length > 0)
        .map((message) => ({ role: message.role, content: message.content })),
      { role: 'user', content: text },
    ];
    const userMessage: ChatMessage = { id: crypto.randomUUID(), role: 'user', content: text };
    const assistantId = crypto.randomUUID();
    setSessions((prev) => ({
      ...prev,
      [modelId]: [
        ...(prev[modelId] ?? []),
        userMessage,
        { id: assistantId, role: 'assistant', content: '', streaming: true },
      ],
    }));
    setStreamingModel(modelId);
    const controller = new AbortController();
    abortRef.current.set(modelId, controller);

    const appendDelta = (delta: string) => {
      setSessions((prev) => ({
        ...prev,
        [modelId]: (prev[modelId] ?? []).map((message) =>
          message.id === assistantId ? { ...message, content: message.content + delta } : message,
        ),
      }));
    };
    const finishCompleted = (content?: string) => {
      setSessions((prev) => {
        if (!prev[modelId]) return prev;
        return {
          ...prev,
          [modelId]: prev[modelId].map((message) =>
            message.id === assistantId
              ? {
                  ...message,
                  streaming: false,
                  content: content !== undefined
                    ? (content || 'The model returned an empty reply.')
                    : (message.content || 'The model returned an empty reply.'),
                }
              : message,
          ),
        };
      });
    };
    const finishAborted = () => {
      setSessions((prev) => {
        if (!prev[modelId]) return prev;
        return {
          ...prev,
          [modelId]: prev[modelId].map((message) =>
            message.id === assistantId ? { ...message, streaming: false } : message,
          ),
        };
      });
    };
    const finishError = (err: unknown) => {
      const msg = errorMessage(err);
      setSessions((prev) => {
        if (!prev[modelId]) return prev;
        return {
          ...prev,
          [modelId]: prev[modelId].map((message) =>
            message.id === assistantId
              ? {
                  ...message,
                  streaming: false,
                  content: message.content
                    ? `${message.content}\n\n[Stopped: ${msg}]`
                    : `Could not complete the reply: ${msg}`,
                }
              : message,
          ),
        };
      });
      setNotice(msg);
    };
    const finalize = () => {
      if (abortRef.current.get(modelId) === controller) abortRef.current.delete(modelId);
      setStreamingModel((current) => (current === modelId ? null : current));
    };

    if (useShared) {
      const vault = placeholderVaultFor(modelId);
      const protectedMessages = apiMessages.map((message) => ({
        role: message.role,
        content: vault.protect(message.content),
      }));
      daemonApi
        .sharedChat(modelId, protectedMessages, controller.signal)
        .then((result) => {
          if (result.labels) {
            setTrustLabels((prev) => ({ ...prev, [modelId]: result.labels as ApiTrustLabels }));
          }
          const restored = vault.restore(typeof result.reply === 'string' ? result.reply : '');
          finishCompleted(restored);
        })
        .catch((err: unknown) => {
          if (controller.signal.aborted) {
            finishAborted();
            return;
          }
          finishError(err);
        })
        .finally(finalize);
      return;
    }

    daemonApi
      .chat(
        modelId,
        apiMessages,
        appendDelta,
        controller.signal,
        (labels) => setTrustLabels((prev) => ({ ...prev, [modelId]: labels })),
        (answeredBy) => {
          if (!answeredBy.draft) return;
          setSessions((prev) => ({
            ...prev,
            [modelId]: (prev[modelId] ?? []).map((message) =>
              message.id === assistantId
                ? { ...message, answeredByDraft: answeredBy.name || answeredBy.modelId }
                : message,
            ),
          }));
        },
      )
      .then(() => finishCompleted())
      .catch((err: unknown) => {
        if (controller.signal.aborted) {
          finishAborted();
          return;
        }
        finishError(err);
      })
      .finally(finalize);
  };

  const stopStreaming = (modelId: string) => {
    abortRef.current.get(modelId)?.abort();
  };

  const clearChat = (modelId: string) => {
    const controller = abortRef.current.get(modelId);
    if (controller) {
      abortRef.current.delete(modelId);
      controller.abort();
    }
    setSessions((prev) => {
      if (!prev[modelId]) return prev;
      const next = { ...prev };
      delete next[modelId];
      return next;
    });
    setTrustLabels((prev) => {
      if (!prev[modelId]) return prev;
      const next = { ...prev };
      delete next[modelId];
      return next;
    });
    clearPlaceholderVault(modelId);
    setStreamingModel((current) => (current === modelId ? null : current));
    setPendingChatModel((current) => (current === modelId ? null : current));
    // Remount the chat view so the local draft/copy state is wiped too.
    setChatEpoch((n) => n + 1);
  };

  if (loading) {
    return (
      <div className="boot-screen">
        <div className="boot-card">
          <div className="boot-mark" aria-hidden="true">
            <span className="brand-tile tile-a" />
            <span className="brand-tile tile-b" />
            <span className="brand-tile tile-c" />
            <span className="brand-tile tile-d" />
          </div>
          <h1>Starting Quiltmesh…</h1>
          <p>Looking for the local daemon.</p>
        </div>
      </div>
    );
  }

  if (bootError) {
    return (
      <div className="boot-screen">
        <div className="boot-card">
          <div className="boot-mark" aria-hidden="true">
            <span className="brand-tile tile-a" />
            <span className="brand-tile tile-b" />
            <span className="brand-tile tile-c" />
            <span className="brand-tile tile-d" />
          </div>
          <h1>Quiltmesh can’t reach its daemon</h1>
          <p>{bootError}</p>
          <p className="boot-hint">
            Start <code>qm-daemon</code> and try again. The UI never starts inference or downloads on its own.
          </p>
          <button type="button" className="btn btn-primary btn-lg" onClick={() => void load(true)}>
            Try again
          </button>
        </div>
      </div>
    );
  }

  if (!onboarded) {
    return <Onboarding onFinish={finishOnboarding} />;
  }

  const activeDownloadCount = models.filter(
    (model) => model.job?.status === 'downloading' || model.job?.status === 'paused' || model.job?.status === 'queued',
  ).length;
  const draftReady = models.some((model) => !model.downloaded && model.draft?.ready);
  const hasChatModel = downloadedIds.length > 0 || draftReady || (settings.sharedMode && sharedChatIds.length > 0);
  const draftNote = (() => {
    const m = featuredModel;
    if (!m || m.downloaded || !m.draft?.ready) return undefined;
    const pct = m.job && m.job.status === 'downloading' ? ` (${Math.round(m.job.progress)}%)` : '';
    return `Answering with ${m.draft.name || 'a smaller draft model'} while ${m.name} downloads${pct}. Replies switch to ${m.name} on their own when it is ready.`;
  })();
  const chatUsesShared = settings.sharedMode && Boolean(featuredModel?.sharedReady);

  return (
    <div className="app-shell">
      <Sidebar
        view={view}
        onNavigate={navigate}
        activeDownloads={activeDownloadCount}
        hasLocalModel={hasChatModel}
        sharingState={sharingState}
      />
      <main className="main">
        {view.name === 'discover' && (
          <Discover
            models={models}
            downloadedIds={downloadedIds}
            jobs={jobs}
            device={status?.device ?? null}
            onOpenModel={(id) => setView({ name: 'model', id })}
            onOpenChat={(id) => setView({ name: 'chat', modelId: id })}
            onOpenEmbed={(id) => setView({ name: 'embed', modelId: id })}
            sharedMode={settings.sharedMode}
          />
        )}
        {view.name === 'model' &&
          (featuredModel ? (
            <ModelDetail
              model={featuredModel}
              downloaded={featuredModel.downloaded}
              job={featuredModel.job}
              draftReadyName={featuredModel.draft?.ready ? featuredModel.draft.name || featuredModel.draft.modelId : undefined}
              onBack={() => setView({ name: 'discover' })}
              onGetAndRun={(model) => void startDownload(model)}
              onOpenChat={(id) => setView({ name: 'chat', modelId: id })}
              onOpenEmbed={(id) => setView({ name: 'embed', modelId: id })}
              onOpenDownloads={() => setView({ name: 'downloads' })}
              sharedMode={settings.sharedMode}
              device={status?.device ?? null}
            />
          ) : (
            <div className="page">
              <div className="empty-card">
                <div className="empty-icon"><Icon name="info" size={22} /></div>
                <h2>Model not found</h2>
                <button type="button" className="btn btn-primary" onClick={() => setView({ name: 'discover' })}>
                  Back to Discover
                </button>
              </div>
            </div>
          ))}
        {view.name === 'requests' && <ModelRequests />}
        {view.name === 'downloads' && (
          <Downloads
            models={models}
            jobs={jobs}
            downloadedIds={downloadedIds}
            onOpenChat={(id) => setView({ name: 'chat', modelId: id })}
            onOpenModel={(id) => setView({ name: 'model', id })}
            onPause={(id) => void pauseDownload(id)}
            onResume={(id) => void resumeDownload(id)}
            onCancel={(id) => void cancelDownload(id)}
            onRemove={(id) => void removeModel(id)}
            onBrowse={() => setView({ name: 'discover' })}
            device={status?.device ?? null}
          />
        )}
        {view.name === 'chat' && (
          <ChatView
            key={`${featuredModel?.id ?? 'none'}:${chatEpoch}`}
            model={featuredModel}
            downloaded={(featuredModel?.downloaded ?? false) || Boolean(featuredModel?.draft?.ready)}
            draftNote={draftNote}
            messages={featuredModel ? sessions[featuredModel.id] ?? [] : []}
            labels={featuredModel ? trustLabels[featuredModel.id] : undefined}
            sharedMode={chatUsesShared}
            streaming={featuredModel ? streamingModel === featuredModel.id : false}
            onSend={(text) => {
              if (featuredModel) sendMessage(featuredModel.id, text);
            }}
            onStop={() => {
              if (featuredModel) stopStreaming(featuredModel.id);
            }}
            onClear={() => {
              if (featuredModel) clearChat(featuredModel.id);
            }}
            onOpenModel={(id) => setView({ name: 'model', id })}
            onBrowse={() => setView({ name: 'discover' })}
          />
        )}
        {view.name === 'embed' && featuredModel && (
          <EmbedView
            model={featuredModel}
            sharedMode={settings.sharedMode}
            onBack={() => setView({ name: 'model', id: featuredModel.id })}
          />
        )}
        {view.name === 'share' && (
          <ShareDonate
            settings={settings}
            upload={status ? { month: status.uploadMonth, bytes: status.uploadBytes, capBytes: status.uploadCapBytes } : null}
            idle={status?.idle}
            power={status?.power}
            sandbox={status?.sandbox}
            governor={status?.governor}
            activity={status?.activity}
            device={status?.device}
            downloadBytes={status?.downloadBytes}
            cache={status?.cache}
            reciprocity={status?.reciprocity}
            portable={status?.portable}
            seedStatus={status?.seedStatus}
            onRedeemPortable={redeemPortable}
            onChange={(next) => void changeSettings(next)}
          />
        )}
        {view.name === 'settings' && (
          <Settings
            device={status?.device ?? null}
            appearance={appearance}
            onAppearanceChange={setAppearance}
            onReviewConsent={() => {
              setOnboarded(false);
              setView({ name: 'discover' });
            }}
            onReload={() => void load(false)}
          />
        )}

        {notice && (
          <div className="toast" role="alert">
            <span>{notice}</span>
            <button type="button" aria-label="Dismiss message" onClick={() => setNotice(null)}>
              <Icon name="x" size={15} />
            </button>
          </div>
        )}
      </main>
    </div>
  );
}
