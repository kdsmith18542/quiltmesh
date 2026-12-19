import { useState } from 'react';
import { Icon } from './Icons';

interface OnboardingProps {
  onFinish: () => void;
}

export function Onboarding({ onFinish }: OnboardingProps) {
  const [step, setStep] = useState<0 | 1>(0);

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
              <h1 id="onboarding-title">Local inference is on. Shared mode is off.</h1>
              <p className="onboarding-lead">
                Quiltmesh starts private and local. Nothing is shared or donated unless you later turn on Shared
                mode in Share &amp; donate.
              </p>

              <div className="consent-note">
                <Icon name="shield" size={17} />
                <p>
                  <strong>Local inference:</strong> models download over verified HTTPS and run only on this PC; no
                  peer-to-peer traffic, listener or donation. <strong>Shared mode</strong> is an explicit opt-in for
                  shared inference and capped contribution — ordinary donors can read prompts they compute.
                </p>
              </div>

              <div className="onboarding-actions">
                <button type="button" className="btn btn-ghost" onClick={() => setStep(0)}>
                  Back
                </button>
                <button type="button" className="btn btn-primary btn-lg" onClick={onFinish}>
                  Start Quiltmesh <Icon name="arrow-right" size={17} />
                </button>
              </div>
              <p className="onboarding-fineprint">
                You can switch to Shared mode or paused sharing anytime in <strong>Share &amp; donate</strong>. Nothing
                remote can raise your limits.
              </p>
            </>
          )}
        </div>
      </div>
    </div>
  );
}
