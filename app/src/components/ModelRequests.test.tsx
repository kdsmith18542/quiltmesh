// @vitest-environment jsdom
import { cleanup, fireEvent, render, screen, waitFor } from '@testing-library/react';
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest';
import { ModelRequests } from './ModelRequests';
import { anonymousBucket, resetAnonymousBucketForTest } from '../lib/anonymous';
import { resetDaemonConfigCache, type ApiModelRequest } from '../lib/daemon';

function jsonResponse(data: unknown, status = 200): Response {
  return {
    ok: status >= 200 && status < 300,
    status,
    json: async () => data,
  } as Response;
}

function sampleRequest(overrides: Partial<ApiModelRequest> = {}): ApiModelRequest {
  return {
    id: 'req-2026-0001',
    modelName: 'Demo Model',
    upstream: { host: 'huggingface.co', repo: 'org/demo-model', file: 'Q4_K_M/model.gguf' },
    license: { spdx: 'MIT', evidenceUrl: 'https://huggingface.co/org/demo-model/blob/main/LICENSE' },
    wantedVariants: ['Q4_K_M', 'Q8_0'],
    notes: '<script>alert(1)</script> please add',
    status: 'open',
    statusNote: '',
    createdAt: '2026-12-18T12:00:00Z',
    updatedAt: '2026-12-18T12:00:00Z',
    votes: 3,
    ...overrides,
  };
}

let fetchMock: ReturnType<typeof vi.fn>;

beforeEach(() => {
  window.localStorage.clear();
  window.sessionStorage.clear();
  resetAnonymousBucketForTest();
  resetDaemonConfigCache();
  fetchMock = vi.fn();
  vi.stubGlobal('fetch', fetchMock);
});

afterEach(() => {
  cleanup();
  vi.unstubAllGlobals();
});

function requestUrl(input: RequestInfo | URL): URL {
  return new URL(String(input), 'http://127.0.0.1');
}

describe('ModelRequests component', () => {
  it('P8: lists requests, votes, reports and loads more without persisting a bucket', async () => {
    const second = sampleRequest({ id: 'req-2026-0002', modelName: 'Second Model', votes: 1 });
    let voteBody: Record<string, unknown> = {};
    let reportBody: Record<string, unknown> = {};
    fetchMock.mockImplementation(async (input: RequestInfo | URL, init?: RequestInit) => {
      const url = requestUrl(input);
      if (url.pathname === '/api/requests' && (!init?.method || init.method === 'GET')) {
        if (url.searchParams.get('cursor') === 'next-1') {
          return jsonResponse({ requests: [second] });
        }
        return jsonResponse({ requests: [sampleRequest()], nextCursor: 'next-1' });
      }
      if (url.pathname.endsWith('/vote') && init?.method === 'POST') {
        voteBody = JSON.parse(String(init.body)) as Record<string, unknown>;
        return jsonResponse({ id: 'req-2026-0001', votes: 8 });
      }
      if (url.pathname.endsWith('/report') && init?.method === 'POST') {
        reportBody = JSON.parse(String(init.body)) as Record<string, unknown>;
        return jsonResponse({ ok: true }, 202);
      }
      return jsonResponse({ error: 'not found' }, 404);
    });

    render(<ModelRequests />);
    expect(await screen.findByText('Demo Model')).toBeTruthy();
    expect(screen.getAllByText('Open').some((el) => el.classList.contains('request-status'))).toBe(true);
    expect(screen.getByText(/org\/demo-model · huggingface\.co/)).toBeTruthy();
    expect(screen.getByRole('link', { name: 'MIT' })).toBeTruthy();
    expect(screen.getByText('<script>alert(1)</script> please add')).toBeTruthy();
    expect(document.querySelector('script')).toBeNull();
    expect(screen.getByText('3')).toBeTruthy();

    // Load more appends the next page.
    fireEvent.click(screen.getByRole('button', { name: 'Load more requests' }));
    expect(await screen.findByText('Second Model')).toBeTruthy();
    expect(screen.queryByRole('button', { name: 'Load more requests' })).toBeNull();

    // Vote sends an in-memory anonymous bucket and updates aggregate count.
    const voteButton = screen.getByRole('button', { name: 'Vote for Demo Model' }) as HTMLButtonElement;
    fireEvent.click(voteButton);
    await waitFor(() => expect(voteBody.bucket).toBe(anonymousBucket()));
    expect(String(voteBody.bucket)).toMatch(/^[A-Za-z0-9_-]{43}$/);
    await waitFor(() => expect(screen.getByText('8')).toBeTruthy());
    expect((screen.getByRole('button', { name: 'Vote for Demo Model' }) as HTMLButtonElement).disabled).toBe(true);
    expect(screen.getByRole('button', { name: 'Vote for Demo Model' }).textContent).toContain('Voted');
    // Anonymous bucket is memory-only: never persisted.
    expect(window.localStorage.length).toBe(0);
    expect(window.sessionStorage.length).toBe(0);
    expect(JSON.stringify({ ...window.localStorage })).not.toContain(anonymousBucket());

    // Reporting opens a private form and submits metadata only.
    fireEvent.click(screen.getByRole('button', { name: 'Report Demo Model' }));
    fireEvent.change(screen.getByLabelText('Report reason for Demo Model'), { target: { value: 'license concern' } });
    fireEvent.change(screen.getByLabelText('Report note for Demo Model'), { target: { value: 'check upstream license' } });
    fireEvent.click(screen.getByRole('button', { name: 'Send report' }));
    await waitFor(() => expect(reportBody.reason).toBe('license concern'));
    expect(reportBody.note).toBe('check upstream license');
    expect(reportBody.bucket).toBe(anonymousBucket());
    expect(await screen.findByText(/Report sent to maintainers/)).toBeTruthy();
    expect(screen.queryByLabelText('Report reason for Demo Model')).toBeNull();
  });

  it('P8: submits a metadata-only model request and refreshes the list', async () => {
    let createBody: Record<string, unknown> | null = null;
    let created = false;
    fetchMock.mockImplementation(async (input: RequestInfo | URL, init?: RequestInit) => {
      const url = requestUrl(input);
      if (url.pathname === '/api/requests' && init?.method === 'POST') {
        createBody = JSON.parse(String(init.body)) as Record<string, unknown>;
        created = true;
        return jsonResponse(
          sampleRequest({
            id: 'req-2026-0003',
            modelName: String(createBody.modelName),
            notes: String(createBody.notes),
            wantedVariants: ['Q4_K_M', 'Q8_0'],
            votes: 0,
          }),
          201,
        );
      }
      if (url.pathname === '/api/requests') {
        return jsonResponse({ requests: created ? [sampleRequest({ id: 'req-2026-0003', modelName: 'DeepSeek R1 Distill', votes: 0 })] : [] });
      }
      return jsonResponse({ error: 'not found' }, 404);
    });

    render(<ModelRequests />);
    expect(await screen.findByText('No model requests match yet')).toBeTruthy();

    // Client-side validation needs no network call: required browser fields
    // satisfied but no upstream repo/URL is rejected before the POST.
    fireEvent.change(screen.getByLabelText('Model name'), { target: { value: 'DeepSeek R1 Distill' } });
    fireEvent.change(screen.getByLabelText('License SPDX'), { target: { value: 'MIT' } });
    fireEvent.click(screen.getByRole('button', { name: 'Submit request' }));
    expect(await screen.findByText('Enter an upstream repo or an upstream HTTPS URL.')).toBeTruthy();
    expect(createBody).toBeNull();

    fireEvent.change(screen.getByLabelText('Upstream host'), { target: { value: 'huggingface.co' } });
    fireEvent.change(screen.getByLabelText('Upstream repo'), {
      target: { value: 'deepseek-ai/DeepSeek-R1-Distill-Qwen-14B' },
    });
    fireEvent.change(screen.getByLabelText('Pinned commit'), { target: { value: 'abc1234' } });
    fireEvent.change(screen.getByLabelText('Upstream file'), { target: { value: 'Q4_K_M/model.gguf' } });
    fireEvent.change(screen.getByLabelText('License evidence URL'), {
      target: { value: 'https://huggingface.co/deepseek-ai/DeepSeek-R1-Distill-Qwen-14B/blob/main/LICENSE' },
    });
    fireEvent.change(screen.getByLabelText('Wanted variants'), { target: { value: 'Q4_K_M, Q8_0' } });
    fireEvent.change(screen.getByLabelText('Request notes'), { target: { value: 'Please add this model.' } });
    fireEvent.click(screen.getByRole('button', { name: 'Submit request' }));

    await waitFor(() => expect(createBody).not.toBeNull());
    expect(createBody!.bucket).toBe(anonymousBucket());
    expect(createBody!.modelName).toBe('DeepSeek R1 Distill');
    expect(createBody!.upstream).toEqual({
      host: 'huggingface.co',
      repo: 'deepseek-ai/DeepSeek-R1-Distill-Qwen-14B',
      commit: 'abc1234',
      file: 'Q4_K_M/model.gguf',
      url: '',
    });
    expect(createBody!.license).toEqual({
      spdx: 'MIT',
      evidenceUrl: 'https://huggingface.co/deepseek-ai/DeepSeek-R1-Distill-Qwen-14B/blob/main/LICENSE',
    });
    expect(createBody!.wantedVariants).toEqual(['Q4_K_M', 'Q8_0']);
    expect(createBody!.notes).toBe('Please add this model.');
    expect(Object.keys(createBody!).sort()).toEqual(['bucket', 'license', 'modelName', 'notes', 'upstream', 'wantedVariants']);
    expect(await screen.findByText('Request req-2026-0003 added for review.')).toBeTruthy();
    expect(await screen.findByText('DeepSeek R1 Distill')).toBeTruthy();
    expect(window.localStorage.length).toBe(0);
  });

  it('shows an unavailable board and retries without affecting the rest of the app', async () => {
    let calls = 0;
    fetchMock.mockImplementation(async (input: RequestInfo | URL) => {
      const url = requestUrl(input);
      if (url.pathname === '/api/requests') {
        calls += 1;
        if (calls === 1) return jsonResponse({ error: 'request board not configured' }, 503);
        return jsonResponse({ requests: [sampleRequest()] });
      }
      return jsonResponse({ error: 'not found' }, 404);
    });
    render(<ModelRequests />);
    expect(await screen.findByRole('heading', { name: 'Request board unavailable' })).toBeTruthy();
    expect(screen.getByText('request board not configured')).toBeTruthy();
    fireEvent.click(screen.getByRole('button', { name: 'Retry' }));
    expect(await screen.findByText('Demo Model')).toBeTruthy();
    expect(calls).toBe(2);
  });
});
