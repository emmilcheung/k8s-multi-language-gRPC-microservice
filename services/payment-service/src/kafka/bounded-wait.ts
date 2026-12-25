/**
 * How long shutdown waits for Kafka. KafkaJS retries a call to a broker that
 * stopped answering for far longer than the termination grace period allows, and
 * the waits add up: relay, then consumer, then the trace flush.
 */
/** A send or a connect already under way. */
export const KAFKA_CALL_SHUTDOWN_MS = 3_000;
export const PRODUCER_DISCONNECT_SHUTDOWN_MS = 2_000;
/** Leaving the group first waits for the fetch under way, which takes up to 5 s. */
export const CONSUMER_DISCONNECT_SHUTDOWN_MS = 7_000;

export class AbandonedCallError extends Error {
  constructor(ms: number) {
    super(`Kafka call abandoned after ${ms}ms`);
    this.name = 'AbandonedCallError';
  }
}

/**
 * Settles as `work` does, or rejects once `ms` have passed. With a signal, the
 * time only starts when it aborts, so nothing is cut short while the service runs.
 *
 * `work` is not cancelled: it may still succeed or fail later, and both are
 * ignored. Use it for Kafka calls only, never for database or provider work.
 */
export function within<T>(work: Promise<T>, ms: number, signal?: AbortSignal): Promise<T> {
  return new Promise<T>((resolve, reject) => {
    let timer: NodeJS.Timeout | undefined;
    const start = () => {
      timer = setTimeout(() => reject(new AbandonedCallError(ms)), ms);
    };
    if (!signal || signal.aborted) start();
    else signal.addEventListener('abort', start, { once: true });

    const settled = () => {
      clearTimeout(timer);
      signal?.removeEventListener('abort', start);
    };
    work.then(
      (value) => {
        settled();
        resolve(value);
      },
      (err: unknown) => {
        settled();
        reject(err as Error);
      },
    );
  });
}
