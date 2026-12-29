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
    seatId: null as string | null,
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

async function admission(
  searchParams: { orderId?: string; pass?: string } = { orderId: "order-1" },
  ticketId = "ticket-1"
) {
  render(
    await AdmissionPage({
      params: Promise.resolve({ ticketId }),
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

describe("a link to one pass", () => {
  it.each([
    ["one other pass", [held(2)]],
    ["several other passes", [held(2), held(3)]],
  ])("should not turn into another on the transfer page, with %s", async (_, list) => {
    lookup(passes(list));
    await transfer({ pass: "cred-1" });

    expect(screen.getByRole("alert")).toHaveTextContent(/no longer in your account/i);
    expect(screen.queryByLabelText(/their email/i)).not.toBeInTheDocument();
    expect(document.querySelector('input[name="credentialId"]')).toBeNull();
    expect(screen.getByRole("link", { name: /pass 02/i })).not.toHaveAttribute("aria-current");
  });

  it.each([
    ["one other pass", [held(2)]],
    ["several other passes", [held(2), held(3)]],
  ])("should not show another pass's code on the admission page, with %s", async (_, list) => {
    lookup(passes(list));
    await admission({ orderId: "order-1", pass: "cred-1" });

    expect(screen.getByRole("heading", { name: /that pass is no longer in your account/i })).toBeInTheDocument();
    expect(screen.queryByRole("img", { name: /admission qr code/i })).not.toBeInTheDocument();
    expect(screen.getByRole("link", { name: "Show Pass 02" })).toHaveAttribute(
      "href",
      "/tickets/ticket-1/admission?orderId=order-1&pass=cred-2"
    );
  });

  it("should say more are coming when the linked pass is gone from a partly issued order", async () => {
    vi.useFakeTimers();
    lookup(passes([held(2)], { issuedCount: 1 }));
    await admission({ orderId: "order-1", pass: "cred-1" });

    expect(screen.getByRole("heading", { name: /that pass is no longer in your account/i })).toBeInTheDocument();
    expect(screen.getByText(/1 more ticket is being prepared/i)).toBeInTheDocument();
    await act(() => vi.advanceTimersByTimeAsync(3000));
    expect(refreshMock).toHaveBeenCalledTimes(1);
  });

  it("should say a received pass is gone rather than that the page does not exist", async () => {
    lookup(passes([]));
    await admission({ pass: "cred-1" });

    expect(screen.getByRole("heading", { name: /that pass is no longer in your account/i })).toBeInTheDocument();
  });

  it("should not preselect the one pass left of a several-ticket order", async () => {
    lookup(passes([held(2)], { issuedCount: 2 }));
    await transfer();

    expect(screen.queryByLabelText(/their email/i)).not.toBeInTheDocument();
  });

  it("should preselect the pass of a single-ticket order", async () => {
    serverApiMock.mockResolvedValue(order({ quantity: 1 }));
    lookup(passes([held(1)]));
    await transfer();

    expect(screen.getByLabelText(/their email/i)).toBeInTheDocument();
  });
});

describe("passes still being issued", () => {
  it("should say more are coming on the transfer page, keep checking and select nothing", async () => {
    vi.useFakeTimers();
    lookup(passes([held(1)]));
    await transfer();

    expect(screen.getByText(/1 more ticket is being prepared/i)).toBeInTheDocument();
    expect(screen.queryByLabelText(/their email/i)).not.toBeInTheDocument();
    await act(() => vi.advanceTimersByTimeAsync(3000));
    expect(refreshMock).toHaveBeenCalledTimes(1);
  });

  it.each([
    ["admission", () => admission()],
    ["transfer", () => transfer()],
  ])("should keep showing progress on the %s page after every issued pass was sent", async (_, open) => {
    vi.useFakeTimers();
    lookup(passes([], { notHeld: true, issuedCount: 1 }));
    await open();

    expect(screen.getByRole("heading", { name: /preparing your tickets/i })).toBeInTheDocument();
    expect(screen.getByText(/1 more ticket is being prepared/i)).toBeInTheDocument();
    await act(() => vi.advanceTimersByTimeAsync(3000));
    expect(refreshMock).toHaveBeenCalledTimes(1);
  });

  it.each([
    ["admission", () => admission()],
    ["transfer", () => transfer()],
  ])("should not promise more on the %s page once all were issued and sent", async (_, open) => {
    lookup(passes([], { notHeld: true, issuedCount: 2 }));
    await open();

    expect(screen.queryByText(/being prepared/i)).not.toBeInTheDocument();
    expect(screen.getByRole("heading", { name: /no passes/i })).toBeInTheDocument();
  });
});

describe("refunded order", () => {
  beforeEach(() => {
    serverApiMock.mockResolvedValue(order({ status: "REFUNDED" }));
  });

  it.each(["admission", "transfer"])("links to the refund without polling on %s", async (page) => {
    vi.useFakeTimers();
    for (const notHeld of [false, true]) {
      lookup(passes([], { notHeld }));
      if (page === "admission") await admission();
      else await transfer();

      expect(screen.getByRole("heading", { name: /this order was refunded/i })).toBeInTheDocument();
      expect(screen.getByRole("link", { name: /view order/i })).toHaveAttribute("href", "/orders/order-1");
      expect(document.body).not.toHaveTextContent(/payment|once the order is paid|being prepared/i);
      await act(() => vi.advanceTimersByTimeAsync(6000));
      expect(refreshMock).not.toHaveBeenCalled();
      cleanup();
    }
  });

  it("still displays an issued pass", async () => {
    lookup(passes([held(1)]));
    await admission();
    expect(qrToken()).toBe("token-1");
  });

  it("still offers transfer for an issued pass", async () => {
    lookup(passes([held(1)]));
    await transfer({ pass: "cred-1" });
    expect(screen.getByLabelText(/their email/i)).toBeInTheDocument();
  });
});

describe("cancelled order", () => {
  it.each([
    ["no passes", passes([])],
    ["passes sent away", passes([], { notHeld: true })],
    ["passes still held", passes([held(1), held(2)])],
  ])("should read as cancelled on the transfer page, with %s", async (_, result) => {
    serverApiMock.mockResolvedValue(order({ status: "CANCELLED" }));
    lookup(result);
    await transfer();

    expect(screen.getByRole("heading", { name: /this order was cancelled/i })).toBeInTheDocument();
    expect(screen.queryByText(/once the order is paid/i)).not.toBeInTheDocument();
    expect(screen.queryByLabelText(/their email/i)).not.toBeInTheDocument();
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

describe("an address typed in capitals", () => {
  it("should open the pass it names", async () => {
    lookup(passes([held(1), held(2)]));
    await admission({ orderId: "order-1", pass: "CRED-2" });

    expect(qrToken()).toBe("token-2");
    expect(screen.queryByText(/no longer in your account/i)).not.toBeInTheDocument();
  });

  it("should still match the order to the ticket", async () => {
    lookup(passes([]));
    await admission({ orderId: "order-1" }, "TICKET-1");

    expect(screen.getByText("Payment received — preparing your tickets")).toBeInTheDocument();
  });

  it("should select the pass to send", async () => {
    lookup(passes([held(1), held(2)]));
    await transfer({ pass: "CRED-2" });

    expect(screen.queryByRole("alert")).not.toBeInTheDocument();
    expect(screen.getByRole("link", { current: true })).toHaveTextContent("Pass 02");
  });
});

it("looks up the stored ticket and links back to it from a capitalized admission URL", async () => {
  lookup(passes([held(1)]));
  executeQueryMock.mockImplementation(async (_, { id }) => ({
    ticket: id === "ticket-1" ? {
      event: { title: "Summer Show", venueName: "Concert Hall", startsAt: "2027-06-12T10:00:00Z" },
    } : null,
  }));
  await admission({}, "TICKET-1");
  expect(screen.getByRole("link", { name: "Back to ticket" })).toHaveAttribute("href", "/tickets/ticket-1");
  expect(screen.getByRole("heading", { name: "Summer Show", level: 1 })).toBeInTheDocument();
  expect(screen.getByText("Concert Hall")).toBeInTheDocument();
  expect(screen.getAllByText(/Jun/).length).toBeGreaterThan(0);
});

it("uses the held seat ID to find a transferred seat without access to the order", async () => {
  lookup(passes([{ ...held(1), seatId: "SEAT-2" }]));
  executeQueryMock.mockResolvedValueOnce({ ticket: { title: "Concert" } }).mockImplementationOnce(async (_, { includeSeats }) => ({
    ticket: { seatingPlan: { sections: [
      { id: "stage", name: "Stage", seats: includeSeats ? [{ id: "seat-1", label: "R2S1" }] : undefined },
      { id: "box", name: "Box", seats: includeSeats ? [{ id: "seat-2", label: "R2S1" }] : undefined },
    ] } },
  }));
  await admission({});
  expect(executeQueryMock.mock.calls[2][1]).toEqual({ id: "ticket-1", includeSeats: true });
  expect(screen.getByText("Pass 01 · Box · Seat R2S1")).toBeInTheDocument();
  expect(screen.getByText("Box")).toBeInTheDocument();
  expect(serverApiMock).not.toHaveBeenCalled();
});

it("keeps the purchased label and code if the venue lookup fails", async () => {
  serverApiMock.mockResolvedValue(order({
    seats: [{ seatId: "seat-a", sectionId: "floor", seatLabel: "AA12" }],
  }));
  lookup(passes([{ ...held(1), seatId: "seat-a" }]));
  executeQueryMock.mockResolvedValueOnce({ ticket: null }).mockRejectedValueOnce(new Error("venue unavailable"));
  await admission();
  expect(screen.getByText("Pass 01 · Seat AA12")).toBeInTheDocument();
  expect(screen.getByText("AA")).toBeInTheDocument();
  expect(screen.getByText("12")).toBeInTheDocument();
  expect(qrToken()).toBe("token-1");
});

it.each(["admission", "transfer"] as const)("orders %s links by section, row and seat without changing selection", async (page) => {
  const seats = ["R10S1", "R2S10", "R2S2", "R12S1"].map((seatLabel, i) => ({
    seatLabel, seatId: `seat-${i}`, sectionId: i === 3 ? "a" : "b",
  }));
  serverApiMock.mockResolvedValue(order({ quantity: 4, seats }));
  lookup(passes(seats.map(({ seatId }, i) => ({ ...held(i + 1), seatId }))));
  executeQueryMock.mockResolvedValue({ ticket: { seatingPlan: { sections: [
    { id: "a", name: "Balcony" }, { id: "b", name: "Floor" },
  ] } } });
  if (page === "admission") {
    await admission();
    expect(qrToken()).toBe("token-1");
  } else {
    await transfer();
    expect(screen.queryByLabelText(/their email/i)).not.toBeInTheDocument();
  }
  const items = screen.getAllByText(/^Pass \d+ · /);
  expect(items.map(item => item.textContent)).toEqual([
    "Pass 04 · Balcony · Seat R12S1", "Pass 03 · Floor · Seat R2S2",
    "Pass 02 · Floor · Seat R2S10", "Pass 01 · Floor · Seat R10S1",
  ]);
  for (const [index, number] of [4, 3, 2, 1].entries()) {
    const target = page === "admission" ? "/tickets/ticket-1/admission?orderId=order-1&" : "/orders/order-1/transfer?";
    expect(items[index].closest("li")?.querySelector("a")).toHaveAttribute("href", `${target}pass=cred-${number}`);
  }
});

it("sorts purchased seats even when section names are unavailable", async () => {
  const seats = ["R10S1", "R2S1"].map(seatLabel => ({ seatId: seatLabel, sectionId: "box", seatLabel }));
  serverApiMock.mockResolvedValue(order({ seats }));
  lookup(passes(seats.map(({ seatId }, i) => ({ ...held(i + 1), seatId }))));
  executeQueryMock.mockRejectedValueOnce(new Error("venue unavailable"));
  await transfer({ pass: "cred-1" });
  expect(screen.getAllByRole("link", { name: /Pass 0/ })[0]).toHaveTextContent("Pass 02 · Seat R2S1");
  expect(document.querySelector('input[name="credentialId"]')).toHaveValue("cred-1");
});

it("keeps received passes in issuance order and opens the first QR if the plan is unavailable", async () => {
  lookup(passes([{ ...held(2), seatId: "b" }, { ...held(1), seatId: "a" }]));
  executeQueryMock.mockResolvedValueOnce({ ticket: null }).mockRejectedValueOnce(new Error("venue unavailable"));
  await admission({});
  expect(screen.getAllByRole("link", { name: /^Show Pass/ })[0]).toHaveAccessibleName("Show Pass 02");
  expect(qrToken()).toBe("token-2");
});

it.each(["admission", "transfer"] as const)("names two GA passes without inventory numbers on %s", async page => {
  const seats = ["GA18", "GA4"].map(seatLabel => ({ seatLabel, seatId: seatLabel, sectionId: "floor" }));
  serverApiMock.mockResolvedValue(order({ seats }));
  lookup(passes(seats.map(({ seatId }, i) => ({ ...held(i + 1), seatId }))));
  executeQueryMock.mockResolvedValue({ ticket: { seatingPlan: { sections: [{ id: "floor", name: "Floor" }] } } });
  if (page === "admission") {
    await admission();
    expect(screen.getByText("Pass 1 of 2")).toBeVisible();
    expect(qrToken()).toBe("token-1");
  } else await transfer();
  expect(screen.getByText("Pass 01 · Floor")).toBeVisible();
  expect(screen.getByText("Pass 02 · Floor")).toBeVisible();
  expect(screen.queryByText(/GA18|GA4|^Seat$|^Row$/)).toBeNull();
});
