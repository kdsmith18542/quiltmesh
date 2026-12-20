import type { ChatMessage } from '../types';

export interface ChatExportInput {
  modelName: string;
  modelVariant?: string;
  trustLabel?: string;
  messages: ChatMessage[];
  exportedAt?: Date;
}

export function chatExportFilename(exportedAt: Date = new Date()): string {
  const stamp = exportedAt.toISOString().replace(/[-:]/g, '').replace(/\.\d+Z$/, 'Z');
  return `quiltmesh-chat-${stamp}.md`;
}

// Explicit per-conversation export. The caller only invokes this after a user
// action and a plain warning; the app itself never persists the result.
export function formatChatExport(input: ChatExportInput): string {
  const exportedAt = input.exportedAt ?? new Date();
  const lines: string[] = [
    '# Quiltmesh chat export',
    '',
    `Model: ${input.modelName}${input.modelVariant ? ` (${input.modelVariant})` : ''}`,
    `Exported: ${exportedAt.toISOString()}`,
  ];
  if (input.trustLabel) lines.push(`Route: ${input.trustLabel}`);
  lines.push(
    '',
    '> Warning: this file contains the full conversation, including your prompts and replies. Store it somewhere safe.',
    '',
    '---',
    '',
  );
  for (const message of input.messages) {
    lines.push(message.role === 'user' ? '## You' : '## Assistant');
    lines.push('');
    lines.push(message.content);
    lines.push('');
  }
  return lines.join('\n');
}

export function downloadChatExport(input: ChatExportInput): string {
  const exportedAt = input.exportedAt ?? new Date();
  const filename = chatExportFilename(exportedAt);
  const content = formatChatExport({ ...input, exportedAt });
  if (typeof URL === 'undefined' || typeof URL.createObjectURL !== 'function') {
    throw new Error('file export is not available in this environment');
  }
  const blob = new Blob([content], { type: 'text/markdown;charset=utf-8' });
  const url = URL.createObjectURL(blob);
  try {
    const anchor = document.createElement('a');
    anchor.href = url;
    anchor.download = filename;
    anchor.rel = 'noopener';
    anchor.style.display = 'none';
    document.body.appendChild(anchor);
    anchor.click();
    anchor.remove();
  } finally {
    URL.revokeObjectURL?.(url);
  }
  return filename;
}
