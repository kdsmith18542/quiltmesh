import type { ApiHelpStatus } from './daemon';

const MODEL_NAMES: Record<string, string> = {
  'qwen3-8b-q4km': 'Qwen3 8B',
  'qwen4-35b-a3b-q4km': 'Qwen4 35B A3B',
  'glm-4.7-flash-q4km': 'GLM-4.7-Flash',
  'muse-glimmer-1.5-30b-q4k': 'Muse Glimmer 1.5 30B',
  'qwen3.5-9b-q4km': 'Qwen3.5 9B',
  'kimi-linear-48b-a3b-q4km': 'Kimi Linear 48B A3B',
  'inkling-2-mini-iq4nl': 'Inkling 2 Mini',
  'qwen3-0.6b-q8': 'Qwen3 0.6B',
  'nomic-embed-text-v1.5-q4km': 'nomic-embed-text v1.5',
};

function modelName(id: string | undefined): string {
  if (!id) return 'a model';
  return MODEL_NAMES[id] ?? id;
}

function plural(count: number, word: string): string {
  return `${count} ${word}${count === 1 ? '' : 's'}`;
}

function ago(iso: string | undefined, now: Date): string | undefined {
  if (!iso) return undefined;
  const at = Date.parse(iso);
  if (Number.isNaN(at)) return undefined;
  const minutes = Math.max(0, Math.round((now.getTime() - at) / 60000));
  if (minutes < 1) return 'just now';
  if (minutes < 60) return `${plural(minutes, 'minute')} ago`;
  return `${plural(Math.round(minutes / 60), 'hour')} ago`;
}

const WAITING_REASONS: Record<string, HelpStatusView> = {
  load_failed: {
    title: "This PC couldn't load its model piece",
    detail: 'Trying again in a few minutes.',
  },
  tracker: { title: "Can't reach the tracker", detail: 'Trying again every minute.' },
  refused: {
    title: "This PC can't use the model piece it was offered",
    detail: 'Asking again within half an hour.',
  },
};

const PAUSED_REASONS: Record<string, string> = {
  user: 'Sharing is paused',
  idle: 'Paused while you use your PC',
  battery: 'Paused while on battery',
  metered: 'Paused while on a metered connection',
  metered_unknown: "Paused: this connection's metering could not be checked",
};

export interface HelpStatusView {
  title: string;
  detail?: string;
}

/** Words the daemon's donor help status for the Share & donate screen. */
export function describeHelp(
  help: ApiHelpStatus | null | undefined,
  now = new Date(),
): HelpStatusView | null {
  if (!help || help.state === 'off') return null;
  switch (help.state) {
    case 'waiting':
      return WAITING_REASONS[help.reason ?? ''] ?? { title: 'Shared mode on · waiting for work' };
    case 'fetching': {
      const name = modelName(help.model);
      const percent =
        help.bytes && help.bytes > 0 && help.fetchedBytes !== undefined
          ? ` · ${Math.max(0, Math.min(100, Math.round((help.fetchedBytes / help.bytes) * 100)))}%`
          : '';
      return { title: `Getting a piece of ${name}${percent}` };
    }
    case 'helping': {
      const name = modelName(help.model);
      const layers =
        help.layerEnd !== undefined
          ? `, layers ${help.layerStart ?? 0}–${help.layerEnd}`
          : '';
      const title = `Helping with ${name}${layers}`;
      if (help.reason === 'gpu_failed') {
        return { title, detail: "Using the processor: the graphics card couldn't load this piece." };
      }
      const seen = ago(help.seenAt, now);
      return seen ? { title, detail: `Seen by the network ${seen}` } : { title };
    }
    case 'unseen':
      return {
        title: "The network can't see this PC yet",
        detail: help.reason === 'tracker' ? "Couldn't reach the tracker." : undefined,
      };
    case 'paused':
      return { title: PAUSED_REASONS[help.reason ?? ''] ?? 'Paused while you use your PC' };
    case 'too_small':
      return { title: "At this level your PC can't hold a model piece yet" };
    case 'no_disk':
      return { title: 'Not enough free disk for a model piece' };
    case 'unsupported':
      return { title: "Helping isn't available on this system yet. You can still use Shared mode models." };
    default:
      return null;
  }
}
