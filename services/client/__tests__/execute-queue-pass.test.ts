// The gateway checks the waiting-room pass on purchase writes. A server action
// calls it from the server, so the buyer's pass has to be passed on by hand.
import { beforeEach, describe, expect, it, vi } from "vitest";

const jar = new Map<string, string>();
const createGraphQLClientMock = vi.fn();

vi.mock("next/headers", () => ({
  cookies: async () => ({
    get: (name: string) => (jar.has(name) ? { value: jar.get(name)! } : undefined),
  }),
}));
vi.mock("@/lib/graphql-client", () => ({
  createGraphQLClient: (...args: unknown[]) => createGraphQLClientMock(...args),
  toApiError: (e: unknown) => e,
}));
vi.mock("@/lib/server-utils", () => ({ getValidAccessToken: async () => "access.jwt.sig" }));
vi.mock("@/lib/organizer-account", () => ({
  ORGANIZER_ACCOUNT_HEADER: "x-organizer-account",
  organizerAccountHeaders: async () => ({}),
}));

import { executeMutation, executeQuery } from "@/lib/graphql/execute";

const document = {} as never;
const sentCookie = () => createGraphQLClientMock.mock.calls[0][0];

describe("waiting-room pass on server-side GraphQL calls", () => {
  beforeEach(() => {
    jar.clear();
    createGraphQLClientMock.mockReset().mockReturnValue({
      mutation: () => ({ toPromise: async () => ({ data: {} }) }),
      query: () => ({ toPromise: async () => ({ data: {} }) }),
    });
  });

  it("sends the buyer's pass with a mutation", async () => {
    jar.set("qq_pass", "eyJ4IjoxfQ.c2ln_-");
    await executeMutation(document, {});
    expect(sentCookie()).toBe("token=access.jwt.sig; qq_pass=eyJ4IjoxfQ.c2ln_-");
  });

  it("sends only the session when there is no pass or it is not one", async () => {
    await executeMutation(document, {});
    expect(sentCookie()).toBe("token=access.jwt.sig");
    createGraphQLClientMock.mockClear();
    jar.set("qq_pass", "a.b; token=someone-else");
    await executeMutation(document, {});
    expect(sentCookie()).toBe("token=access.jwt.sig");
  });

  it("does not send the pass with a query", async () => {
    jar.set("qq_pass", "a.b");
    await executeQuery(document, {});
    expect(sentCookie()).toBe("token=access.jwt.sig");
  });
});
