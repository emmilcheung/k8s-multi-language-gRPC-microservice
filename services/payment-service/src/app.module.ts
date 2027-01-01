import { Module } from '@nestjs/common';
import { ConfigModule, ConfigService } from '@nestjs/config';
import { ScheduleModule } from '@nestjs/schedule';
import { LoggerModule } from 'nestjs-pino';
import { z } from 'zod';
import { trace } from '@opentelemetry/api';
import { DatabaseModule } from './database/database.module';
import { SecurityModule } from './common/security/security.module';
import { PaymentsModule } from './modules/payments/payments.module';
import { HealthModule } from './modules/health/health.module';
import { MetricsModule } from './modules/metrics/metrics.module';
import { OrdersConsumer } from './kafka/orders.consumer';
import { PaymentGraphQLModule } from './graphql/graphql.module';
import { refundConfigIssue } from './modules/payments/refund-provider';

const envSchema = z
  .object({
    NODE_ENV: z.enum(['development', 'test', 'production']).default('development'),
    PORT: z.coerce.number().int().min(1).max(65535).default(3001),
    DATABASE_URL: z.string(),
    DB_POOL_MAX: z.coerce.number().int().positive().default(12),
    ATTENDANCE_SERVICE_URL: z.string().url(),
    ATTENDANCE_SERVICE_TIMEOUT_MS: z.coerce.number().int().positive().default(2_000),
    ORDER_SERVICE_URL: z.string().url(),
    ORDER_SERVICE_TIMEOUT_MS: z.coerce.number().int().positive().default(5_000),
    ORDER_SERVICE_RETRY_ATTEMPTS: z.coerce.number().int().min(0).max(5).default(2),
    ORDER_SERVICE_RETRY_BASE_DELAY_MS: z.coerce.number().int().min(0).default(100),
    ORDER_SERVICE_CIRCUIT_BREAKER_FAILURE_THRESHOLD: z.coerce.number().int().positive().default(3),
    ORDER_SERVICE_CIRCUIT_BREAKER_RESET_TIMEOUT_MS: z.coerce
      .number()
      .int()
      .positive()
      .default(30_000),
    STRIPE_SECRET_KEY: z.string(),
    STRIPE_WEBHOOK_SECRET: z.string().optional(),
    KAFKA_BROKERS: z.string(),
    KAFKA_SECURITY_PROTOCOL: z
      .enum(['PLAINTEXT', 'SSL', 'SASL_PLAINTEXT', 'SASL_SSL'])
      .default('PLAINTEXT'),
    KAFKA_SASL_MECHANISM: z.enum(['PLAIN', 'SCRAM-SHA-256', 'SCRAM-SHA-512']).optional(),
    KAFKA_SASL_USERNAME: z.string().optional(),
    KAFKA_SASL_PASSWORD: z.string().optional(),
    X_USER_ID_SIGNING_KEY: z.string().optional().default(''),
    REFUND_PROVIDER: z.enum(['simulated', 'stripe']).default('simulated'),
    REFUND_ALLOW_LIVE: z
      .enum(['true', 'false'])
      .default('false')
      .transform((v) => v === 'true'),
  })
  .superRefine((config, ctx) => {
    const refundIssue = refundConfigIssue(config);
    if (refundIssue) {
      ctx.addIssue({
        code: z.ZodIssueCode.custom,
        path: ['REFUND_PROVIDER'],
        message: refundIssue,
      });
    }

    if (
      config.NODE_ENV === 'production' &&
      (!config.X_USER_ID_SIGNING_KEY || config.X_USER_ID_SIGNING_KEY.length < 32)
    ) {
      ctx.addIssue({
        code: z.ZodIssueCode.custom,
        path: ['X_USER_ID_SIGNING_KEY'],
        message: 'X_USER_ID_SIGNING_KEY must be at least 32 characters in production',
      });
    }

    if (config.NODE_ENV === 'production' && !config.STRIPE_WEBHOOK_SECRET) {
      ctx.addIssue({
        code: z.ZodIssueCode.custom,
        path: ['STRIPE_WEBHOOK_SECRET'],
        message: 'STRIPE_WEBHOOK_SECRET is required in production',
      });
    }

    if (
      (config.KAFKA_SECURITY_PROTOCOL === 'SASL_PLAINTEXT' ||
        config.KAFKA_SECURITY_PROTOCOL === 'SASL_SSL') &&
      (!config.KAFKA_SASL_MECHANISM || !config.KAFKA_SASL_USERNAME || !config.KAFKA_SASL_PASSWORD)
    ) {
      ctx.addIssue({
        code: z.ZodIssueCode.custom,
        path: ['KAFKA_SECURITY_PROTOCOL'],
        message:
          'KAFKA_SASL_MECHANISM, KAFKA_SASL_USERNAME, and KAFKA_SASL_PASSWORD are required for SASL Kafka',
      });
    }
  });

/** Inject the active OTel traceId and spanId into every pino log line. */
function otelMixin(): Record<string, string> {
  const span = trace.getActiveSpan();
  if (!span) return {};

  const ctx = (span as { spanContext(): { traceId: string; spanId: string } }).spanContext();

  return { traceId: ctx.traceId, spanId: ctx.spanId };
}

@Module({
  imports: [
    // ── Config ──────────────────────────────────────────────────────────────
    // Validates all required env vars at startup — fails loudly if missing
    ConfigModule.forRoot({
      isGlobal: true,
      validate: (config: Record<string, unknown>) => {
        const result = envSchema.safeParse(config);
        if (!result.success) {
          throw new Error(
            `Config validation failed:\n${result.error.issues
              .map((e) => `  ${e.path.join('.')}: ${e.message}`)
              .join('\n')}`,
          );
        }
        return result.data;
      },
    }),

    // ── Structured JSON logging (pino) ───────────────────────────────────────
    LoggerModule.forRootAsync({
      inject: [ConfigService],
      useFactory: (config: ConfigService) => ({
        pinoHttp: {
          level: config.get('NODE_ENV') === 'production' ? 'info' : 'debug',
          transport:
            config.get('NODE_ENV') !== 'production'
              ? { target: 'pino-pretty', options: { colorize: true } }
              : undefined,
          // Inject OTel traceId + spanId into every log line
          mixin: otelMixin,
          redact: [
            'req.headers.authorization',
            'req.headers.cookie',
            'req.headers["x-user-id-sig"]',
          ],
          serializers: {
            req(req: { method: string; url: string }) {
              return { method: req.method, url: req.url };
            },
          },
        },
      }),
    }),

    // ── Feature modules ──────────────────────────────────────────────────────
    DatabaseModule,
    SecurityModule,
    ScheduleModule.forRoot(),
    PaymentsModule,
    HealthModule,
    MetricsModule,
    PaymentGraphQLModule,
  ],
  // OrdersConsumer lives at app level so tests can exclude it without touching PaymentsModule
  providers: [OrdersConsumer],
})
export class AppModule {}
