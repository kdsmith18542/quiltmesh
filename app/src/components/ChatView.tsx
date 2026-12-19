import { useEffect, useRef, useState } from 'react';
import type { ChatMessage, Model } from '../types';
import { Icon } from './Icons';

interface ChatViewProps {
  model: Model | undefined;
  downloaded: boolean;
  messages: ChatMessage[];
  streaming: boolean;
  onSend: (text: string) => void;
  onStop: () => void;
  onClear: () => void;
  onOpenModel: (modelId: string) => void;
  onBrowse: () => void;
}

const suggestions = [
  'Write a short birthday message',
  'Explain how sharing works',
  'Help me plan a simple weeknight dinner',
];

export function ChatView({ model, downloaded, messages, streaming, onSend, onStop, onClear, onOpenModel, onBrowse }: ChatViewProps) {
  const [draft, setDraft] = useState('');
  const [copiedId, setCopiedId] = useState<string | null>(null);
  const bottomRef = useRef<HTMLDivElement | null>(null);

  useEffect(() => {
    bottomRef.current?.scrollIntoView?.({ behavior: 'smooth', block: 'end' });
  }, [messages]);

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

  if (!downloaded) {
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
          <span className="pill pill-verified"><Icon name="shield" size={13} /> Local · private on this device</span>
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

      <div className="chat-scroll" aria-live="polite">
        {messages.length === 0 ? (
          <div className="chat-welcome">
            <div className="welcome-orb"><Icon name="sparkle" size={25} /></div>
            <h2>{model.name} is ready.</h2>
            <p>It runs on this computer. Nothing you type is sent anywhere. If the daemon cannot start the executor, the reason appears here in plain language.</p>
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
                  <p>{message.content}</p>
                  {message.role === 'assistant' && !message.streaming && message.content && (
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
        <p className="chat-fineprint">
          Replies stream from the local daemon. Prompts stay on this PC, are never logged, and this chat clears from memory when you close the app or start a new chat. Press Enter to send, Shift+Enter for a new line.
        </p>
      </div>
    </div>
  );
}
