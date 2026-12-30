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
      const response = await fetch(
        `${baseUrl}/internal/orders/${encodeURIComponent(orderId)}/pass-usage`,
        { headers, redirect: 'error', signal: AbortSignal.timeout(timeoutMs) },
      );
      if (!response.ok) {
        throw new Error(`Pass usage lookup returned status ${response.status}`);
      }
      const usage = passUsageSchema.parse(await response.json());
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
