import { afterEach, beforeEach, expect, it, vi } from "vitest";
import { executeQuery } from "@/lib/graphql/execute";
import { ZoneBalancesDocument } from "@/lib/graphql/generated";
import { withTimeLimit } from "@/lib/time-limit";

vi.mock("@/lib/server-utils", () => ({ getValidAccessToken: async () => null }));
vi.mock("@/lib/organizer-account", () => ({
  ORGANIZER_ACCOUNT_HEADER: "x-account", organizerAccountHeaders: async () => ({}),
}));

beforeEach(() => { vi.useFakeTimers(); });
afterEach(() => { vi.unstubAllGlobals(); vi.useRealTimers(); });

const read = (ms: number) => withTimeLimit(ms, signal => executeQuery(ZoneBalancesDocument, { id: "plan" }, { signal }));

it("stops retrying once the time limit has passed", async () => {
  const send = vi.fn().mockRejectedValue(new TypeError("fetch failed"));
  vi.stubGlobal("fetch", send);
  const result = expect(read(300)).rejects.toThrow("No answer within 300 ms");
  await vi.advanceTimersByTimeAsync(300);
  await result;
  const sent = send.mock.calls.length;
  expect(sent).toBeGreaterThan(0);
  await vi.advanceTimersByTimeAsync(60_000);
  expect(send).toHaveBeenCalledTimes(sent);
});

it("cancels the request in flight", async () => {
  let signal: AbortSignal | null | undefined;
  vi.stubGlobal("fetch", vi.fn((_: string, init: RequestInit) => {
    signal = init.signal;
    return new Promise(() => {});
  }));
  const result = expect(read(300)).rejects.toThrow("No answer within 300 ms");
  await vi.advanceTimersByTimeAsync(0);
  expect(signal?.aborted).toBe(false);
  await vi.advanceTimersByTimeAsync(300);
  await result;
  expect(signal?.aborted).toBe(true);
});

it("returns the answer that arrives in time", async () => {
  vi.stubGlobal("fetch", vi.fn(async () => Response.json({ data: { seatingPlan: null } })));
  await expect(read(300)).resolves.toEqual({ seatingPlan: null });
  expect(vi.getTimerCount()).toBe(0);
});
