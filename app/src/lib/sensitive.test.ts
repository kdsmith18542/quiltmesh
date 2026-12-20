import { describe, expect, it } from 'vitest';
import { detectSensitiveContent, sensitiveCategoryLabel } from './sensitive';

describe('local sensitive-content check', () => {
  it('flags health, financial and secret-like content without returning matched text', () => {
    expect(detectSensitiveContent('My diagnosis and prescription details')).toEqual(['health']);
    expect(detectSensitiveContent('Please check my bank account and salary')).toEqual(['money']);
    expect(detectSensitiveContent('Card 4111 1111 1111 1111')).toEqual(['money']);
    expect(detectSensitiveContent('Here is my API key and password')).toEqual(['secret']);
    expect(detectSensitiveContent('ghp_abcdefghijklmnopqrstuvwxyz0123456789')).toEqual(['secret']);
    const canary = 'QM-SENSITIVE-CANARY-7a3c';
    const categories = detectSensitiveContent(`My password is ${canary}`);
    expect(categories).toEqual(['secret']);
    expect(sensitiveCategoryLabel(categories)).not.toContain(canary);
    expect(sensitiveCategoryLabel(categories)).toBe('secret-like details');
  });

  it('leaves ordinary prompts alone and handles empty input', () => {
    expect(detectSensitiveContent('')).toEqual([]);
    expect(detectSensitiveContent('Write a birthday message for my friend')).toEqual([]);
    expect(detectSensitiveContent('Explain how tile sharing works')).toEqual([]);
  });
});
