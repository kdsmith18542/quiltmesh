interface ToggleProps {
  checked: boolean;
  onChange: (next: boolean) => void;
  label: string;
  description?: string;
  disabled?: boolean;
  badge?: string;
}

export function Toggle({ checked, onChange, label, description, disabled, badge }: ToggleProps) {
  return (
    <div className={`toggle-row${disabled ? ' is-disabled' : ''}`}>
      <div className="toggle-copy">
        <div className="toggle-label-line">
          <span className="toggle-label">{label}</span>
          {badge && <span className="pill pill-quiet">{badge}</span>}
        </div>
        {description && <p className="toggle-description">{description}</p>}
      </div>
      <button
        type="button"
        role="switch"
        aria-checked={checked}
        aria-label={label}
        disabled={disabled}
        className={`switch${checked ? ' is-on' : ''}`}
        onClick={() => onChange(!checked)}
      >
        <span className="switch-knob" />
      </button>
    </div>
  );
}
