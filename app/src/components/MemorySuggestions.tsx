import { useEffect, useRef, useState } from 'react';
import { daemonApi } from '../lib/daemon';
import { parseSuggestions, suggestionPrompt } from '../lib/memory';
import type { ChatMessage } from '../types';
import { Icon } from './Icons';

interface MemorySuggestionsProps {
  modelId: string;
  messages: ChatMessage[];
  onClose: () => void;
}

/** Asks the local model for facts to remember. Only facts the user saves are kept. */
export function MemorySuggestions({ modelId, messages, onClose }: MemorySuggestionsProps) {
  const [items, setItems] = useState<string[] | null>(null);
  const [error, setError] = useState<string | null>(null);
  const [saving, setSaving] = useState<string | null>(null);
  // The conversation as it was when the user asked.
  const asked = useRef({ modelId, messages });

  useEffect(() => {
    const controller = new AbortController();
    const find = async () => {
      let reply = '';
      const [{ memories }] = await Promise.all([
        daemonApi.memories(),
        daemonApi.chat(
          asked.current.modelId,
          [{ role: 'user', content: suggestionPrompt(asked.current.messages) }],
          (delta) => {
            reply += delta;
          },
          controller.signal,
        ),
      ]);
      if (!controller.signal.aborted) setItems(parseSuggestions(reply, memories.map((memory) => memory.text)));
    };
    find().catch((err: unknown) => {
      if (!controller.signal.aborted) setError(err instanceof Error ? err.message : String(err));
    });
    return () => controller.abort();
  }, []);

  const drop = (text: string) => setItems((current) => current?.filter((item) => item !== text) ?? null);

  const save = async (text: string) => {
    setSaving(text);
    setError(null);
    try {
      await daemonApi.addMemory(text);
      drop(text);
    } catch (err) {
      setError(err instanceof Error ? err.message : String(err));
    } finally {
      setSaving(null);
    }
  };

  return (
    <section className="memory-suggestions" aria-label="Suggested memories">
      <div className="card-title-row">
        <strong>Suggested memories</strong>
        <button type="button" className="btn btn-ghost btn-sm" onClick={onClose}>
          <Icon name="x" size={14} /> Close
        </button>
      </div>
      {error && <p className="form-error" role="alert">{error}</p>}
      {!items && !error && <p className="muted-text small-text" role="status">Reading what you wrote, on this PC…</p>}
      {items?.length === 0 && <p className="muted-text small-text" role="status">Nothing else to save.</p>}
      {items && items.length > 0 && (
        <>
          <p className="muted-text small-text">The model can get these wrong. Only the ones you save are kept.</p>
          <ul className="memory-list">
            {items.map((text) => (
              <li key={text}>
                <span className="memory-text">{text}</span>
                <button
                  type="button"
                  className="btn btn-primary btn-sm"
                  disabled={saving !== null}
                  onClick={() => void save(text)}
                  aria-label={`Save: ${text}`}
                >
                  Save
                </button>
                <button
                  type="button"
                  className="btn btn-ghost btn-sm"
                  onClick={() => drop(text)}
                  aria-label={`Skip: ${text}`}
                >
                  Skip
                </button>
              </li>
            ))}
          </ul>
        </>
      )}
    </section>
  );
}
