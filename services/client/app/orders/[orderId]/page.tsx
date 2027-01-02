// app/orders/[orderId]/page.tsx — Order detail + payment form.
// Horizontal status stepper + split detail / payment layout.

import { cookies } from "next/headers";
import { redirect, notFound } from "next/navigation";
import Link from "next/link";
import { executeQuery } from "@/lib/graphql/execute";
import { OrderPageDocument, SavedCardsDocument } from "@/lib/graphql/generated";
import { ApiError } from "@/lib/api-error";
import { serverApi } from "@/lib/api";
import { withTimeLimit } from "@/lib/time-limit";
import type { Order, SavedPaymentMethod } from "@/lib/types";
import { STATUS_LABEL, STATUS_BADGE, coerceOrderStatus } from "@/lib/order-status";
import { compareSeatLabels, seatParts, standingPlace } from "@/lib/seat-label";
import { loadSeatNames } from "@/lib/seat-names";
import { holdsUsedPass, PASS_USED_REFUND_REASON } from "@/lib/admission-passes";
import { formatCents, formatPrice } from "@/lib/money";
import { calculateOrderTotal } from "@/lib/order-utils";
import { Badge } from "@/components/ui/badge";
import { buttonVariants } from "@/components/ui/button-variants";
import { OrderPaymentForm } from "@/components/order-payment-form";
import { PassNotice } from "@/components/passes/pass-notice";
import { Card, CardContent } from "@/components/ui/card";
import { HoldTimerRibbon, Divider } from "@/components/system";
import { cn } from "@/lib/utils";
import {
  ArrowLeft,
  CircleDot,
  Clock,
  CheckCircle2,
  XCircle,
  Ticket,
  DollarSign,
} from "lucide-react";

interface Props {
  params: Promise<{ orderId: string }>;
}

export async function generateMetadata({ params }: Props) {
  const { orderId } = await params;
  return { title: `Order ${orderId.slice(0, 8)} — Ticketing` };
}

async function getOrder(orderId: string, cookie: string, signal: AbortSignal): Promise<Order | null> {
  // One attempt may use the whole wait, so that a slow answer is not cut off.
  const data = await executeQuery(
    OrderPageDocument,
    { id: orderId, withCards: false },
    { cookie, signal, timeoutMs: ORDER_WAIT_MS }
  );
  const raw = data.order;
  return raw
    ? {
        id: raw.id,
        userId: raw.userId,
        status: coerceOrderStatus(raw.status),
        quantity: raw.quantity,
        expiresAt: raw.expiresAt ?? "",
        ticket: { id: raw.ticket.id, title: raw.ticket.title, price: raw.ticket.price },
        seats: raw.seats?.map((s) => ({
          seatId: s.seatId,
          sectionId: s.sectionId,
          seatLabel: s.seatLabel,
          price: s.price,
        })),
        version: 0,
        subtotal: raw.subtotal,
        serviceFee: raw.serviceFee,
        facilityFee: raw.facilityFee,
        tax: raw.tax,
        total: raw.total,
      }
    : null;
}

/**
 * How long the page waits for saved cards. The lookup starts together with the
 * order, so this adds at most one second to a fast order and nothing to a slow
 * one. It is a few indexed reads when payment-service is healthy, and a buyer
 * without them can still pay by entering a card.
 */
const SAVED_CARDS_MS = 1_000;

/** Null when the saved cards could not be loaded, which is not the same as having none. */
async function getSavedCards(cookie: string): Promise<SavedPaymentMethod[] | null> {
  try {
    const { currentUser } = await withTimeLimit(SAVED_CARDS_MS, (signal) =>
      executeQuery(SavedCardsDocument, {}, { cookie, signal })
    );
    return currentUser?.paymentMethods.map((method) => ({
      id: method.id,
      brand: method.brand ?? undefined,
      label: method.label ?? undefined,
      last4: method.last4 ?? undefined,
      expMonth: method.expMonth ?? undefined,
      expYear: method.expYear ?? undefined,
      isDefault: method.isDefault ?? undefined,
    })) ?? null;
  } catch {
    return null;
  }
}

const UUID = /^[0-9a-f]{8}(-[0-9a-f]{4}){3}-[0-9a-f]{12}$/i;

/**
 * Whether the order service says this viewer has no such order. GraphQL cannot
 * tell: a missing or foreign order comes back as an internal error, and the Router
 * redacts subgraph errors. The REST read of the same order answers with a status.
 */
async function saysNoSuchOrder(orderId: string, signal: AbortSignal): Promise<boolean> {
  // An address that cannot name an order.
  if (!UUID.test(orderId)) return true;
  try {
    await serverApi(`/api/orders/${orderId}`, { signal });
    return false;
  } catch (error) {
    return error instanceof ApiError && [401, 403, 404].includes(error.status);
  }
}

/**
 * The longest a buyer waits for an order that cannot be read. The read, its
 * retries and the status check share this one limit.
 */
const ORDER_WAIT_MS = 10_000;

/**
 * After this much silence the order is asked for a second time, in case the first
 * request was lost, and its status is checked alongside. Waiting for the read to
 * fail before checking would leave the check no time.
 */
const ASK_AGAIN_MS = 5_000;

/** Null when this viewer has no such order. Rejects when the order cannot be read. */
function readOrder(orderId: string, cookie: string): Promise<Order | null> {
  return withTimeLimit(ORDER_WAIT_MS, async (deadline) => {
    const settled = new AbortController();
    const signal = AbortSignal.any([deadline, settled.signal]);
    let lookup: Promise<boolean> | undefined;
    const missing = () => (lookup ??= saysNoSuchOrder(orderId, signal));
    let askAgain: ReturnType<typeof setTimeout> | undefined;
    try {
      return await new Promise<Order | null>((resolve, reject) => {
        let reading = 0;
        const read = () => {
          reading += 1;
          getOrder(orderId, cookie, signal).then(resolve, async (error) => {
            reading -= 1;
            // A refused sign-in stays "not found".
            if (error instanceof ApiError && (error.status === 401 || error.status === 403)) {
              resolve(null);
              return;
            }
            if (reading > 0) return;
            clearTimeout(askAgain);
            if (await missing()) resolve(null);
            else reject(error);
          });
        };
        read();
        askAgain = setTimeout(() => {
          read();
          void missing().then((gone) => {
            if (gone) resolve(null);
          });
        }, ASK_AGAIN_MS);
      });
    } finally {
      clearTimeout(askAgain);
      settled.abort();
    }
  });
}

// Steps for the stepper (linear happy path — cancelled shown differently)
const STEPS: { key: Order["status"]; label: string; icon: React.ReactNode }[] = [
  { key: "created", label: "Order Created", icon: <CircleDot className="w-4 h-4" /> },
  { key: "awaiting_payment", label: "Awaiting Payment", icon: <Clock className="w-4 h-4" /> },
  { key: "complete", label: "Complete", icon: <CheckCircle2 className="w-4 h-4" /> },
];

const STEP_ORDER: Record<Order["status"], number> = {
  created: 0,
  awaiting_payment: 1,
  cancelled: -1,
  refunded: -1,
  complete: 2,
};

export default async function OrderDetailPage({ params }: Props) {
  const { orderId } = await params;

  const cookieStore = await cookies();
  if (!cookieStore.get("token")?.value) {
    redirect("/auth/signin");
  }

  const cookieHeader = cookieStore.toString();
  // Both start now; the cards are only waited for on an order that can be paid.
  const savedCards = getSavedCards(cookieHeader);
  let order: Order | null;
  try {
    order = await readOrder(orderId, cookieHeader);
  } catch {
    return (
      <PassNotice
        title="We couldn’t load this order"
        message="This does not mean the order is gone. Try again in a moment."
        retryHref={`/orders/${encodeURIComponent(orderId)}`}
      />
    );
  }
  if (order === null) {
    notFound();
  }

  const currentStep = STEP_ORDER[order.status];
  const isCancelled = order.status === "cancelled";
  const amount = formatCents(calculateOrderTotal(order)) ?? "—";
  const isExpiredCreatedOrder =
    order.status === "created" && Boolean(order.expiresAt) && new Date(order.expiresAt) < new Date();
  const showHoldTimer = (order.status === "created" || order.status === "awaiting_payment") && order.expiresAt && new Date(order.expiresAt) > new Date();

  if (isExpiredCreatedOrder) {
    redirect(`/checkout/recover?orderId=${order.id}`);
  }

  const payable =
    (order.status === "created" || order.status === "awaiting_payment") && Boolean(order.expiresAt);
  const savedPaymentMethods = payable ? await savedCards : [];

  const [nameFor, passUsed] = await Promise.all([
    order.seats?.length
      ? loadSeatNames(order.ticket.id, order.seats, cookieStore.toString())
      : null,
    order.status === "complete" && holdsUsedPass(order.ticket.id, order.id, cookieStore.toString()),
  ]);

  return (
    <div className="flex flex-col gap-8 max-w-4xl mx-auto">
      {showHoldTimer && (
        <div className="sticky top-14 z-30 md:hidden">
          <HoldTimerRibbon expiresAt={order.expiresAt} tone="accent" />
        </div>
      )}

      {/* Back */}
      <Link
        href="/orders"
        className={cn(
          buttonVariants({ variant: "ghost", size: "sm" }),
          "gap-1.5 text-mute hover:text-ink self-start -ml-2"
        )}
      >
        <ArrowLeft className="w-3.5 h-3.5" />
        My Orders
      </Link>

      {/* Hold Timer Ribbon (top-mounted for created/awaiting_payment) */}
      {showHoldTimer && (
        <div className="hidden md:block">
          <HoldTimerRibbon expiresAt={order.expiresAt} tone="accent" />
        </div>
      )}

      {/* Header + Step Bar (V2 design) */}
      {order.status === "refunded" && (
        <h1 className="text-2xl font-semibold tracking-tight text-ink">Order refunded</h1>
      )}
      {!isCancelled && order.status !== "refunded" && (
        <div className="flex items-start justify-between gap-8">
          <div className="flex flex-col gap-2">
            <p className="text-xs tracking-widest uppercase font-semibold text-mute">Checkout</p>
            <h1 className="text-2xl font-semibold tracking-tight text-ink">
              {order.status === "created" && "Review your order"}
              {order.status === "awaiting_payment" && "Payment"}
              {order.status === "complete" && "You're going!"}
            </h1>
          </div>
          <div className="flex items-center gap-1">
            {STEPS.map((step, idx) => {
              const done = currentStep > idx;
              const active = currentStep === idx;
              return (
                <div key={step.key} className="flex items-center gap-1">
                  <div
                    className={cn(
                      "flex items-center justify-center w-5 h-5 rounded-full text-xs font-mono font-semibold border transition-colors",
                      done
                        ? "bg-accent border-accent text-on-accent"
                        : active
                        ? "border-ink text-ink ring-1 ring-offset-1 ring-ink"
                        : "border-line text-mute"
                    )}
                  >
                    {done ? <CheckCircle2 className="w-3 h-3" /> : idx + 1}
                  </div>
                  <span
                    className={cn(
                      "text-xs font-medium whitespace-nowrap",
                      done || active ? "text-ink" : "text-mute"
                    )}
                  >
                    {step.label}
                  </span>
                  {idx < STEPS.length - 1 && (
                    <div className="w-3 h-px bg-line mx-1" />
                  )}
                </div>
              );
            })}
          </div>
        </div>
      )}

      {/* Cancelled banner */}
      {isCancelled && (
        <div className="bg-card border border-line rounded px-6 py-4 flex items-center gap-3 border-l-4 border-l-bad-soft">
          <XCircle className="w-5 h-5 text-bad shrink-0" />
          <div>
            <p className="font-semibold text-sm">Order Cancelled</p>
            <p className="text-xs text-mute">
              This order has been cancelled.{" "}
              <Link href="/" className="underline text-accent">
                Browse tickets
              </Link>
              .
            </p>
          </div>
        </div>
      )}

      {/* Main panels */}
      <div className="grid gap-6 lg:grid-cols-[1fr_360px]">
        {/* Left — order summary */}
        <Card>
          <CardContent className="flex flex-col gap-6 pt-4">
            <h2 className="font-semibold text-lg tracking-tight text-ink">Order Summary</h2>

            <div className="flex flex-col gap-4">
              {/* Ticket name */}
              <div className="flex items-start gap-3">
                <div className="flex items-center justify-center w-9 h-9 rounded-xl bg-accent/10 shrink-0 mt-0.5">
                  <Ticket className="w-4 h-4 text-accent" />
                </div>
                <div className="flex flex-col gap-0.5">
                  <p className="text-xs text-mute uppercase tracking-wider">Ticket</p>
                  <p className="font-medium leading-snug text-ink">{order.ticket.title}</p>
                </div>
              </div>

              {/* Price / Fee Breakdown */}
              {order.total != null ? (
                <div className="flex flex-col gap-4">
                  <div className="flex flex-col gap-2">
                    {order.subtotal && (
                      <div className="flex items-center justify-between">
                        <span className="text-sm text-mute">Subtotal</span>
                        <span className="font-mono tabular-nums text-ink">
                          {formatPrice(order.subtotal) ?? "—"}
                        </span>
                      </div>
                    )}
                    {order.serviceFee && (
                      <div className="flex items-center justify-between">
                        <span className="text-sm text-mute">Service fee</span>
                        <span className="font-mono tabular-nums text-ink">
                          {formatPrice(order.serviceFee) ?? "—"}
                        </span>
                      </div>
                    )}
                    {order.facilityFee && (
                      <div className="flex items-center justify-between">
                        <span className="text-sm text-mute">Facility fee</span>
                        <span className="font-mono tabular-nums text-ink">
                          {formatPrice(order.facilityFee) ?? "—"}
                        </span>
                      </div>
                    )}
                    {order.tax && (
                      <div className="flex items-center justify-between">
                        <span className="text-sm text-mute">Tax</span>
                        <span className="font-mono tabular-nums text-ink">
                          {formatPrice(order.tax) ?? "—"}
                        </span>
                      </div>
                    )}
                  </div>
                  <Divider />
                  <div className="flex items-center justify-between">
                    <span className="text-sm font-semibold text-ink">Total</span>
                    <span className="text-2xl font-semibold font-mono tabular-nums text-ink">
                      {amount}
                    </span>
                  </div>
                </div>
              ) : (
                <div className="flex items-start gap-3">
                  <div className="flex items-center justify-center w-9 h-9 rounded-xl bg-accent/10 shrink-0 mt-0.5">
                    <DollarSign className="w-4 h-4 text-accent" />
                  </div>
                  <div className="flex flex-col gap-0.5">
                    <p className="text-xs text-mute uppercase tracking-wider">Amount</p>
                    <p className="font-semibold text-2xl text-ink font-mono tabular-nums">
                      {amount}
                    </p>
                  </div>
                </div>
              )}
            </div>

            {/* Seats (seated orders only) */}
            {order.seats && order.seats.length > 0 && (
              <>
                <Divider />
                <div className="flex flex-col gap-3">
                  <div className="flex items-center justify-between">
                    <h3 className="text-sm font-semibold text-ink">Tickets</h3>
                    <span className="text-xs text-mute">
                      {order.seats.length} {order.seats.some(s => nameFor?.(s.seatId)?.standing ?? standingPlace(s.seatLabel)) ? (order.seats.length === 1 ? "pass" : "passes") : order.seats.length === 1 ? "seat" : "seats"}
                    </span>
                  </div>
                  <div className="flex flex-col divide-y divide-line overflow-hidden rounded-xl border border-line">
                    {order.seats.toSorted((a, b) =>
                      a.sectionId.localeCompare(b.sectionId) || compareSeatLabels(a.seatLabel, b.seatLabel)
                    ).map((s, index, items) => {
                      const standing = nameFor?.(s.seatId)?.standing ?? standingPlace(s.seatLabel);
                      const [row, seat] = seatParts(s.seatLabel);
                      const section = nameFor?.(s.seatId)?.section;
                      return (
                        <div key={s.seatId} className="flex items-center gap-3 px-4 py-3">
                          <span className="inline-flex h-8 min-w-10 items-center justify-center rounded-md bg-accent-soft px-2 font-mono text-xs font-semibold tabular-nums text-accent">
                            {standing ? `Pass ${index + 1} of ${items.length}` : s.seatLabel}
                          </span>
                          <span className="flex-1 text-sm font-medium text-ink">
                            {standing ? section ?? "General admission" : <>{section && `${section} · `}{seat !== "—" ? `Row ${row} · Seat ${seat}` : row}</>}
                          </span>
                          <span className="font-mono text-sm tabular-nums text-ink">
                            {formatPrice(s.price) ?? "—"}
                          </span>
                        </div>
                      );
                    })}
                  </div>
                </div>
              </>
            )}

            <Divider />

            {/* Status row */}
            <div className="flex items-center justify-between">
              <span className="text-sm text-mute">Status</span>
              <Badge className={cn("inline-flex items-center gap-1.5 text-xs", STATUS_BADGE[order.status])}>
                {STATUS_LABEL[order.status]}
              </Badge>
            </div>

            {/* Order ID */}
            <div className="flex items-center justify-between">
              <span className="text-sm text-mute">Order ID</span>
              <span className="text-xs font-mono tabular-nums text-mute">{orderId.slice(0, 8)}…</span>
            </div>

            {/* Success message */}
            {order.status === "complete" && (
              <div className="flex flex-col gap-3 bg-ok-soft rounded-xl px-4 py-3 text-sm text-ok">
                <div className="flex items-center gap-2">
                  <CheckCircle2 className="w-4 h-4 shrink-0" />
                  Payment received — enjoy the event!
                </div>
                <Link
                  href={`/tickets/${order.ticket.id}/admission?orderId=${order.id}`}
                  className={cn(buttonVariants({ variant: "outline", size: "sm" }), "w-full")}
                >
                  Open Admission Pass
                </Link>
              </div>
            )}
          </CardContent>
        </Card>

        {/* Right — step-dependent content */}
        {payable && (
          <OrderPaymentForm
            orderId={order.id}
            amount={amount}
            expiresAt={order.expiresAt}
            savedPaymentMethods={savedPaymentMethods ?? []}
            savedCardsUnavailable={savedPaymentMethods === null}
          />
        )}

        {order.status === "complete" && (
          <Card>
            <CardContent className="flex flex-col gap-4 pt-4">
              <div className="flex items-center gap-2 text-ok">
                <CheckCircle2 className="w-5 h-5 shrink-0" />
                <h3 className="font-semibold text-ok">Payment Complete</h3>
              </div>
              <p className="text-sm text-mute">Your order is confirmed. Access your admission pass below.</p>
              <div className="flex-1" />
              <Link
                href={`/tickets/${order.ticket.id}/admission?orderId=${order.id}`}
                className={cn(buttonVariants({ variant: "primary", size: "default" }), "w-full")}
              >
                View Admission Pass
              </Link>
              <Link
                href={`/orders/${order.id}/transfer`}
                className={cn(buttonVariants({ variant: "outline", size: "default" }), "w-full")}
              >
                Send to friend
              </Link>
              {passUsed ? (
                <p className="text-sm text-mute">{PASS_USED_REFUND_REASON}</p>
              ) : (
                <Link
                  href={`/orders/${order.id}/refund`}
                  className={cn(buttonVariants({ variant: "ghost", size: "default" }), "w-full")}
                >
                  Request refund
                </Link>
              )}
            </CardContent>
          </Card>
        )}
      </div>
    </div>
  );
}
