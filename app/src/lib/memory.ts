import type { ChatMessage } from '../types';
import type { ApiChatMessage } from './daemon';
import { detectSensitiveContent } from './sensitive';

/** Longest memory the daemon accepts, in characters. */
export const MAX_MEMORY_CHARS = 500;
// Softer wording made an 8B model bring up unrelated memories in every reply.
const INTRO =
  'Notes about me, for background only. Most will not matter here. Use a note only if my message needs it or it says how I like replies, and never mention or list notes otherwise.';
const MAX_SUGGESTIONS = 8;
const MAX_TRANSCRIPT_CHARS = 6000;
const EXAMPLE = 'Has a dog called Rex.';
// Small models list these even when told not to.
const SECRET = /\b(pass(word|code|phrase|port)?s?|pins?|log-?in|credentials?|secrets?|api keys?|tokens?|cvv|iban|ssn|social security|(card|account|id) numbers?)\b|\S@\S|\d{6}/i;
const NOT_A_FACT = /\?|^(asks?|asked|wants to know|needs help|how|what|why|when|where|who)\b/i;

const oneLine = (text: string) => text.replace(/\s+/g, ' ').trim();
const sameFact = (text: string) => oneLine(text).toLowerCase().replace(/\.$/, '');

/** The conversation as the local model sees it, with each message's memories. */
export function localMessages(history: ChatMessage[]): ApiChatMessage[] {
  return history
    .filter((message) => message.content.trim().length > 0)
    .map(({ role, content, memories }) => ({
      role,
      content: memories?.length
        ? `${INTRO}\n${memories
            .map((memory) => `- ${oneLine(memory)}`)
            .join('\n')}\n\nMy message:\n${content}`
        : content,
    }));
}

/** The conversation as Shared mode donors see it: never with memories. */
export function sharedMessages(history: ChatMessage[]): ApiChatMessage[] {
  return history
    .filter((message) => message.content.trim().length > 0)
    .map(({ role, content }) => ({ role, content }));
}

/** Asks the local model for facts worth keeping from what the person wrote. */
export function suggestionPrompt(history: ChatMessage[]): string {
  const said = history
    .filter((message) => message.role === 'user' && message.content.trim())
    .map((message) => oneLine(message.content))
    .join('\n')
    .slice(-MAX_TRANSCRIPT_CHARS);
  return [
    'Below is what a person wrote in a chat. List lasting facts about the person that would help in later chats,',
    'such as preferences, skills, plans, family or pets. Use only what they said about themselves.',
    'Leave out one-off questions, passwords, and card, account or ID numbers.',
    'Write each fact as one short sentence without a name or "I", on its own line starting with "- ".',
    `For example: "- ${EXAMPLE}" If there are no such facts, write only NONE.`,
    '',
    'What the person wrote:',
    '"""',
    said,
    '"""',
    '/no_think',
  ].join('\n');
}

/** Reads the model's list, without saved facts, questions or likely secrets. */
export function parseSuggestions(reply: string, saved: string[]): string[] {
  const seen = new Set(saved.map(sameFact));
  const out: string[] = [];
  for (const line of reply.replace(/<think>[\s\S]*?(<\/think>|$)/g, '').split('\n')) {
    const match = /^\s*(?:[-*•]|\d+[.)])\s+(.+)$/.exec(line);
    if (!match) continue;
    const text = oneLine(match[1]).replace(/^"(.*)"$/, '$1');
    const key = sameFact(text);
    if (NOT_A_FACT.test(text) || SECRET.test(text) || text === EXAMPLE || detectSensitiveContent(text).some((kind) => kind !== 'health')) continue;
    if (!text || /^none\.?$/i.test(text) || text.length > MAX_MEMORY_CHARS || seen.has(key)) continue;
    seen.add(key);
    out.push(text);
    if (out.length === MAX_SUGGESTIONS) break;
  }
  return out;
}
