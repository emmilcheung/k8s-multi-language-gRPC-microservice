import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";
import { act, cleanup, render, screen } from "@testing-library/react";
import { ApiError } from "@/lib/api-error";

const executeQueryMock = vi.fn();
const serverApiMock = vi.fn();
const refreshMock = vi.fn();

vi.mock("@/lib/graphql/execute", () => ({ executeQuery: (...args: unknown[]) => executeQueryMock(...args) }));
vi.mock("@/lib/api", () => ({ serverApi: (...args: unknown[]) => serverApiMock(...args) }));
vi.mock("next/headers", () => ({
  cookies: vi.fn().mockResolvedValue({ get: () => ({ value: "token" }), toString: () => "token=buyer" }),
}));
vi.mock("next/navigation", () => ({
  notFound: () => {
    throw new Error("NOT_FOUND");
  },
  redirect: (to: string) => {
    throw new Error(`REDIRECT ${to}`);
  },
  useRouter: () => ({ refresh: refreshMock }),
}));
vi.mock("@/app/actions/orders", () => ({ initiateTransfer: vi.fn() }));
vi.mock("@/components/pass-wake-lock", () => ({ PassWakeLock: () => null }));

import AdmissionPage from "@/app/tickets/[ticketId]/admission/page";
import TransferPage from "@/app/orders/[orderId]/transfer/page";
import { seatParts } from "@/lib/admission-passes";

function order(overrides: Record<string, unknown> = {}) {
  return { id: "order-1", status: "COMPLETE", quantity: 2, ticket: { id: "ticket-1", title: "Concert" }, ...overrides };
}

function held(number: number, overrides: Record<string, unknown> = {}) {
  return {
    number,
    seatId: null,
    pass: {
      id: `cred-${number}`,
      ticketId: "ticket-1",
      orderId: "order-1",
      eventId: "ticket-1",
      status: "ISSUED",
      issuedAt: "2026-07-26T00:00:00Z",
      usedAt: null,
      qrToken: `token-${number}`,
      transferState: "NONE",
      ...overrides,
    },
  };
}

function passes(list: ReturnType<typeof held>[], extra: Record<string, unknown> = {}) {
  return { admissionPasses: { passes: list, issuedCount: list.length, notHeld: false, ...extra } };
}

/** The pass lookup answers with `result`; the event details lookup finds nothing. */
function lookup(result: unknown) {
  executeQueryMock.mockReset();
  if (result instanceof Error) executeQueryMock.mockRejectedValueOnce(result);
  else executeQueryMock.mockResolvedValueOnce(result);
  executeQueryMock.mockResolvedValue({ ticket: null });
}

async function admission(searchParams: { orderId?: string; pass?: string } = { orderId: "order-1" }) {
  render(
    await AdmissionPage({
      params: Promise.resolve({ ticketId: "ticket-1" }),
      searchParams: Promise.resolve(searchParams),
    })
  );
}

async function transfer(searchParams: { pass?: string } = {}) {
  render(
    await TransferPage({
      params: Promise.resolve({ orderId: "order-1" }),
      searchParams: Promise.resolve(searchParams),
    })
  );
}

const qrToken = () => screen.getByRole("img", { name: /admission qr code/i }).getAttribute("data-qr-token");

beforeEach(() => {
  vi.clearAllMocks();
  serverApiMock.mockResolvedValue(order());
});
afterEach(() => {
  cleanup();
  vi.useRealTimers();
});

describe("admission page", () => {
  it("should open the pass named in the address with its own code", async () => {
    lookup(passes([held(1), held(2)]));
    await admission({ orderId: "order-1", pass: "cred-2" });

    expect(qrToken()).toBe("token-2");
    expect(screen.getByRole("link", { name: "Show Pass 01" })).toHaveAttribute(
      "href",
      "/tickets/ticket-1/admission?orderId=order-1&pass=cred-1"
    );
  });

  it("should show a received pass when the order belongs to someone else", async () => {
    serverApiMock.mockRejectedValue(new ApiError(403, "no"));
    lookup(passes([held(2)]));
    await admission({});

    expect(qrToken()).toBe("token-2");
    expect(screen.queryByRole("link", { name: /transfer/i })).not.toBeInTheDocument();
  });

  it("should say payment was received and refresh by itself while passes are being issued", async () => {
    vi.useFakeTimers();
    lookup(passes([]));
    await admission();

    expect(screen.getByRole("heading", { name: /payment received — preparing your tickets/i })).toBeInTheDocument();
    await act(() => vi.advanceTimersByTimeAsync(3000));
    expect(refreshMock).toHaveBeenCalledTimes(1);
    // It gives up eventually, and says how to get help.
    for (let i = 0; i < 25; i++) await act(() => vi.advanceTimersByTimeAsync(3000));
    expect(refreshMock).toHaveBeenCalledTimes(20);
    expect(screen.getByText(/taking longer than usual/i)).toBeInTheDocument();
    expect(screen.getByRole("button", { name: /check again/i })).toBeInTheDocument();
  });

  it("should keep the issued passes open while the rest are being prepared", async () => {
    lookup(passes([held(1)]));
    await admission();

    expect(qrToken()).toBe("token-1");
    expect(screen.getByText(/1 more ticket is being prepared/i)).toBeInTheDocument();
  });

  it("should not claim payment before the order is complete", async () => {
    serverApiMock.mockResolvedValue(order({ status: "AWAITING_PAYMENT" }));
    lookup(passes([]));
    await admission();

    expect(screen.getByRole("heading", { name: /waiting for payment to be confirmed/i })).toBeInTheDocument();
    expect(screen.queryByText(/payment received/i)).not.toBeInTheDocument();
  });

  it("should offer a retry when the passes cannot be looked up", async () => {
    lookup(new ApiError(502, "Failed to fetch"));
    await admission();

    expect(screen.getByRole("heading", { name: /couldn't load your tickets/i })).toBeInTheDocument();
    expect(screen.getByRole("link", { name: /try again/i })).toHaveAttribute(
      "href",
      "/tickets/ticket-1/admission?orderId=order-1"
    );
  });

  it("should offer a retry when the order cannot be checked and there are no passes", async () => {
    serverApiMock.mockRejectedValue(new ApiError(503, "down"));
    lookup(passes([]));
    await admission();

    expect(screen.getByRole("heading", { name: /couldn't load your tickets/i })).toBeInTheDocument();
  });

  it("should say there is no access to another account's order", async () => {
    serverApiMock.mockRejectedValue(new ApiError(403, "no"));
    lookup(passes([], { notHeld: true }));
    await admission();

    expect(screen.getByRole("heading", { name: /don't have access/i })).toBeInTheDocument();
  });

  it("should say the passes are not in this account when the buyer sent them all", async () => {
    lookup(passes([], { notHeld: true }));
    await admission();

    expect(screen.getByRole("heading", { name: /no passes in your account/i })).toBeInTheDocument();
  });

  it("should be not found when the order does not exist", async () => {
    serverApiMock.mockRejectedValue(new ApiError(404, "gone"));
    lookup(passes([]));
    await expect(admission()).rejects.toThrow("NOT_FOUND");
  });
});

describe("transfer page", () => {
  it("should pick nothing until the user chooses among several passes", async () => {
    lookup(passes([held(1), held(2)]));
    await transfer();

    expect(screen.queryByLabelText(/their email/i)).not.toBeInTheDocument();
    expect(screen.getByRole("link", { name: /pass 02/i })).toHaveAttribute(
      "href",
      "/orders/order-1/transfer?pass=cred-2"
    );
  });

  it("should send the pass the user picked", async () => {
    lookup(passes([held(1), held(2)]));
    await transfer({ pass: "cred-2" });

    expect(screen.getByLabelText(/their email/i)).toBeInTheDocument();
    expect(document.querySelector('input[name="credentialId"]')).toHaveValue("cred-2");
  });

  it.each([
    [{ status: "USED" }, /already been used/i],
    [{ transferState: "PENDING" }, /transfer pending recipient acceptance/i],
  ])("should not offer to send a pass that is %o", async (state, reason) => {
    lookup(passes([held(1, state), held(2)]));
    await transfer({ pass: "cred-1" });

    expect(screen.queryByLabelText(/their email/i)).not.toBeInTheDocument();
    expect(screen.getByRole("status")).toHaveTextContent(reason);
  });

  it("should tell no access apart from a failed lookup", async () => {
    serverApiMock.mockRejectedValueOnce(new ApiError(403, "no"));
    await transfer();
    expect(screen.getByRole("heading", { name: /don't have access/i })).toBeInTheDocument();
    cleanup();

    serverApiMock.mockRejectedValueOnce(new ApiError(500, "boom"));
    await transfer();
    expect(screen.getByRole("heading", { name: /couldn't load your tickets/i })).toBeInTheDocument();
  });
});

describe("seat labels", () => {
  it.each([
    ["R3S7", ["3", "7"]],
    ["A-12", ["A", "12"]],
    [undefined, ["—", "—"]],
  ])("should split %s into row and seat", (label, expected) => {
    expect(seatParts(label)).toEqual(expected);
  });
});
