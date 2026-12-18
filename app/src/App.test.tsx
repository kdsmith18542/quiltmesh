// @vitest-environment jsdom
import { cleanup, fireEvent, render, screen } from '@testing-library/react';
import { afterEach, beforeEach, describe, expect, it } from 'vitest';
import App from './App';

beforeEach(() => {
  window.localStorage.clear();
});

afterEach(() => {
  cleanup();
});

describe('Quiltmesh prototype shell', () => {
  it('walks through onboarding into Discover', () => {
    render(<App />);
    expect(screen.getByText('Your models. Your computer. Your call.')).toBeTruthy();

    fireEvent.click(screen.getByRole('button', { name: /Get started/ }));
    expect(screen.getByText('Sharing is off unless you say so.')).toBeTruthy();

    fireEvent.click(screen.getByRole('button', { name: /Start Quiltmesh/ }));
    expect(screen.getByRole('heading', { name: 'Find a model for your PC.' })).toBeTruthy();
    expect(screen.getByText('Qwen3 0.6B')).toBeTruthy();
  });

  it('filters models and exposes the sharing consent controls', () => {
    render(<App />);
    fireEvent.click(screen.getByRole('button', { name: /Get started/ }));
    fireEvent.click(screen.getByRole('button', { name: /Start Quiltmesh/ }));

    const search = screen.getByLabelText('Search models');
    fireEvent.change(search, { target: { value: 'mistral' } });
    expect(screen.getByText('Mistral 7B Instruct')).toBeTruthy();
    expect(screen.queryByText('Qwen3 0.6B')).toBeNull();

    fireEvent.click(screen.getByRole('button', { name: /Share & donate/ }));
    expect(screen.getByRole('heading', { name: 'Your computer, your limits.' })).toBeTruthy();

    const seedSwitch = screen.getByRole('switch', { name: 'Share models I downloaded' });
    expect(seedSwitch.getAttribute('aria-checked')).toBe('false');
    fireEvent.click(seedSwitch);
    expect(seedSwitch.getAttribute('aria-checked')).toBe('true');
    expect(screen.getByLabelText('Upload limit')).toBeTruthy();
  });
});
