/**
 * The parts of an error that are safe to log while handling an event. Error
 * messages are left out: a failed database query puts its parameters, which are
 * the event's fields, into its message.
 */
export function safeErrorFields(err: unknown): { errorName: string; errorCode?: string } {
  if (!(err instanceof Error)) {
    return { errorName: typeof err };
  }
  const { code, cause } = err as Error & { code?: unknown; cause?: { code?: unknown } };
  const errorCode = cause?.code ?? code;
  return {
    errorName: err.name,
    ...(typeof errorCode === 'string' ? { errorCode } : {}),
  };
}
