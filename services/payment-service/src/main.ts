// Must stay the first import: instrumentation has to load before what it patches.
import { shutdownTracing } from './tracing';
import { NestFactory } from '@nestjs/core';
import { type INestApplication, ValidationPipe } from '@nestjs/common';
import { Logger } from 'nestjs-pino';
import { setTimeout as delay } from 'timers/promises';
import { AppModule } from './app.module';
import { GlobalExceptionFilter } from './common/filters/global-exception.filter';

// Swallow Kafka broker-unreachable errors that escape KafkaJS's internal retry
// mechanism. When Kafka is disabled in local dev, KafkaJSNumberOfRetriesExceeded is
// thrown asynchronously after onModuleInit returns. Depending on the Node.js version
// this surfaces as either an unhandledRejection or an uncaughtException — catch both.
function isKafkaUnavailableError(reason: unknown): boolean {
  const name = (reason as { name?: string })?.name ?? '';
  const message = (reason as { message?: string })?.message ?? String(reason);
  return name.startsWith('KafkaJS') || message.includes('ECONNREFUSED');
}

// Within the chart's 30 second termination grace period, so that a stuck
// shutdown ends with a log line rather than a silent SIGKILL.
const SHUTDOWN_DEADLINE_MS = 25_000;
const TRACE_FLUSH_DEADLINE_MS = 3_000;
let shuttingDown = false;

process.on('unhandledRejection', (reason: unknown) => {
  if (isKafkaUnavailableError(reason)) {
    const name = (reason as { name?: string })?.name ?? '';
    const msg = (reason as { message?: string })?.message ?? String(reason);
    console.warn(
      '[payment-service] Kafka unavailable (unhandledRejection), ignoring:',
      name,
      msg.slice(0, 120),
    );
    return;
  }
  console.error('[payment-service] Unhandled rejection:', reason);
  // The process is already leaving; exiting here would cut the cleanup short.
  if (!shuttingDown) process.exit(1);
});

process.on('uncaughtException', (err: Error) => {
  if (isKafkaUnavailableError(err)) {
    console.warn(
      '[payment-service] Kafka unavailable (uncaughtException), ignoring:',
      err.name,
      err.message.slice(0, 120),
    );
    return;
  }
  console.error('[payment-service] Uncaught exception:', err);
  if (!shuttingDown) process.exit(1);
});

async function bootstrap(): Promise<INestApplication> {
  const app = await NestFactory.create(AppModule, {
    bufferLogs: true,
    // rawBody: true enables req.rawBody on every request — required for Stripe
    // webhook signature verification (stripe.webhooks.constructEvent needs raw Buffer).
    rawBody: true,
  });

  // Use pino as the global logger
  app.useLogger(app.get(Logger));

  // Global validation pipe — strip unknown fields
  app.useGlobalPipes(
    new ValidationPipe({
      whitelist: true,
      forbidNonWhitelisted: true,
      transform: true,
    }),
  );

  // Global exception filter — enforces standard error response shape.
  // Resolved via DI so the filter can inject PinoLogger for structured error logging.
  app.useGlobalFilters(new GlobalExceptionFilter(app.get(Logger)));

  const port = process.env.PORT ?? 3001;
  await app.listen(port);
  return app;
}

/**
 * Closes the application: running requests and the record in progress finish,
 * the consumer and the outbox relay stop, and then Postgres closes.
 */
async function shutDown(signal: string, started: Promise<INestApplication>): Promise<void> {
  if (shuttingDown) return;
  shuttingDown = true;
  console.log(`[payment-service] ${signal} received, shutting down`);
  setTimeout(() => {
    console.error('[payment-service] Shutdown timed out');
    process.exit(1);
  }, SHUTDOWN_DEADLINE_MS).unref();

  try {
    // A signal during startup waits for it to finish first.
    const app = await started;
    await app.close();
    await Promise.race([
      shutdownTracing(),
      delay(TRACE_FLUSH_DEADLINE_MS, undefined, { ref: false }),
    ]);
  } catch (err) {
    console.error('[payment-service] Shutdown failed:', err);
    process.exit(1);
  }
  console.log('[payment-service] Shutdown complete');
  process.exit(0);
}

// Registered before startup: as PID 1 in a container, node ignores a signal it
// has no handler for.
const started = bootstrap();
for (const signal of ['SIGTERM', 'SIGINT'] as const) {
  process.on(signal, () => void shutDown(signal, started));
}
