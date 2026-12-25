import { describe, expect, it } from 'vitest';
import type { ChatMessage } from '../types';
import { localMessages, parseSuggestions, sharedMessages, suggestionPrompt } from './memory';

const history: ChatMessage[] = [
  { id: '1', role: 'user', content: 'What should I cook?', memories: ['Is vegetarian.', 'Has two\nchildren.'] },
  { id: '2', role: 'assistant', content: 'A curry.' },
  { id: '3', role: 'assistant', content: ' ' },
];

describe('memory in messages', () => {
  it('adds memories for the local model and never for donors', () => {
    const local = localMessages(history);
    expect(local).toHaveLength(2);
    expect(local[0].content).toContain('- Is vegetarian.\n- Has two children.\n\nMy message:\nWhat should I cook?');
    expect(sharedMessages(history)).toEqual([
      { role: 'user', content: 'What should I cook?' },
      { role: 'assistant', content: 'A curry.' },
    ]);
  });

  it('asks about what the person wrote, not about replies or saved facts', () => {
    const prompt = suggestionPrompt(history);
    expect(prompt).toContain('What should I cook?');
    expect(prompt).not.toContain('curry');
    expect(prompt).not.toContain('vegetarian');
  });

  it('reads the list and drops thinking, prose and duplicates', () => {
    const reply = '<think>\n- not this\n</think>\nHere are the facts:\n- Lives in Leeds.\n* "Has a cat."\n2. lives in leeds.\n- NONE\n- Is vegetarian.';
    expect(parseSuggestions(reply, ['is vegetarian.'])).toEqual(['Lives in Leeds.', 'Has a cat.']);
    expect(parseSuggestions('NONE', [])).toEqual([]);
    const loose = '- Wifi password is hunter2.\n- How do I change it?\n- Asks for help with dinner\n- Has a dog called Rex.\n- Email is a@example.com\n- Lives in Leeds  ';
    expect(parseSuggestions(loose, [])).toEqual(['Lives in Leeds']);
    expect(parseSuggestions('<think>\n- never finished', [])).toEqual([]);
  });
});
