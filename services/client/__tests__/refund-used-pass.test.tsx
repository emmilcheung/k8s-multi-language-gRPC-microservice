import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";
import { act, render, screen } from "@testing-library/react";
import { ApiError } from "@/lib/api-error";

vi.mock("next/link", () => ({
  default: ({ href, children, ...rest }: { href: string; children: React.ReactNode }) => (
    <a href={href} {...rest}>
      {children}
    </a>
  ),
}));
vi.mock("next/cache", () => ({ revalidatePath: vi.fn() }));
vi.mock("next/navigation", () => ({
  redirect: vi.fn(),
  useRouter: () => ({ refresh: vi.fn(), replace: vi.fn() }),
  notFound: vi.fn(() => {
    throw new Error("NEXT_NOT_FOUND");
  }),
}));
vi.mock("next/headers", () => ({
  cookies: vi.fn().mockResolvedValue({ get: () => ({ value: "token" }), toString: () => "token=buyer" }),
}));

const executeQueryMock = vi.fn();
const executeMutationMock = vi.fn();
const serverApiMock = vi.fn();
vi.mock("@/lib/api", () => ({ serverApi: (...args: unknown[]) => serverApiMock(...args) }));
vi.mock("@/components/pass-wake-lock", () => ({ PassWakeLock: () => null }));
vi.mock("@/lib/graphql/execute", () => ({
  executeQuery: (...args: unknown[]) => executeQueryMock(...args),
  executeMutation: (...args: unknown[]) => executeMutationMock(...args),
}));

import { AdmissionPassesDocument, RefundEligibilityDocument, RefundOrderDocument } from "@/lib/graphql/generated";
import OrderDetailPage from "@/app/orders/[orderId]/page";
import RefundPage from "@/app/orders/[orderId]/refund/page";
import { requestRefund } from "@/app/actions/orders";
import AdmissionPage from "@/app/tickets/[ticketId]/admission/page";
import TransferPage from "@/app/orders/[orderId]/transfer/page";

const REASON = "A pass from this order has been used to enter, so it cannot be refunded.";

function heldPasses(...passes: { status: string; usedAt: string | null }[]) {
  return { admissionPasses: { issuedCount: passes.length, notHeld: false, passes: passes.map((pass, i) => ({ number: i + 1, seatId: null, pass })) } };
}

const unused = { status: "ISSUED", usedAt: null };
const used = { status: "USED", usedAt: "2026-01-01T00:00:00Z" };

/** Answers each page query; `passes` answers the pass lookup. */
function serve(passes: () => Promise<unknown>, order: { status?: string; cancelReason?: string } = {}) {
  executeQueryMock.mockImplementation((document: unknown) => {
    if (document === AdmissionPassesDocument) return passes();
    if (document === RefundEligibilityDocument) {
      return Promise.resolve({ refundEligibility: { orderId: "o1", eligible: true, reason: null, refundableAmount: 2000, cutoffAt: null } });
    }
    return Promise.resolve({
      order: { id: "o1", userId: "buyer", status: "COMPLETE", quantity: 2, expiresAt: null, ticket: { id: "t1", title: "Show", price: "10.00" }, ...order },
      currentUser: { id: "buyer", paymentMethods: [] },
    });
  });
}

const params = Promise.resolve({ orderId: "o1" });

beforeEach(() => {
  executeQueryMock.mockReset();
  executeMutationMock.mockReset();
  vi.stubEnv("SUPPORT_CONTACT", "");
});
afterEach(() => {
  vi.useRealTimers();
  vi.unstubAllEnvs();
});

describe("a paid order with a used pass", () => {
  it("says on the order page why it cannot be refunded", async () => {
    serve(async () => heldPasses(unused, used));

    const { container } = render(await OrderDetailPage({ params }));

    expect(container).toHaveTextContent(REASON);
    expect(screen.queryByRole("link", { name: /request refund/i })).toBeNull();
    expect(screen.getByRole("link", { name: /send to friend/i })).toBeInTheDocument();
  });

  it("offers no form on the refund page and says why", async () => {
    serve(async () => heldPasses(used));

    const { container } = render(await RefundPage({ params }));

    expect(container).toHaveTextContent(REASON);
    expect(container).not.toHaveTextContent(/you're eligible/i);
    expect(container.querySelector("form")).toBeNull();
  });
});

describe("an order that was already refunded", () => {
  it("says so on the refund page, even with a used pass", async () => {
    serve(async () => heldPasses(used), { status: "REFUNDED" });

    const { container } = render(await RefundPage({ params }));

    expect(container).toHaveTextContent("This order has been refunded.");
    expect(container).not.toHaveTextContent(/cannot be refunded|not currently eligible|unavailable/i);
    expect(container.querySelector("form")).toBeNull();
  });
});

describe("an order that could not be completed", () => {
  const order = { status: "CANCELLED", cancelReason: "UNFULFILLABLE_REFUNDED" };
  // The order does not change while its refund is waiting, done or has failed,
  // so this one sentence has to be true in each.
  const sentence =
    "This order could not be completed. Check that your payment has been returned to you. Keep your order number: o1.";

  it("asks the buyer to check the payment and offers no refund", async () => {
    serve(async () => heldPasses(used), order);

    const { container } = render(await RefundPage({ params }));

    expect(container).toHaveTextContent(sentence);
    expect(container).not.toHaveTextContent(/being refunded|has been refunded|on (its|the) way|eligible|cannot be refunded/i);
    expect(container.querySelector("form")).toBeNull();
    expect(screen.queryByRole("button")).toBeNull();
  });

  it("opens while payment-service is down", async () => {
    serve(async () => heldPasses(), order);
    const answer = executeQueryMock.getMockImplementation()!;
    // Only the refund page's own query asks nothing of payment-service.
    executeQueryMock.mockImplementation((document: unknown) =>
      document === RefundOrderDocument ? answer(document) : Promise.reject(new ApiError(502, "payment is down"))
    );

    const { container } = render(await RefundPage({ params }));

    expect(container).toHaveTextContent(sentence);
    expect(executeQueryMock).toHaveBeenCalledTimes(1);
  });
});

describe("a paid order whose passes are unused or unknown", () => {
  it.each([
    ["are unused", async () => heldPasses(unused)],
    ["are not issued yet", async () => heldPasses()],
    ["cannot be looked up", async () => Promise.reject(new ApiError(502, "attendance is down"))],
    ["are answered with nonsense", async () => ({})],
  ])("offers the refund when its passes %s", async (_, passes) => {
    serve(passes);
    const order = render(await OrderDetailPage({ params }));
    expect(screen.getByRole("link", { name: /request refund/i })).toBeInTheDocument();
    order.unmount();

    const refund = render(await RefundPage({ params }));
    expect(refund.container.querySelector("form")).not.toBeNull();
    expect(refund.container).not.toHaveTextContent(REASON);
  });

  it("does not keep the page waiting when the pass lookup never answers", async () => {
    vi.useFakeTimers();
    serve(() => new Promise(() => {}));

    const page = OrderDetailPage({ params });
    await vi.advanceTimersByTimeAsync(2_000);
    render(await page);

    expect(screen.getByRole("link", { name: /request refund/i })).toBeInTheDocument();
  });
});

describe("a refused refund request", () => {
  const form = new FormData();
  form.set("reason", "Cannot attend");

  const failure = (status: number, message: string, code?: string) =>
    new ApiError(status, message, { graphQLErrors: code ? [{ message, extensions: { code } }] : [] });

  it.each([
    ["REFUND_PASS_USED", REASON],
    ["PASS_CHECK_UNAVAILABLE", "We cannot check your passes right now. Try again later."],
    ["REFUND_ALREADY_EXISTS", "Refund already requested for this order"],
  ])("shows the service's sentence for %s", async (code, sentence) => {
    executeMutationMock.mockRejectedValue(failure(400, sentence, code));

    await expect(requestRefund("o1", {}, form)).resolves.toEqual({ error: sentence });
  });

  it.each([
    ["the client stops waiting", failure(502, "The operation was aborted due to timeout")],
    ["the connection fails", failure(502, "fetch failed")],
    ["a gateway answers", failure(429, "Too Many Requests")],
    ["a service fails inside", failure(400, "An unexpected error occurred", "INTERNAL_ERROR")],
    ["the error has no code", failure(400, "Invalid user identity signature")],
    ["something else throws", new Error("GraphQL mutation returned no data")],
  ])("says the result is unconfirmed when %s", async (_, error) => {
    executeMutationMock.mockRejectedValue(error);

    await expect(requestRefund("o1", {}, form)).resolves.toEqual({
      error: "We couldn't confirm your refund request. Check your order before trying again.",
    });
  });

  it("shows its own sentence when the router has removed the service's", async () => {
    executeMutationMock.mockRejectedValue(new ApiError(400, "Subgraph errors redacted"));

    await expect(requestRefund("o1", {}, form)).resolves.toEqual({
      error:
        "We couldn't confirm your refund request. Check your order before trying again. An order cannot be refunded once one of its passes has been used to enter.",
    });
  });
});

describe("the support contact", () => {
  const screens = {
    "refund page": async () => {
      serve(async () => heldPasses(), { status: "CANCELLED", cancelReason: "UNFULFILLABLE_REFUNDED" });
      return render(await RefundPage({ params }));
    },
    "admission page with no passes left": async () => {
      serverApiMock.mockResolvedValue({ id: "o1", status: "COMPLETE", quantity: 1, ticket: { id: "t1" } });
      serve(async () => ({ admissionPasses: { issuedCount: 1, notHeld: true, passes: [] } }));
      return render(
        await AdmissionPage({ params: Promise.resolve({ ticketId: "t1" }), searchParams: Promise.resolve({ orderId: "o1" }) })
      );
    },
    "admission page still waiting for passes": async () => {
      serverApiMock.mockResolvedValue({ id: "o1", status: "COMPLETE", quantity: 1, ticket: { id: "t1" } });
      serve(async () => heldPasses());
      return giveUpWaiting(
        await AdmissionPage({ params: Promise.resolve({ ticketId: "t1" }), searchParams: Promise.resolve({ orderId: "o1" }) })
      );
    },
    "transfer page still waiting for passes": async () => {
      serverApiMock.mockResolvedValue({ id: "o1", status: "COMPLETE", quantity: 1, ticket: { id: "t1" } });
      serve(async () => heldPasses());
      return giveUpWaiting(await TransferPage({ params, searchParams: Promise.resolve({}) }));
    },
  };

  /** Runs the automatic checks out, which is when the page turns to support. */
  async function giveUpWaiting(page: React.ReactElement) {
    vi.useFakeTimers();
    const view = render(page);
    for (let i = 0; i < 20; i++) await act(() => vi.advanceTimersByTimeAsync(3_000));
    return view;
  }

  describe.each(Object.entries(screens))("on the %s", (_, open) => {
    it.each([
      ["an email address", "help@example.com", "mailto:help@example.com", "help@example.com"],
      ["an https URL", " https://example.com/help?from=shop ", "https://example.com/help?from=shop", "https://example.com/help?from=shop"],
    ])("links %s and keeps the order number", async (_, value, href, name) => {
      vi.stubEnv("SUPPORT_CONTACT", value);

      const { container } = await open();

      expect(screen.getByRole("link", { name })).toHaveAttribute("href", href);
      expect(container).toHaveTextContent(`contact support at ${name} and quote order o1.`);
    });

    it.each([
      "",
      "   ",
      "javascript:alert(1)",
      "http://example.com/help",
      "ask the front desk",
      "mailto:help@example.com",
      "help@example.com?cc=other@example.com",
      "https:example.com",
      "https://",
      "https://example.com@evil.example.com",
    ])("asks the buyer to keep the order number when the setting is %j", async (value) => {
      vi.stubEnv("SUPPORT_CONTACT", value);
      vi.spyOn(console, "error").mockImplementation(() => {});

      const { container } = await open();

      expect(container).toHaveTextContent(/keep your order number: o1\./i);
      expect(container).not.toHaveTextContent(/contact support/i);
      expect(container.querySelector('a:not([href^="/"])')).toBeNull();
    });
  });

  it("is reported as invalid once, without the value", async () => {
    delete (globalThis as { supportContactReported?: boolean }).supportContactReported;
    const error = vi.spyOn(console, "error").mockImplementation(() => {});
    error.mockClear();
    vi.stubEnv("SUPPORT_CONTACT", "javascript:alert(1)");

    await screens["refund page"]();
    await screens["refund page"]();

    expect(error).toHaveBeenCalledTimes(1);
    expect(error.mock.calls[0]![0]).toMatch(/SUPPORT_CONTACT is invalid/);
    expect(error.mock.calls[0]!.join()).not.toContain("javascript:");
    error.mockRestore();
  });
});
