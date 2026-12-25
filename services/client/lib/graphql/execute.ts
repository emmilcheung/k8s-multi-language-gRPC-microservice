import { cookies } from "next/headers";
import type { TypedDocumentNode } from "@graphql-typed-document-node/core";
import type { AnyVariables, OperationContext } from "urql";
import { createGraphQLClient, toApiError } from "@/lib/graphql-client";
import { getValidAccessToken } from "@/lib/server-utils";
import { ORGANIZER_ACCOUNT_HEADER, organizerAccountHeaders } from "@/lib/organizer-account";
import { ACCESS_TOKEN_COOKIE } from "@/lib/session-cookies";

interface ExecuteOptions {
  /** Forwarded cookie header. Defaults to a fresh access token from server state. */
  cookie?: string;
  /** Reserved for future Next.js fetch revalidate tag wiring. */
  revalidate?: number;
  /** Optional wall-clock timeout override for this operation. */
  timeoutMs?: number;
  /** Acting organizer account for this call; used when no account is remembered yet. */
  accountId?: string;
}

async function accountHeaders(accountId?: string): Promise<Record<string, string>> {
  return accountId ? { [ORGANIZER_ACCOUNT_HEADER]: accountId } : organizerAccountHeaders();
}

async function resolveCookie(provided?: string): Promise<string | undefined> {
  if (provided) return provided;
  const token = await getValidAccessToken();
  return token ? `${ACCESS_TOKEN_COOKIE}=${token}` : undefined;
}

// The gateway checks the waiting-room pass on purchase writes, and a server
// action's request to it carries only the cookies added here. The shape check
// keeps a crafted cookie value from adding cookies of its own.
async function withQueuePass(cookie: string | undefined): Promise<string | undefined> {
  const pass = (await cookies()).get(process.env.QUEUE_PASS_COOKIE || "qq_pass")?.value;
  if (!pass || !/^[A-Za-z0-9_-]+\.[A-Za-z0-9_-]+$/.test(pass)) return cookie;
  return [cookie, `qq_pass=${pass}`].filter(Boolean).join("; ");
}

/**
 * Execute a typed GraphQL query from a Server Component.
 *
 * Throws ApiError on failure so Server Components can use try/catch +
 * `notFound()` in the same shape they do for serverApi() today.
 */
export async function executeQuery<TData, TVariables extends AnyVariables>(
  document: TypedDocumentNode<TData, TVariables>,
  variables: TVariables,
  options: ExecuteOptions = {},
): Promise<TData> {
  const cookie = await resolveCookie(options.cookie);
  const client = createGraphQLClient(cookie, options.timeoutMs, await accountHeaders(options.accountId));
  const context: Partial<OperationContext> = {
    requestPolicy: "network-only",
  };
  const result = await client.query(document, variables, context).toPromise();
  if (result.error) throw toApiError(result.error);
  if (result.data === undefined) {
    throw new Error("GraphQL query returned no data");
  }
  return result.data;
}

// Re-export the cookie-free query helper so callers that don't need ISR-safety
// can import from either this file or lib/graphql/execute-public.ts.
// The page at app/tickets/[ticketId]/page.tsx imports directly from
// execute-public.ts to avoid pulling this module's cookies() import into the
// ISR render tree.
export { executePublicQuery } from "./execute-public";

/**
 * Execute a typed GraphQL mutation from a Server Action.
 *
 * Returns the raw data on success; throws ApiError on failure so Server
 * Actions can wrap with their usual { error: string } translation.
 */
export async function executeMutation<TData, TVariables extends AnyVariables>(
  document: TypedDocumentNode<TData, TVariables>,
  variables: TVariables,
  options: ExecuteOptions = {},
): Promise<TData> {
  const cookie = await withQueuePass(await resolveCookie(options.cookie));
  const client = createGraphQLClient(cookie, options.timeoutMs, await accountHeaders(options.accountId));
  const result = await client.mutation(document, variables).toPromise();
  if (result.error) throw toApiError(result.error);
  if (result.data === undefined) {
    throw new Error("GraphQL mutation returned no data");
  }
  return result.data;
}
