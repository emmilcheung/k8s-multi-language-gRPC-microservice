import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";
import { render, screen } from "@testing-library/react";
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
vi.mock("@/lib/graphql/execute", () => ({
  executeQuery: (...args: unknown[]) => executeQueryMock(...args),
  executeMutation: (...args: unknown[]) => executeMutationMock(...args),
}));

import { AdmissionPassesDocument, RefundEligibilityDocument } from "@/lib/graphql/generated";
import OrderDetailPage from "@/app/orders/[orderId]/page";
import RefundPage from "@/app/orders/[orderId]/refund/page";
import { requestRefund } from "@/app/actions/orders";

const REASON = "A pass from this order has been used to enter, so it cannot be refunded.";

function heldPasses(...passes: { status: string; usedAt: string | null }[]) {
  return { admissionPasses: { issuedCount: passes.length, notHeld: false, passes: passes.map((pass, i) => ({ number: i + 1, seatId: null, pass })) } };
}

const unused = { status: "ISSUED", usedAt: null };
const used = { status: "USED", usedAt: "2026-01-01T00:00:00Z" };

/** Answers each page query; `passes` answers the pass lookup. */
function serve(passes: () => Promise<unknown>) {
  executeQueryMock.mockImplementation((document: unknown) => {
    if (document === AdmissionPassesDocument) return passes();
    if (document === RefundEligibilityDocument) {
      return Promise.resolve({ refundEligibility: { orderId: "o1", eligible: true, reason: null, refundableAmount: 2000, cutoffAt: null } });
    }
    return Promise.resolve({
      order: { id: "o1", userId: "buyer", status: "COMPLETE", quantity: 2, expiresAt: null, ticket: { id: "t1", title: "Show", price: "10.00" } },
      currentUser: { id: "buyer", paymentMethods: [] },
    });
  });
}

const params = Promise.resolve({ orderId: "o1" });

beforeEach(() => {
  executeQueryMock.mockReset();
  executeMutationMock.mockReset();
});
afterEach(() => vi.useRealTimers());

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

  it("shows the service's sentence", async () => {
    executeMutationMock.mockRejectedValue(new ApiError(409, REASON));

    await expect(requestRefund("o1", {}, form)).resolves.toEqual({ error: REASON });
  });

  it("shows its own sentence when the router has removed the service's", async () => {
    executeMutationMock.mockRejectedValue(new ApiError(400, "Subgraph errors redacted"));

    await expect(requestRefund("o1", {}, form)).resolves.toEqual({
      error:
        "Your refund request was not accepted. An order cannot be refunded once one of its passes has been used to enter. Otherwise, try again later.",
    });
  });
});
