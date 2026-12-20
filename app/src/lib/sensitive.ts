// Best-effort local sensitive-content check from SPEC §10.2 / 08 §5. It
// returns fixed category labels only — never the matched text — and callers
// must not transmit, store or log the content because of this check.

export type SensitiveCategory = 'health' | 'money' | 'secret';

const HEALTH_RE = /\b(?:diagnos\w*|symptom\w*|prescription\w*|medication\w*|blood (?:pressure|test|sugar)|mri|ct scan|x-ray|chemotherapy|therapy|therapist|depress\w*|anxiety|pregnan\w*|hiv|cancer|tumou?r|doctor|hospital|mental health)\b/i;
const MONEY_RE = /\b(?:bank (?:account|statement|routing)|credit card|debit card|routing number|iban|swift code|sort code|tax return|salary|payroll|mortgage|loan application|account number)\b/i;
const SECRET_RE = /\b(?:password|passwd|passphrase|api[ _-]?key|secret[ _-]?key|access[ _-]?token|auth[ _-]?token|private key|seed phrase|recovery phrase|ssh key|bearer token)\b/i;
const SECRET_TOKEN_RE = /(?:sk|pk|rk)-[A-Za-z0-9_-]{16,}|gh[pousr]_[A-Za-z0-9]{20,}|AKIA[0-9A-Z]{16}|-----BEGIN [A-Z ]*PRIVATE KEY-----|xox[baprs]-[A-Za-z0-9-]{10,}/;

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

function hasCardLikeNumber(text: string): boolean {
  const runs = text.match(/(?<!\d)(?:\d[ -]?){12,18}\d(?!\d)/g);
  if (!runs) return false;
  for (const run of runs) {
    const digits = run.replace(/\D/g, '');
    if (digits.length >= 13 && digits.length <= 19 && luhnValid(digits)) return true;
  }
  return false;
}

export function detectSensitiveContent(text: string): SensitiveCategory[] {
  if (!text) return [];
  const found: SensitiveCategory[] = [];
  if (HEALTH_RE.test(text)) found.push('health');
  if (MONEY_RE.test(text) || hasCardLikeNumber(text)) found.push('money');
  if (SECRET_RE.test(text) || SECRET_TOKEN_RE.test(text)) found.push('secret');
  return found;
}

const CATEGORY_LABELS: Record<SensitiveCategory, string> = {
  health: 'health details',
  money: 'financial details',
  secret: 'secret-like details',
};

export function sensitiveCategoryLabel(categories: SensitiveCategory[]): string {
  return categories.map((category) => CATEGORY_LABELS[category]).join(' / ');
}
