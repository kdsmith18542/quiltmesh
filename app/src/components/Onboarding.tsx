import { useState } from 'react';
import { Icon } from './Icons';
import { Toggle } from './Toggle';

interface OnboardingProps {
  initialSeeding?: boolean;
  onFinish: (prefs: { seeding: boolean }) => void;
}

export function Onboarding({ initialSeeding = false, onFinish }: OnboardingProps) {
  const [step, setStep] = useState<0 | 1>(0);
  const [seeding, setSeeding] = useState(initialSeeding);

  return (
    <div className="onboarding-backdrop">
      <div className="onboarding-card" role="dialog" aria-modal="true" aria-labelledby="onboarding-title">
        <div className="onboarding-art" aria-hidden="true">
          <div className="quilt-art">
            {['a', 'b', 'c', 'd', 'e', 'f', 'g', 'h', 'i'].map((k) => (
              <span key={k} className={`quilt-tile qt-${k}`} />
            ))}
          </div>
          <p className="art-caption">A patchwork of ordinary computers.</p>
        </div>

        <div className="onboarding-content">
          {step === 0 ? (
            <>
              <span className="eyebrow">Welcome to Quiltmesh</span>
              <h1 id="onboarding-title">Your models. Your computer. Your call.</h1>
              <p className="onboarding-lead">
                Find open AI models, run them on your PC, and optionally help share them with other people.
              </p>
              <ul className="welcome-list">
                <li>
                  <span className="list-icon"><Icon name="shield" size={17} /></span>
                  <div>
                    <strong>Private by default</strong>
                    <span>Your chats run on this computer. No account needed.</span>
                  </div>
                </li>
                <li>
                  <span className="list-icon"><Icon name="heart" size={17} /></span>
                  <div>
                    <strong>Sharing is opt-in</strong>
                    <span>Downloading a model never turns on sharing by itself.</span>
                  </div>
                </li>
                <li>
                  <span className="list-icon"><Icon name="sparkle" size={17} /></span>
                  <div>
                    <strong>Free to use</strong>
                    <span>You never have to donate to download a model or chat with it.</span>
                  </div>
                </li>
              </ul>
              <div className="onboarding-actions">
                <button type="button" className="btn btn-primary btn-lg" onClick={() => setStep(1)}>
                  Get started <Icon name="arrow-right" size={17} />
                </button>
              </div>
            </>
          ) : (
            <>
              <span className="eyebrow">One quick choice</span>
              <h1 id="onboarding-title">Sharing is off unless you say so.</h1>
              <p className="onboarding-lead">
                Quiltmesh works without sharing. If you want to help, you can share model files you already chose to
                download — within a hard 10% limit that you control.
              </p>

              <div className="consent-card">
                <Toggle
                  checked={seeding}
                  onChange={setSeeding}
                  label="Help share models I download"
                  description="Only files you chose to get. No background downloads of other models. You can pause or lower the limit anytime."
                />
              </div>

              <div className="consent-note">
                <Icon name="info" size={17} />
                <p>
                  More ways to help — a small cache for others, CPU or GPU donation — will be separate opt-ins later.
                  All of them are off by default.
                </p>
              </div>

              <div className="onboarding-actions">
                <button type="button" className="btn btn-ghost" onClick={() => setStep(0)}>
                  Back
                </button>
                <button type="button" className="btn btn-primary btn-lg" onClick={() => onFinish({ seeding })}>
                  Start Quiltmesh <Icon name="arrow-right" size={17} />
                </button>
              </div>
              <p className="onboarding-fineprint">
                You can change this anytime in <strong>Share &amp; donate</strong>. Nothing remote can raise your limits.
              </p>
            </>
          )}
        </div>
      </div>
    </div>
  );
}
