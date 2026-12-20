// Local placeholder swap helper from SPEC §10.2: replace names, e-mail
// addresses, phone numbers and account-like numbers before Shared-mode
// transmission, then restore them locally in the answer. The mapping exists
// only in this in-memory vault; callers must never persist/log it.

export interface PlaceholderVault {
  protect(text: string): string;
  restore(text: string): string;
  clear(): void;
  size(): number;
}

const EMAIL_RE = /\b[A-Z0-9._%+-]+@[A-Z0-9.-]+\.[A-Z]{2,}\b/gi;
const IBAN_RE = /\b[A-Z]{2}\d{2}[A-Z0-9]{11,30}\b/g;
const CARD_RE = /(?<!\d)(?:\d[ -]?){12,18}\d(?!\d)/g;
const PHONE_RE = /(?<![A-Za-z0-9])(?:\+?\d[\d ().-]{7,}\d)(?![A-Za-z0-9])/g;
const NAME_INTRO_RE = /\b(?:[Mm]y name is|[Ii] am|[Ii]'m|[Cc]all me|[Ss]igned,?|[Ff]rom|[Cc]ontact)\s+([A-Z][a-z]+(?:\s+[A-Z][a-z]+){0,2})\b/g;
const PLACEHOLDER_RE = /__QM_(?:EMAIL|IBAN|CARD|PHONE|NAME)_\d+__/g;

function luhnValid(digits: string): boolean {
  let sum = 0;
  let double = false;
  for (let i = digits.length - 1; i >= 0; i -= 1) {
    let n = digits.charCodeAt(i) - 48;
    if (n < 0 || n > 9) return false;
    if (double) {
      n *= 2;
      if (n > 9) n -= 9;
    }
    sum += n;
    double = !double;
  }
  return sum % 10 === 0;
}

export function createPlaceholderVault(): PlaceholderVault {
  const forward = new Map<string, string>();
  const reverse = new Map<string, string>();
  let nextId = 1;

  const placeholderFor = (label: string, value: string): string => {
    const key = `${label}:${value}`;
    const existing = forward.get(key);
    if (existing) return existing;
    const placeholder = `__QM_${label}_${nextId}__`;
    nextId += 1;
    forward.set(key, placeholder);
    reverse.set(placeholder, value);
    return placeholder;
  };

  return {
    protect(text: string): string {
      if (!text) return '';
      let out = text.replace(EMAIL_RE, (match) => placeholderFor('EMAIL', match));
      out = out.replace(IBAN_RE, (match) => placeholderFor('IBAN', match));
      out = out.replace(CARD_RE, (match) => {
        const digits = match.replace(/\D/g, '');
        if (digits.length < 13 || digits.length > 19 || !luhnValid(digits)) return match;
        return placeholderFor('CARD', match);
      });
      out = out.replace(PHONE_RE, (match) => placeholderFor('PHONE', match));
      out = out.replace(NAME_INTRO_RE, (match, name: string) => {
        const prefix = match.slice(0, match.length - name.length);
        return prefix + placeholderFor('NAME', name);
      });
      return out;
    },

    restore(text: string): string {
      if (!text) return '';
      return text.replace(PLACEHOLDER_RE, (placeholder) => reverse.get(placeholder) ?? placeholder);
    },

    clear(): void {
      forward.clear();
      reverse.clear();
      nextId = 1;
    },

    size(): number {
      return reverse.size;
    },
  };
}
