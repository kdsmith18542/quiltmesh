import { useCallback, useEffect, useState, type FormEvent } from 'react';
import { daemonApi, type ApiMemories, type ApiMemory } from '../lib/daemon';
import { MAX_MEMORY_CHARS } from '../lib/memory';
import { Icon } from './Icons';
import { Toggle } from './Toggle';

interface MemoryViewProps {
  onEnabledChange: (enabled: boolean) => void;
}

const message = (err: unknown) => (err instanceof Error ? err.message : String(err));

/** The user's saved facts. They stay in a folder on this PC. */
export function MemoryView({ onEnabledChange }: MemoryViewProps) {
  const [data, setData] = useState<ApiMemories | null>(null);
  const [draft, setDraft] = useState('');
  const [editing, setEditing] = useState<ApiMemory | null>(null);
  const [error, setError] = useState<string | null>(null);
  const [busy, setBusy] = useState(false);

  const reload = useCallback(async () => {
    setData(await daemonApi.memories());
  }, []);

  useEffect(() => {
    reload().catch((err: unknown) => setError(message(err)));
  }, [reload]);

  const run = async (action: () => Promise<unknown>): Promise<boolean> => {
    setBusy(true);
    setError(null);
    try {
      await action();
      await reload();
      return true;
    } catch (err) {
      setError(message(err));
      return false;
    } finally {
      setBusy(false);
    }
  };

  const add = async (event: FormEvent) => {
    event.preventDefault();
    if (draft.trim() && (await run(() => daemonApi.addMemory(draft)))) setDraft('');
  };

  const saveEdit = async (event: FormEvent) => {
    event.preventDefault();
    if (editing?.text.trim() && (await run(() => daemonApi.updateMemory(editing.id, editing.text)))) setEditing(null);
  };

  const remove = (memory: ApiMemory) => {
    if (!window.confirm(`Delete this memory? Its file is removed from this PC.\n\n${memory.text}`)) return;
    void run(() => daemonApi.deleteMemory(memory.id));
  };

  return (
    <div className="page">
      <header className="page-head">
        <div>
          <span className="eyebrow">Memory</span>
          <h1>What chats remember</h1>
          <p className="page-lead">
            Short facts about you that Local chats can use. They stay on this PC. Shared mode chats never use them.
          </p>
        </div>
      </header>

      {error && <p className="form-error" role="alert">{error}</p>}

      {data && (
        <div className="embed-box">
          <section className="card">
            <Toggle
              checked={data.enabled}
              disabled={busy}
              label="Use memories in Local chats"
              description="Each message shows which memories went with it. Turning this off keeps your memories."
              onChange={(enabled) =>
                void run(async () => {
                  await daemonApi.setMemoryEnabled(enabled);
                  onEnabledChange(enabled);
                })
              }
            />
          </section>

          <section className="card">
            <h2 className="card-title">Add a memory</h2>
            <form className="memory-form" onSubmit={(event) => void add(event)}>
              <textarea
                value={draft}
                onChange={(event) => setDraft(event.target.value)}
                rows={2}
                maxLength={MAX_MEMORY_CHARS}
                placeholder="For example: Prefers short answers."
                aria-label="New memory"
              />
              <button type="submit" className="btn btn-primary" disabled={busy || !draft.trim()}>Save</button>
            </form>
            <p className="fine-print">Do not save passwords or card numbers. The files are not encrypted.</p>
          </section>

          <section className="card">
            <h2 className="card-title">Saved memories ({data.memories.length})</h2>
            {data.memories.length === 0 ? (
              <p className="muted-text small-text">
                Nothing saved yet. Add one above, or use “Suggest memories” in a Local chat.
              </p>
            ) : (
              <ul className="memory-list">
                {data.memories.map((memory) => (
                  <li key={memory.id}>
                    {editing?.id === memory.id ? (
                      <form className="memory-form" onSubmit={(event) => void saveEdit(event)}>
                        <textarea
                          value={editing.text}
                          onChange={(event) => setEditing({ ...editing, text: event.target.value })}
                          rows={2}
                          maxLength={MAX_MEMORY_CHARS}
                          aria-label="Edit memory"
                        />
                        <button type="submit" className="btn btn-primary btn-sm" disabled={busy || !editing.text.trim()}>
                          Save
                        </button>
                        <button type="button" className="btn btn-ghost btn-sm" onClick={() => setEditing(null)}>
                          Cancel
                        </button>
                      </form>
                    ) : (
                      <>
                        <span className="memory-text">
                          {memory.text}
                          {memory.tooLong && (
                            <span className="muted-text small-text">
                              … Too long to use. Shorten this file to {MAX_MEMORY_CHARS} characters.
                            </span>
                          )}
                        </span>
                        {!memory.tooLong && (
                          <button
                            type="button"
                            className="btn btn-ghost btn-sm"
                            onClick={() => setEditing(memory)}
                            aria-label={`Edit: ${memory.text}`}
                          >
                            Edit
                          </button>
                        )}
                        <button
                          type="button"
                          className="btn btn-ghost btn-sm"
                          disabled={busy}
                          onClick={() => remove(memory)}
                          aria-label={`Delete: ${memory.text}`}
                        >
                          <Icon name="trash" size={14} /> Delete
                        </button>
                      </>
                    )}
                  </li>
                ))}
              </ul>
            )}
            {data.memories.length > 12 && (
              <p className="fine-print">
                A short list goes with your messages whole. From a long one, the ones that seem to fit best are sent, and a
                useful one can be missed. Download nomic-embed-text from Discover so they are chosen by meaning and not
                only by matching words.
              </p>
            )}
            <p className="fine-print">
              Each memory is a small text file you can also edit with other apps, such as Obsidian. Folder:{' '}
              <code>{data.folder}</code>
            </p>
          </section>
        </div>
      )}
    </div>
  );
}
