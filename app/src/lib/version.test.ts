import { describe, expect, it } from 'vitest';
import pkg from '../../package.json?raw';
import cargo from '../../src-tauri/Cargo.toml?raw';
import tauri from '../../src-tauri/tauri.conf.json?raw';
import { APP_VERSION } from './version';

describe('app version', () => {
  it('is the same in the window and every build file', () => {
    expect(JSON.parse(pkg).version).toBe(APP_VERSION);
    expect(JSON.parse(tauri).version).toBe(APP_VERSION);
    expect(cargo).toContain(`version = "${APP_VERSION}"`);
  });
});
