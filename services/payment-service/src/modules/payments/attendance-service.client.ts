import { Injectable, ServiceUnavailableException } from '@nestjs/common';
import { ConfigService } from '@nestjs/config';
import { InjectPinoLogger, PinoLogger } from 'nestjs-pino';
import { z } from 'zod';
import { safeErrorFields } from '../../common/logging/safe-error';

const DEFAULT_TIMEOUT_MS = 2_000;

const passUsageSchema = z.object({
  orderId: z.string(),
  passUsed: z.boolean(),
});

/**
 * GETs a JSON body, giving up `timeoutMs` after the call starts.
 *
 * AbortSignal.timeout is not enough: with `redirect: 'error'`, garbage collection
 * after the response headers can cut fetch off from the signal, and reading the
 * body then has no limit. So the deadline is our own, and it cancels the body.
 */
async function fetchJsonWithin(
  url: string,
  headers: Record<string, string>,
  timeoutMs: number,
): Promise<unknown> {
  const startedAt = performance.now();
  const expired = () => new DOMException(`No answer within ${timeoutMs} ms`, 'TimeoutError');
  const controller = new AbortController();
  let body: ReadableStreamDefaultReader<Uint8Array> | undefined;
  const cancelBody = () => void body?.cancel().catch(() => undefined);

  const read = async (): Promise<unknown> => {
    const response = await fetch(url, { headers, redirect: 'error', signal: controller.signal });
    body = response.body?.getReader();
    if (!response.ok) {
      throw new Error(`Pass usage lookup returned status ${response.status}`);
    }
    const chunks: Uint8Array[] = [];
    for (let part = await body?.read(); part && !part.done; part = await body?.read()) {
      chunks.push(part.value);
    }
    return JSON.parse(new TextDecoder().decode(Buffer.concat(chunks))) as unknown;
  };

  let timer: NodeJS.Timeout | undefined;
  const deadline = new Promise<never>((_, reject) => {
    timer = setTimeout(() => {
      reject(expired());
      controller.abort();
      cancelBody();
    }, timeoutMs);
  });

  try {
    const answer = await Promise.race([read(), deadline]);
    // A busy process can finish reading before the overdue timer gets to run.
    if (performance.now() - startedAt >= timeoutMs) {
      throw expired();
    }
    return answer;
  } finally {
    clearTimeout(timer);
    cancelBody();
  }
}

@Injectable()
export class AttendanceServiceClient {
  constructor(
    @InjectPinoLogger(AttendanceServiceClient.name)
    private readonly logger: PinoLogger,
    private readonly config: ConfigService,
  ) {}

  /**
   * Whether any pass issued for the order has been used to enter.
   *
   * Only a well-formed answer about this order counts. Anything else throws, so
   * an unanswered question is never read as "not used". There is no retry: the
   * buyer is waiting and can ask again.
   */
  async hasUsedPass(orderId: string, userId: string, userIdSig?: string): Promise<boolean> {
    const baseUrl = this.config.getOrThrow<string>('ATTENDANCE_SERVICE_URL').replace(/\/$/, '');
    const timeoutMs = this.config.get<number>('ATTENDANCE_SERVICE_TIMEOUT_MS', DEFAULT_TIMEOUT_MS);
    const headers: Record<string, string> = { 'X-User-Id': userId };
    if (userIdSig) {
      headers['X-User-Id-Sig'] = userIdSig;
    }

    try {
      const usage = passUsageSchema.parse(
        await fetchJsonWithin(
          `${baseUrl}/internal/orders/${encodeURIComponent(orderId)}/pass-usage`,
          headers,
          timeoutMs,
        ),
      );
      if (usage.orderId !== orderId) {
        throw new Error('Pass usage answer is about another order');
      }
      return usage.passUsed;
    } catch (err) {
      this.logger.warn({ orderId, ...safeErrorFields(err) }, 'Pass usage lookup failed');
      throw new ServiceUnavailableException({
        error: {
          code: 'PASS_CHECK_UNAVAILABLE',
          message: 'We cannot check your passes right now. Try again later.',
        },
      });
    }
  }
}
