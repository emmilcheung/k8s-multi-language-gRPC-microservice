import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest';
import { AbandonedCallError, within } from './bounded-wait';

describe('within', () => {
  beforeEach(() => {
    vi.useFakeTimers();
  });
  afterEach(() => {
    vi.useRealTimers();
  });

  it('should settle as the call does and leave no timer behind', async () => {
    await expect(within(Promise.resolve('sent'), 1000)).resolves.toBe('sent');
    await expect(within(Promise.reject(new Error('refused')), 1000)).rejects.toThrow('refused');
    expect(vi.getTimerCount()).toBe(0);
  });

  it('should give up on a call that does not settle in time, and ignore it later', async () => {
    let fail!: (err: Error) => void;
    const call = new Promise<void>((_, reject) => (fail = reject));
    const result = expect(within(call, 1000)).rejects.toBeInstanceOf(AbandonedCallError);

    await vi.advanceTimersByTimeAsync(1000);
    await result;
    // Vitest fails the run on an unhandled rejection.
    fail(new Error('too late'));
    await vi.advanceTimersByTimeAsync(0);
  });

  it('should only count the time once the signal has aborted', async () => {
    const shutdown = new AbortController();
    const settled = vi.fn();
    within(new Promise<void>(() => undefined), 1000, shutdown.signal).catch(settled);

    await vi.advanceTimersByTimeAsync(60_000);
    expect(settled).not.toHaveBeenCalled();

    shutdown.abort();
    await vi.advanceTimersByTimeAsync(1000);
    expect(settled).toHaveBeenCalledOnce();
  });
});
