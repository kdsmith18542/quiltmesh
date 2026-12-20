import { describe, expect, it } from 'vitest';
import { chatExportFilename, formatChatExport } from './export';

describe('explicit chat export formatting', () => {
  it('includes a plain warning, fixed metadata and full conversation text', () => {
    const at = new Date('2026-12-19T12:34:56.000Z');
    const text = formatChatExport({
      modelName: 'Qwen3 0.6B',
      modelVariant: 'Q8_0 · 640 MB',
      trustLabel: 'Local · private on this device',
      exportedAt: at,
      messages: [
        { id: '1', role: 'user', content: 'hello' },
        { id: '2', role: 'assistant', content: 'hi there' },
      ],
    });
    expect(text).toContain('# Quiltmesh chat export');
    expect(text).toContain('Model: Qwen3 0.6B (Q8_0 · 640 MB)');
    expect(text).toContain('Exported: 2026-12-19T12:34:56.000Z');
    expect(text).toContain('Route: Local · private on this device');
    expect(text).toContain('Warning: this file contains the full conversation');
    expect(text).toContain('## You\n\nhello');
    expect(text).toContain('## Assistant\n\nhi there');
    expect(chatExportFilename(at)).toBe('quiltmesh-chat-20261219T123456Z.md');
  });
});
