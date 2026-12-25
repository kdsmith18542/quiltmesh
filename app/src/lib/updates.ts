import { useCallback, useEffect, useState } from 'react';
import { isTauriRuntime } from './daemon';

const STORAGE_CHECK = 'qm.updates.check';

/** null: the user has not chosen yet, so nothing is checked. */
export type UpdateChoice = boolean | null;

export type UpdateState =
  | { step: 'idle' }
  | { step: 'checking' }
  | { step: 'current' }
  | { step: 'available'; version: string; dismissed: boolean }
  | { step: 'installing'; version: string }
  | { step: 'failed'; message: string; install?: boolean };

export interface Updates {
  /** False in the browser preview and in installs that cannot update themselves. */
  supported: boolean;
  choice: UpdateChoice;
  state: UpdateState;
  choose: (check: boolean) => void;
  check: () => void;
  install: () => void;
  dismiss: () => void;
}

interface CheckResult {
  version?: string | null;
}

function loadChoice(): UpdateChoice {
  try {
    const stored = window.localStorage.getItem(STORAGE_CHECK);
    return stored === '1' ? true : stored === '0' ? false : null;
  } catch {
    return null;
  }
}

async function call<T>(command: string): Promise<T> {
  const { invoke } = await import('@tauri-apps/api/core');
  return invoke<T>(command);
}

/** No server is contacted until the user has chosen checking, or asks for one. */
export function useUpdates(): Updates {
  const [supported, setSupported] = useState(false);
  const [choice, setChoice] = useState<UpdateChoice>(loadChoice);
  const [state, setState] = useState<UpdateState>({ step: 'idle' });

  const check = useCallback(() => {
    setState({ step: 'checking' });
    call<CheckResult>('update_check')
      .then((found) =>
        setState(
          found.version ? { step: 'available', version: found.version, dismissed: false } : { step: 'current' },
        ),
      )
      .catch((err) => setState({ step: 'failed', message: `Couldn't check for a new version: ${String(err)}` }));
  }, []);

  useEffect(() => {
    if (!isTauriRuntime()) return;
    call<boolean>('update_supported')
      .then((yes) => setSupported(yes === true))
      .catch(() => setSupported(false));
  }, []);

  useEffect(() => {
    if (supported && choice === true) check();
  }, [supported, choice, check]);

  const choose = useCallback((next: boolean) => {
    try {
      window.localStorage.setItem(STORAGE_CHECK, next ? '1' : '0');
    } catch {
      // Without storage the question is asked again next time.
    }
    setChoice(next);
    if (!next) setState({ step: 'idle' });
  }, []);

  const install = useCallback(() => {
    if (state.step !== 'available') return;
    const { version } = state;
    setState({ step: 'installing', version });
    call<void>('update_install').catch((err) =>
      // Shown wherever the user is, because they asked for it.
      setState({ step: 'failed', message: `Couldn't install ${version}: ${String(err)}`, install: true }),
    );
  }, [state]);

  const dismiss = useCallback(() => {
    setState((current) =>
      current.step === 'available' ? { ...current, dismissed: true } : current.step === 'failed' ? { step: 'idle' } : current,
    );
  }, []);

  return { supported, choice, state, choose, check, install, dismiss };
}
