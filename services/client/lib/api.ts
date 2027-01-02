// lib/api.ts
// Server-side API helpers for Server Components and Server Actions.
// Use lib/server-utils.ts for base() / authHeaders() in Server Actions.
// Client Components should use plain fetch() with relative URLs.

import { cookies } from "next/headers";
import { traceHeaders } from "@/lib/tracing";
import { ApiError } from "@/lib/api-error";
import { organizerAccountHeaders } from "@/lib/organizer-account";

// Paths whose responses are safe to cache via ISR (non-user-specific, read-only).
// All other paths use cache:"no-store" to prevent stale user-specific data.
const CACHEABLE_PATHS = ["/api/tickets"];

// Default ISR revalidation window in seconds for cacheable paths.
const ISR_REVALIDATE_SECONDS = 10;
const READ_RETRY_DELAYS_MS = [250, 500, 750, 1000, 1250, 1500];

function isCacheable(path: string): boolean {
  return CACHEABLE_PATHS.some((p) => path === p || path.startsWith(p + "?"));
}

function isRetryableReadMethod(method?: string): boolean {
  const normalized = (method ?? "GET").toUpperCase();
  return normalized === "GET" || normalized === "HEAD";
}

function parseRetryAfterMs(value: string | null): number | null {
  if (!value) return null;
  const seconds = Number.parseInt(value, 10);
  if (Number.isFinite(seconds) && seconds >= 0) {
    return seconds * 1000;
  }

  const dateMs = Date.parse(value);
  if (Number.isNaN(dateMs)) return null;

  return Math.max(0, dateMs - Date.now());
}

// ─── Server-side client (used in Server Components / Server Actions) ─────────

export async function serverApi<T = unknown>(
  path: string,
  options: RequestInit = {},
  // `retry: false` sends one request. Aborting the signal does not end the retry
  // waits below, so a caller with its own time limit may need to do without them.
  { retry = true }: { retry?: boolean } = {}
): Promise<T> {
  const base =
    (
      process.env.INTERNAL_API_URL ??
      process.env.NEXT_PUBLIC_API_URL ??
      "http://localhost:8080"
    ).replace(/\/$/, "");

  const cookieStore = await cookies();
  const token = cookieStore.get("token")?.value ?? "";

  // Use ISR for public ticket listings so the CDN / Next.js cache can serve
  // them without hitting the upstream on every request (P-03). All user-specific
  // or mutation paths bypass the cache entirely.
  const nextCacheOptions: RequestInit = token
    ? { cache: "no-store" }
    : isCacheable(path)
      ? { next: { revalidate: ISR_REVALIDATE_SECONDS } }
      : { cache: "no-store" };

  const headers =
    options.headers instanceof Headers
      ? Object.fromEntries(options.headers.entries())
      : (options.headers ?? {});

  const canRetry = retry && isRetryableReadMethod(options.method);
  // A fetch cached for everyone (next.revalidate) must not vary by the acting
  // account, so only per-request fetches carry the selector.
  const sharedCacheFetch =
    nextCacheOptions.next?.revalidate !== undefined ||
    options.next?.revalidate !== undefined;
  const accountHeaders = sharedCacheFetch ? {} : await organizerAccountHeaders();

  for (let attempt = 0; attempt <= READ_RETRY_DELAYS_MS.length; attempt += 1) {
    try {
      const res = await fetch(`${base}${path}`, {
        ...nextCacheOptions,
        ...options,
        headers: {
          "Content-Type": "application/json",
          ...traceHeaders(),
          ...accountHeaders,
          ...(token ? { Cookie: `token=${token}` } : {}),
          ...headers,
        },
      });

      if (!res.ok) {
        const shouldRetry =
          canRetry &&
          attempt < READ_RETRY_DELAYS_MS.length &&
          (res.status === 429 || res.status >= 500);
        if (shouldRetry) {
          const retryAfterMs = parseRetryAfterMs(res.headers.get("retry-after"));
          await new Promise((resolve) =>
            setTimeout(resolve, retryAfterMs ?? READ_RETRY_DELAYS_MS[attempt])
          );
          continue;
        }

        const body = await res.json().catch(() => ({}));
        throw new ApiError(res.status, body?.error?.message ?? res.statusText, body);
      }

      if (res.status === 204) return undefined as T;
      return res.json();
    } catch (error) {
      if (!canRetry || attempt === READ_RETRY_DELAYS_MS.length || error instanceof ApiError) {
        throw error;
      }

      await new Promise((resolve) => setTimeout(resolve, READ_RETRY_DELAYS_MS[attempt]));
    }
  }

  throw new Error(`Failed to fetch ${path}.`);
}

// ─── Shared error type ────────────────────────────────────────────────────────
// Re-exported from lib/api-error.ts so modules that must not pull in
// next/headers can import ApiError directly from there.
export { ApiError } from "./api-error";

