import { describe, it, expect, vi, afterEach } from 'vitest';
import { appState } from './appState.svelte';
import { api } from '../api/client';

describe('installClientErrorTelemetry', () => {
  afterEach(() => {
    vi.restoreAllMocks();
  });

  it('ignores benign ResizeObserver loop errors and reports real errors', () => {
    const reportSpy = vi.spyOn(api, 'reportClientLog').mockImplementation(() => {});
    appState.installClientErrorTelemetry();

    window.dispatchEvent(new ErrorEvent('error', {
      message: 'ResizeObserver loop completed with undelivered notifications.',
    }));
    window.dispatchEvent(new ErrorEvent('error', {
      message: 'ResizeObserver loop limit exceeded',
    }));
    expect(reportSpy).not.toHaveBeenCalled();

    window.dispatchEvent(new ErrorEvent('error', {
      message: 'Real uncaught error',
      filename: 'app.ts',
      lineno: 10,
      colno: 2,
    }));
    expect(reportSpy).toHaveBeenCalledTimes(1);
    expect(reportSpy).toHaveBeenCalledWith(expect.objectContaining({
      level: 'error',
      module: 'frontend',
      message: 'Real uncaught error',
    }));
  });
});
