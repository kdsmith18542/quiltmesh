import { describe, expect, it } from 'vitest';
import { createPlaceholderVault } from './placeholder';

describe('local placeholder swap vault', () => {
  it('replaces sensitive identifiers, reuses placeholders and restores locally', () => {
    const vault = createPlaceholderVault();
    const input = 'Email alice@example.com or alice@example.com, call +1 (555) 123-4567, card 4111 1111 1111 1111, IBAN GB82WEST12345698765432. My name is Alice Smith.';
    const protectedText = vault.protect(input);
    expect(protectedText).not.toContain('alice@example.com');
    expect(protectedText).not.toContain('+1 (555) 123-4567');
    expect(protectedText).not.toContain('4111 1111 1111 1111');
    expect(protectedText).not.toContain('GB82WEST12345698765432');
    expect(protectedText).not.toContain('Alice Smith');
    expect(protectedText).toContain('__QM_EMAIL_1__');
    expect((protectedText.match(/__QM_EMAIL_1__/g) ?? []).length).toBe(2);
    expect(protectedText).toContain('__QM_CARD_');
    expect(protectedText).toContain('__QM_IBAN_');
    expect(protectedText).toContain('__QM_PHONE_');
    expect(protectedText).toContain('__QM_NAME_');
    expect(vault.size()).toBe(5);
    expect(vault.restore(protectedText)).toBe(input);
  });

  it('leaves ordinary text/numbers alone and can be cleared', () => {
    const vault = createPlaceholderVault();
    expect(vault.protect('Write a birthday message for my friend in 2026.')).toBe(
      'Write a birthday message for my friend in 2026.',
    );
    const protectedText = vault.protect('Reach me at bob@example.org');
    expect(vault.size()).toBe(1);
    vault.clear();
    expect(vault.size()).toBe(0);
    expect(vault.restore(protectedText)).toBe(protectedText);
    expect(vault.restore('Unknown __QM_EMAIL_99__ stays')).toBe('Unknown __QM_EMAIL_99__ stays');
  });
});
