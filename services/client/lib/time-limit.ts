/**
 * Rejects once `ms` have passed, whether or not `work` reacts to the signal.
 */
export async function withTimeLimit<T>(ms: number, work: (signal: AbortSignal) => Promise<T>): Promise<T> {
  const control = new AbortController();
  let timer: ReturnType<typeof setTimeout> | undefined;
  const expired = new Promise<never>((_, reject) => {
    timer = setTimeout(() => {
      const error = new Error(`No answer within ${ms} ms`);
      reject(error);
      control.abort(error);
    }, ms);
  });
  try {
    return await Promise.race([work(control.signal), expired]);
  } finally {
    clearTimeout(timer);
  }
}
