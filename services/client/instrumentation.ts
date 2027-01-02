/**
 * Next.js built-in instrumentation hook.
 * This file is loaded once by the Next.js runtime before any page or API route.
 * @vercel/otel auto-wires the OTel SDK with sensible defaults for Next.js App Router.
 *
 * Set OTEL_EXPORTER_OTLP_ENDPOINT at runtime to export traces to a collector.
 * When it is not set, traces are still exported, to the OTLP default on
 * localhost:4318. Set OTEL_SDK_DISABLED=true to export nothing.
 */
import { registerOTel } from '@vercel/otel';

export function register() {
  registerOTel({
    serviceName: process.env.OTEL_SERVICE_NAME ?? 'client',
  });
}
