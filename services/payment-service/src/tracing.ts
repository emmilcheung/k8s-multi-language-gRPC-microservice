/**
 * OpenTelemetry SDK bootstrap — must be required before any other module.
 *
 * Loaded via NODE_OPTIONS="--require ./dist/tracing" in the Dockerfile CMD so it
 * runs before NestJS bootstraps any module. When OTEL_EXPORTER_OTLP_ENDPOINT is
 * not set the SDK still exports, over OTLP/HTTP to localhost:4318. Set
 * OTEL_SDK_DISABLED=true to switch telemetry off. The service starts either way.
 */

import { NodeSDK } from '@opentelemetry/sdk-node';
import { getNodeAutoInstrumentations } from '@opentelemetry/auto-instrumentations-node';
import { OTLPTraceExporter } from '@opentelemetry/exporter-trace-otlp-grpc';
import { resourceFromAttributes } from '@opentelemetry/resources';
import {
  SEMRESATTRS_SERVICE_NAME,
  SEMRESATTRS_SERVICE_VERSION,
} from '@opentelemetry/semantic-conventions';

const serviceName = process.env.OTEL_SERVICE_NAME ?? 'payment-service';
const collectorUrl = process.env.OTEL_EXPORTER_OTLP_ENDPOINT;

const sdk = new NodeSDK({
  resource: resourceFromAttributes({
    [SEMRESATTRS_SERVICE_NAME]: serviceName,
    [SEMRESATTRS_SERVICE_VERSION]: process.env.npm_package_version ?? '0.0.0',
  }),
  // Set the gRPC exporter only when a collector URL is provided.
  // When absent the SDK uses its default exporter (see the comment at the top).
  traceExporter: collectorUrl ? new OTLPTraceExporter({ url: collectorUrl }) : undefined,
  instrumentations: [
    getNodeAutoInstrumentations({
      // Disable fs instrumentation — it is very noisy and low value
      '@opentelemetry/instrumentation-fs': { enabled: false },
    }),
  ],
});

sdk.start();

/** Flushes pending traces. main.ts calls it once the application has closed. */
export function shutdownTracing(): Promise<void> {
  return sdk.shutdown().catch((err: unknown) => console.error('OTel shutdown error', err));
}
