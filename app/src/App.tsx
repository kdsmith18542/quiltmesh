import { useEffect, useMemo, useRef, useState } from 'react';
import { ChatView } from './components/ChatView';
import { Discover } from './components/Discover';
import { Downloads } from './components/Downloads';
import { Icon } from './components/Icons';
import { ModelDetail } from './components/ModelDetail';
import { Onboarding } from './components/Onboarding';
import { Settings } from './components/Settings';
import { ShareDonate } from './components/ShareDonate';
import { Sidebar } from './components/Sidebar';
import { catalogue } from './data/catalog';
import type { ChatMessage, DonationSettings, DownloadJob, Model, View } from './types';

const STORAGE_ONBOARDED = 'qm.preview.onboarded';
const STORAGE_DOWNLOADED = 'qm.preview.downloaded';

const defaultDonation: DonationSettings = {
  seeding: false,
  storageCache: false,
  cpu: false,
  gpu: false,
  uploadCapPct: 10,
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

function loadDownloaded(): string[] {
  try {
    const raw = window.localStorage.getItem(STORAGE_DOWNLOADED);
    if (!raw) return [];
    const parsed: unknown = JSON.parse(raw);
    if (Array.isArray(parsed) && parsed.every((id) => typeof id === 'string' && catalogue.some((m) => m.id === id))) {
      return parsed;
    }
  } catch {
    // ignore corrupt prototype state
  }
  return [];
}

function makeJob(model: Model): DownloadJob {
  return {
    modelId: model.id,
    progress: 0,
    status: 'downloading',
    durationMs: Math.min(9000, Math.max(5000, 4500 + (model.sizeBytes / 1_000_000_000) * 900)),
    speedMbps: 180 + Math.round((model.sizeBytes / 1_000_000_000) * 24),
    peerShare: 62,
  };
}

function prototypeReply(input: string, modelName: string): string {
  const text = input.toLowerCase();
  if (text.includes('birthday')) {
    return 'Happy birthday! Wishing you a day full of good company, great food, and a year ahead with plenty of reasons to smile. Here’s to making today a memorable one!';
  }
  if (text.includes('sharing')) {
    return 'Sharing is completely optional and off by default. You choose whether to share models you already downloaded, and you can set a lower limit than the 10% ceiling or pause it anytime. Downloading and local chats stay free without donating.';
  }
  return `This is a simulated preview reply from ${modelName}. In the Phase 0 app, the real model will run on this PC and stream its answer here — nothing leaves your computer.`;
}

export default function App() {
  const [onboarded, setOnboarded] = useState(loadOnboarded);
  const [donation, setDonation] = useState<DonationSettings>(defaultDonation);
  const [downloadedIds, setDownloadedIds] = useState<string[]>(loadDownloaded);
  const [jobs, setJobs] = useState<Record<string, DownloadJob>>({});
  const [pendingChatModel, setPendingChatModel] = useState<string | null>(null);
  const [view, setView] = useState<View>({ name: 'discover' });
  const [sessions, setSessions] = useState<Record<string, ChatMessage[]>>({});
  const timersRef = useRef<Map<string, number>>(new Map());

  const activeDownloadCount = Object.values(jobs).filter((job) => job.status !== 'done').length;
  const hasActiveDownload = Object.values(jobs).some((job) => job.status === 'downloading');

  useEffect(() => {
    try {
      window.localStorage.setItem(STORAGE_DOWNLOADED, JSON.stringify(downloadedIds));
    } catch {
      // storage is optional for the prototype
    }
  }, [downloadedIds]);

  useEffect(() => {
    const timers = timersRef.current;
    return () => {
      timers.forEach((timer) => window.clearTimeout(timer));
      timers.clear();
    };
  }, []);

  useEffect(() => {
    if (!hasActiveDownload) return;
    const interval = window.setInterval(() => {
      setJobs((prev) => {
        let changed = false;
        const next = { ...prev };
        for (const [id, job] of Object.entries(next)) {
          if (job.status !== 'downloading') continue;
          const step = 100 / (job.durationMs / 350);
          const progress = Math.min(100, job.progress + step);
          next[id] = {
            ...job,
            progress,
            status: progress >= 100 ? 'done' : 'downloading',
          };
          changed = true;
        }
        return changed ? next : prev;
      });
    }, 350);
    return () => window.clearInterval(interval);
  }, [hasActiveDownload]);

  useEffect(() => {
    const newlyDone = Object.values(jobs).filter(
      (job) => job.status === 'done' && !downloadedIds.includes(job.modelId),
    );
    if (newlyDone.length === 0) return;
    setDownloadedIds((prev) => {
      const additions = newlyDone.map((job) => job.modelId).filter((id) => !prev.includes(id));
      return additions.length > 0 ? [...prev, ...additions] : prev;
    });
  }, [jobs, downloadedIds]);

  useEffect(() => {
    if (!pendingChatModel) return;
    const job = jobs[pendingChatModel];
    if (job?.status === 'done' && downloadedIds.includes(pendingChatModel)) {
      setView({ name: 'chat', modelId: pendingChatModel });
      setPendingChatModel(null);
    }
  }, [pendingChatModel, jobs, downloadedIds]);

  const lastDownloaded = downloadedIds.length > 0 ? downloadedIds[downloadedIds.length - 1] : undefined;
  const sharingState: 'off' | 'paused' | 'on' = donation.paused
    ? 'paused'
    : donation.seeding
      ? 'on'
      : 'off';

  const navigate = (next: View) => {
    if (next.name === 'chat' && !next.modelId) {
      setView(lastDownloaded ? { name: 'chat', modelId: lastDownloaded } : { name: 'discover' });
      return;
    }
    setView(next);
  };

  const finishOnboarding = (prefs: { seeding: boolean }) => {
    setDonation((current) => ({ ...current, seeding: prefs.seeding, paused: false }));
    setOnboarded(true);
    try {
      window.localStorage.setItem(STORAGE_ONBOARDED, '1');
    } catch {
      // ignore
    }
  };

  const startDownload = (model: Model) => {
    if (downloadedIds.includes(model.id)) {
      setView({ name: 'chat', modelId: model.id });
      return;
    }
    const existing = jobs[model.id];
    if (existing && existing.status !== 'done') {
      setView({ name: 'downloads' });
      return;
    }
    setJobs((prev) => ({ ...prev, [model.id]: makeJob(model) }));
    setPendingChatModel(model.id);
  };

  const pauseDownload = (modelId: string) => {
    setJobs((prev) => {
      const job = prev[modelId];
      if (!job || job.status !== 'downloading') return prev;
      return { ...prev, [modelId]: { ...job, status: 'paused' } };
    });
  };

  const resumeDownload = (modelId: string) => {
    setJobs((prev) => {
      const job = prev[modelId];
      if (!job || job.status !== 'paused') return prev;
      return { ...prev, [modelId]: { ...job, status: 'downloading' } };
    });
  };

  const cancelDownload = (modelId: string) => {
    setJobs((prev) => {
      const next = { ...prev };
      delete next[modelId];
      return next;
    });
    setPendingChatModel((current) => (current === modelId ? null : current));
  };

  const removeModel = (modelId: string) => {
    setDownloadedIds((prev) => prev.filter((id) => id !== modelId));
    setJobs((prev) => {
      const next = { ...prev };
      delete next[modelId];
      return next;
    });
    setSessions((prev) => {
      const next = { ...prev };
      delete next[modelId];
      return next;
    });
    setPendingChatModel((current) => (current === modelId ? null : current));
    if (view.name === 'chat' && view.modelId === modelId) setView({ name: 'downloads' });
    if (view.name === 'model' && view.id === modelId) setView({ name: 'discover' });
  };

  const ensureSessionKey = (modelId: string, existing: Record<string, ChatMessage[]>) =>
    existing[modelId] ?? [];

  const sendMessage = (modelId: string, text: string) => {
    const model = catalogue.find((item) => item.id === modelId);
    if (!model) return;
    const userMessage: ChatMessage = {
      id: crypto.randomUUID(),
      role: 'user',
      content: text,
    };
    const assistantId = crypto.randomUUID();
    const full = prototypeReply(text, model.name);
    const words = full.split(/(\s+)/).filter(Boolean);
    let cursor = 0;

    setSessions((prev) => ({
      ...prev,
      [modelId]: [
        ...ensureSessionKey(modelId, prev),
        userMessage,
        { id: assistantId, role: 'assistant', content: '', streaming: true },
      ],
    }));

    const tick = () => {
      cursor = Math.min(words.length, cursor + 2);
      const partial = words.slice(0, cursor).join('');
      const done = cursor >= words.length;
      setSessions((prev) => ({
        ...prev,
        [modelId]: (prev[modelId] ?? []).map((message) =>
          message.id === assistantId ? { ...message, content: partial, streaming: !done } : message,
        ),
      }));
      if (done) {
        timersRef.current.delete(assistantId);
      } else {
        timersRef.current.set(assistantId, window.setTimeout(tick, 45));
      }
    };
    timersRef.current.set(assistantId, window.setTimeout(tick, 220));
  };

  const stopStreaming = (modelId: string) => {
    const messages = sessions[modelId] ?? [];
    const streaming = [...messages].reverse().find((message) => message.streaming);
    if (!streaming) return;
    const timer = timersRef.current.get(streaming.id);
    if (timer) {
      window.clearTimeout(timer);
      timersRef.current.delete(streaming.id);
    }
    setSessions((prev) => ({
      ...prev,
      [modelId]: (prev[modelId] ?? []).map((message) =>
        message.id === streaming.id ? { ...message, streaming: false } : message,
      ),
    }));
  };

  const resetPreview = () => {
    timersRef.current.forEach((timer) => window.clearTimeout(timer));
    timersRef.current.clear();
    setDonation(defaultDonation);
    setDownloadedIds([]);
    setJobs({});
    setSessions({});
    setPendingChatModel(null);
    setView({ name: 'discover' });
    setOnboarded(false);
    try {
      window.localStorage.removeItem(STORAGE_ONBOARDED);
      window.localStorage.removeItem(STORAGE_DOWNLOADED);
    } catch {
      // ignore
    }
  };

  const featuredModel = useMemo(() => {
    if (view.name === 'model') return catalogue.find((model) => model.id === view.id);
    if (view.name === 'chat') return catalogue.find((model) => model.id === view.modelId);
    return undefined;
  }, [view]);

  if (!onboarded) {
    return <Onboarding initialSeeding={donation.seeding} onFinish={finishOnboarding} />;
  }

  return (
    <div className="app-shell">
      <Sidebar
        view={view}
        onNavigate={navigate}
        activeDownloads={activeDownloadCount}
        hasLocalModel={downloadedIds.length > 0}
        sharingState={sharingState}
      />
      <main className="main">
        {view.name === 'discover' && (
          <Discover
            models={catalogue}
            downloadedIds={downloadedIds}
            jobs={jobs}
            onOpenModel={(id) => setView({ name: 'model', id })}
            onOpenChat={(id) => setView({ name: 'chat', modelId: id })}
          />
        )}
        {view.name === 'model' &&
          (featuredModel ? (
            <ModelDetail
              model={featuredModel}
              downloaded={downloadedIds.includes(featuredModel.id)}
              job={jobs[featuredModel.id]}
              onBack={() => setView({ name: 'discover' })}
              onGetAndRun={startDownload}
              onOpenChat={(id) => setView({ name: 'chat', modelId: id })}
              onOpenDownloads={() => setView({ name: 'downloads' })}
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
        {view.name === 'downloads' && (
          <Downloads
            models={catalogue}
            jobs={jobs}
            downloadedIds={downloadedIds}
            onOpenChat={(id) => setView({ name: 'chat', modelId: id })}
            onOpenModel={(id) => setView({ name: 'model', id })}
            onPause={pauseDownload}
            onResume={resumeDownload}
            onCancel={cancelDownload}
            onRemove={removeModel}
            onBrowse={() => setView({ name: 'discover' })}
          />
        )}
        {view.name === 'chat' && (
          <ChatView
            model={featuredModel}
            downloaded={featuredModel ? downloadedIds.includes(featuredModel.id) : false}
            messages={featuredModel ? sessions[featuredModel.id] ?? [] : []}
            streaming={featuredModel ? (sessions[featuredModel.id] ?? []).some((m) => m.streaming) : false}
            onSend={(text) => featuredModel && sendMessage(featuredModel.id, text)}
            onStop={() => featuredModel && stopStreaming(featuredModel.id)}
            onOpenModel={(id) => setView({ name: 'model', id })}
            onBrowse={() => setView({ name: 'discover' })}
          />
        )}
        {view.name === 'share' && <ShareDonate settings={donation} onChange={setDonation} />}
        {view.name === 'settings' && (
          <Settings
            onReviewConsent={() => {
              setOnboarded(false);
              setView({ name: 'discover' });
            }}
            onResetPreview={resetPreview}
          />
        )}
      </main>
    </div>
  );
}
