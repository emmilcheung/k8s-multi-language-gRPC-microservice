// @vitest-environment node
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";
import { createHmac } from "node:crypto";
import { NextRequest } from "next/server";
import { proxy } from "@/proxy";

const SECRET = "k".repeat(32);
const TICKET = "aaaaaaaa-0000-4000-8000-000000000001";

function admission(): string {
  const body = Buffer.from(JSON.stringify({ Eid: "E1", Mid: "m", Iat: 1, Exp: 9999999999, Nonce: "n" }))
    .toString("base64url");
  return `${body}.${createHmac("sha256", SECRET).update(body).digest("base64url")}`;
}

const visit = (path: string, cookie = "") =>
  proxy(new NextRequest(`http://app.test${path}`, { headers: cookie ? { cookie } : {} }));

describe("waiting room in the proxy", () => {
  beforeEach(() => {
    vi.stubEnv("QUEUE_GATE_ARMED", "true");
    vi.stubEnv("QUEUE_EVENT_ID", "E1");
    vi.stubEnv("QUEUE_TICKET_ID", TICKET);
    vi.stubEnv("QUEUE_HMAC_SECRET", SECRET);
    vi.stubEnv("QUEUE_URL", "http://queue.test");
    vi.stubGlobal("fetch", vi.fn().mockResolvedValue(new Response("{}", { status: 409 })));
  });
  afterEach(() => {
    vi.unstubAllEnvs();
    vi.unstubAllGlobals();
  });

  it("sends the queued event to the waiting room and leaves the door scanner open", async () => {
    expect((await visit(`/tickets/${TICKET}`)).headers.get("location")).toContain("http://queue.test/wait");
    expect((await visit("/scan")).headers.get("location")).toBeNull();
  });

  it("drops a spent admission on an open page without queueing the visitor", async () => {
    const res = await visit("/scan", `token=t.t.t; qq_admit=${admission()}`);
    expect(res.headers.get("location")).toBe("http://app.test/scan");
    expect(res.cookies.get("qq_admit")?.value).toBe("");
  });

  it("returns a refused admission on the queued event to the waiting room", async () => {
    const res = await visit(`/tickets/${TICKET}`, `token=t.t.t; qq_admit=${admission()}`);
    expect(res.headers.get("location")).toContain("http://queue.test/wait");
  });
});
