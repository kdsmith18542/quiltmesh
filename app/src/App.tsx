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
import { UpdateNotice } from './components/UpdateNotice';
import { useUpdates } from './lib/updates';
import { ShareDonate } from './components/ShareDonate';
import { MemoryView } from './components/MemoryView';
import { Sidebar } from './components/Sidebar';
import {
  daemonApi,
  SharedChatError,
  type ApiCapacity,
  type ApiChatMessage,
  type ApiDonationSettings,
  type ApiModel,
  type ApiStatus,
  type ApiTrustLabels,
} from './lib/daemon';
import { envelopeForSettings, requestNativeGovernorApproval, requiresNativeApproval } from './lib/governor';
import { hasGraphicsCard } from './data/catalog';
import { createPlaceholderVault, type PlaceholderVault } from './lib/placeholder';
import { firstReady, loadWatched, saveWatched } from './lib/readyWatch';
import { capacityForModel, describeAvailability, describeSharedError, largestLocalFit } from './lib/sharedModels';
import { localMessages, sharedMessages } from './lib/memory';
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
  downCapPct: 50,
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
  const updates = useUpdates();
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
  const [capacity, setCapacity] = useState<ApiCapacity | null>(null);
  const [watched, setWatched] = useState<string[]>(loadWatched);
  const [forceLocal, setForceLocal] = useState<Record<string, boolean>>({});
  const [memoryOn, setMemoryOn] = useState(false);
  const [appearance, setAppearance] = useState<Appearance>(() => loadAppearance());
  const abortRef = useRef<Map<string, AbortController>>(new Map());
  // A random name for each open conversation, which lets donors keep it warm.
  const chatNames = useRef<Map<string, string>>(new Map());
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

  useEffect(() => {
    if (loading || bootError) return;
    // Without an answer chats go on without memories.
    daemonApi.memories().then((memories) => setMemoryOn(memories.enabled), () => setMemoryOn(false));
  }, [loading, bootError]);

  const measureLink = useCallback(async () => {
    try {
      const linkSpeed = await daemonApi.measureLink();
      setStatus((current) => (current ? { ...current, linkSpeed } : current));
    } catch (err) {
      setNotice(errorMessage(err));
    }
  }, []);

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

  const refreshCapacity = useCallback(async () => {
    if (!settings.sharedMode) {
      setCapacity(null);
      return;
    }
    try {
      setCapacity(await daemonApi.sharedCapacity());
    } catch {
      // Shared inference is off in public builds or the tracker is unreachable.
    }
  }, [settings.sharedMode]);

  useEffect(() => {
    void refreshCapacity();
    if (!settings.sharedMode) return;
    const timer = window.setInterval(() => {
      void refreshCapacity();
    }, 5000);
    return () => window.clearInterval(timer);
  }, [refreshCapacity, settings.sharedMode]);

  const watchModel = useCallback((id: string, on: boolean) => {
    setWatched((ids) => {
      const next = ids.filter((item) => item !== id);
      if (on) next.push(id);
      saveWatched(next);
      return next;
    });
  }, []);
  const readyId = settings.sharedMode ? firstReady(watched, capacity) : undefined;
  const readyModel = models.find((model) => model.id === readyId);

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
  const localFallback = useMemo(() => largestLocalFit(models, status?.device ?? null), [models, status?.device]);
  const sharedChatIds = useMemo(() => models.filter((m) => m.sharedReady && m.class !== 'embedding').map((m) => m.id), [models]);
  // Without a downloaded model, go on with the chat that is open, or else pick
  // one that can answer now or lacks the fewest donors.
  const donorsMissing = (id: string) => capacityForModel(id, capacity)?.needed ?? Infinity;
  const preferredSharedModel = sharedChatIds.find((id) => sessions[id]?.length)
    ?? sharedChatIds.find((id) => describeAvailability(capacityForModel(id, capacity)).ready)
    ?? sharedChatIds.reduce<string | undefined>(
      (best, id) => (best && donorsMissing(best) < donorsMissing(id) ? best : id), undefined);
  const preferredChatModel = lastDownloaded ?? (settings.sharedMode ? preferredSharedModel : undefined);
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

  const approvalOpen = useRef(false);
  const changeSettings = async (requested: ApiDonationSettings) => {
    // The open approval would overwrite a change made in the meantime.
    if (approvalOpen.current) {
      setNotice('Answer the open approval request first.');
      return;
    }
    const device = status?.device;
    // The share slider covers the processor and graphics card together, but a
    // PC without a usable card must not ask to share one or promise it in the
    // native confirmation.
    const gpuAvailable = !device || hasGraphicsCard(device) || Boolean(status?.governor?.resources?.available);
    const next = gpuAvailable ? requested : { ...requested, gpu: false };
    const asks = requiresNativeApproval(settings, next);
    approvalOpen.current = asks;
    try {
      if (asks) {
        const currentEnvelope = await daemonApi.governor();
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
        setNotice('Sharing settings saved.');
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
    } finally {
      if (asks) approvalOpen.current = false;
    }
  };

  /** Adds the memories that fit the last message and shows them with it. */
  const withMemories = async (modelId: string, history: ChatMessage[], signal: AbortSignal): Promise<ChatMessage[]> => {
    const last = history[history.length - 1];
    if (!memoryOn || last?.role !== 'user') return history;
    const sent = history.flatMap((message) => message.memories ?? []);
    let memories: string[];
    try {
      const picked = await daemonApi.pickMemories(last.content, sent, signal);
      memories = [...(last.memories ?? []), ...picked.map((memory) => memory.text)];
    } catch (err) {
      if (signal.aborted) throw err;
      return history;
    }
    if (memories.length === 0) return history;
    setSessions((prev) => (prev[modelId]
      ? { ...prev, [modelId]: prev[modelId].map((message) => (message.id === last.id ? { ...message, memories } : message)) }
      : prev));
    return [...history.slice(0, -1), { ...last, memories }];
  };

  const runAssistant = (
    modelId: string,
    model: ApiModel | undefined,
    history: ChatMessage[],
    assistantId: string,
  ) => {
    const useShared = settings.sharedMode && Boolean(model?.sharedReady) && !forceLocal[modelId];
    setStreamingModel(modelId);
    const controller = new AbortController();
    abortRef.current.set(modelId, controller);

    const updateAssistant = (
      patch: Partial<ChatMessage> | ((message: ChatMessage) => ChatMessage),
    ) => {
      setSessions((prev) => {
        if (!prev[modelId]) return prev;
        return {
          ...prev,
          [modelId]: prev[modelId].map((message) => {
            if (message.id !== assistantId) return message;
            return typeof patch === 'function' ? patch(message) : { ...message, ...patch };
          }),
        };
      });
    };
    const appendDelta = (delta: string) => {
      updateAssistant((message) => ({ ...message, content: message.content + delta, thinking: false }));
    };
    const emptyReply = (message: ChatMessage) =>
      message.thinking
        ? 'The model ran out of room while thinking, before it could answer. Try a shorter question.'
        : 'The model returned an empty reply.';
    const finishCompleted = (content?: string, projectServers = false) => {
      updateAssistant((message) => ({
        ...message,
        streaming: false,
        connecting: false,
        waitingPosition: undefined,
        projectServers: projectServers || message.projectServers,
        error: undefined,
        errorCode: undefined,
        needed: undefined,
        partial: false,
        retryable: false,
        content: content !== undefined
          ? (content || emptyReply(message))
          : (message.content || emptyReply(message)),
      }));
    };
    const finishAborted = () => {
      updateAssistant((message) => ({
        ...message,
        streaming: false,
        connecting: false,
        waitingPosition: undefined,
        partial: Boolean(message.content),
        retryable: Boolean(message.content) || Boolean(message.retryable),
      }));
    };
    const finishSharedError = (err: SharedChatError) => {
      updateAssistant((message) => ({
        ...message,
        streaming: false,
        connecting: false,
        waitingPosition: undefined,
        error: describeSharedError(err.code, err.needed, err.message),
        errorCode: err.code,
        needed: err.needed,
        partial: Boolean(message.content),
        retryable: true,
      }));
    };
    const finishError = (err: unknown) => {
      const msg = errorMessage(err);
      updateAssistant((message) => ({
        ...message,
        streaming: false,
        connecting: false,
        waitingPosition: undefined,
        content: message.content
          ? `${message.content}\n\n[Stopped: ${msg}]`
          : `Could not complete the reply: ${msg}`,
      }));
      setNotice(msg);
    };
    const finalize = () => {
      if (abortRef.current.get(modelId) === controller) abortRef.current.delete(modelId);
      setStreamingModel((current) => (current === modelId ? null : current));
    };

    if (useShared) {
      const vault = placeholderVaultFor(modelId);
      const protectedMessages = sharedMessages(history).map((message) => ({
        role: message.role,
        content: vault.protect(message.content),
      }));
      const chatName = chatNames.current.get(modelId) ?? crypto.randomUUID();
      chatNames.current.set(modelId, chatName);
      let rawReply = '';
      daemonApi
        .sharedChat(modelId, protectedMessages, controller.signal, {
          onLabels: (labels) => setTrustLabels((prev) => ({ ...prev, [modelId]: labels })),
          onWaiting: (position) => {
            if (position > 0) updateAssistant({ waitingPosition: position, connecting: false });
          },
          onConnecting: () => updateAssistant({ connecting: true, waitingPosition: undefined }),
          onThinking: () => updateAssistant({ thinking: true, waitingPosition: undefined }),
          onDelta: (delta) => {
            rawReply += delta;
            updateAssistant({ content: vault.restore(rawReply), thinking: false });
          },
        }, chatName)
        .then((result) => {
          if (result.labels) {
            setTrustLabels((prev) => ({ ...prev, [modelId]: result.labels as ApiTrustLabels }));
          }
          let restored: string | undefined;
          if (typeof result.reply === 'string') {
            rawReply = result.reply;
            restored = vault.restore(result.reply);
          } else if (rawReply) {
            restored = vault.restore(rawReply);
          }
          finishCompleted(restored, Boolean(result.projectServers));
        })
        .catch((err: unknown) => {
          if (controller.signal.aborted) {
            finishAborted();
            return;
          }
          if (err instanceof SharedChatError) {
            finishSharedError(err);
            return;
          }
          finishError(err);
        })
        .finally(finalize);
      return;
    }

    withMemories(modelId, history, controller.signal)
      .then((messages) =>
        daemonApi.chat(
          modelId,
          localMessages(messages),
          appendDelta,
          controller.signal,
          (labels) => setTrustLabels((prev) => ({ ...prev, [modelId]: labels })),
          (answeredBy) => {
            if (!answeredBy.draft) return;
            updateAssistant({ answeredByDraft: answeredBy.name || answeredBy.modelId });
          },
          () => updateAssistant({ thinking: true }),
          () => updateAssistant({ shortened: true }),
        ),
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

  const sendMessage = (modelId: string, text: string) => {
    const model = models.find((item) => item.id === modelId);
    const existing = sessions[modelId] ?? [];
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
    runAssistant(modelId, model, [...existing, userMessage], assistantId);
  };

  const retryMessage = (modelId: string, assistantId: string) => {
    const model = models.find((item) => item.id === modelId);
    const existing = sessions[modelId] ?? [];
    const assistantIndex = existing.findIndex((message) => message.id === assistantId);
    if (assistantIndex < 0) return;
    let userIndex = -1;
    for (let i = assistantIndex - 1; i >= 0; i -= 1) {
      if (existing[i].role === 'user') {
        userIndex = i;
        break;
      }
    }
    if (userIndex < 0) return;
    setSessions((prev) => ({
      ...prev,
      [modelId]: (prev[modelId] ?? []).map((message) =>
        message.id === assistantId
          ? { id: assistantId, role: 'assistant', content: '', streaming: true }
          : message,
      ),
    }));
    runAssistant(modelId, model, existing.slice(0, userIndex + 1), assistantId);
  };

  const useLocalModel = (modelId: string) => {
    const target = models.find((item) => item.id === modelId);
    if (!target) return;
    setForceLocal((prev) => ({ ...prev, [modelId]: true }));
    if (target.downloaded) {
      setView({ name: 'chat', modelId });
    } else {
      setView({ name: 'model', id: modelId });
    }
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
    chatNames.current.delete(modelId);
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
  const chatUsesShared = settings.sharedMode && Boolean(featuredModel?.sharedReady) && !(featuredModel && forceLocal[featuredModel.id]);
  const chatCapacity = chatUsesShared && featuredModel ? capacityForModel(featuredModel.id, capacity) : undefined;
  const chatAvailability = chatCapacity ? describeAvailability(chatCapacity) : undefined;
  const chatUnavailable = chatAvailability && !chatAvailability.ready ? chatAvailability.label.toLowerCase() : undefined;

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
        <UpdateNotice updates={updates} />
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
            capacity={capacity}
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
              capacity={capacity}
              watched={watched.includes(featuredModel.id)}
              onWatch={(on) => watchModel(featuredModel.id, on)}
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
            memoryOn={memoryOn}
            localFallback={chatUsesShared ? localFallback : null}
            unavailable={chatUnavailable}
            streaming={featuredModel ? streamingModel === featuredModel.id : false}
            onSend={(text) => {
              if (featuredModel) sendMessage(featuredModel.id, text);
            }}
            onRetry={(assistantId) => {
              if (featuredModel) retryMessage(featuredModel.id, assistantId);
            }}
            onUseLocal={useLocalModel}
            onOpenShare={() => setView({ name: 'share' })}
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
            key={featuredModel.id}
            model={featuredModel}
            downloaded={downloadedIds.includes(featuredModel.id)}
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
            linkSpeed={status?.linkSpeed}
            onMeasureLink={() => void measureLink()}
            cache={status?.cache}
            reciprocity={status?.reciprocity}
            portable={status?.portable}
            seedStatus={status?.seedStatus}
            help={status?.help}
            onRedeemPortable={redeemPortable}
            onChange={changeSettings}
          />
        )}
        {view.name === 'memory' && <MemoryView onEnabledChange={setMemoryOn} />}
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
            updates={updates}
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
        {readyModel && !notice && (
          <div className="toast" role="status">
            <span>{readyModel.name} is ready in Shared mode.</span>
            <button
              type="button"
              className="toast-action"
              onClick={() => {
                watchModel(readyModel.id, false);
                setView({ name: 'chat', modelId: readyModel.id });
              }}
            >
              Open chat
            </button>
            <button type="button" aria-label="Dismiss message" onClick={() => watchModel(readyModel.id, false)}>
              <Icon name="x" size={15} />
            </button>
          </div>
        )}
      </main>
    </div>
  );
}
