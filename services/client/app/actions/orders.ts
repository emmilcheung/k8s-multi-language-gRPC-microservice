"use server";
// app/actions/orders.ts — Server Actions for order mutations.

import { redirect } from "next/navigation";
import { revalidatePath } from "next/cache";
import { ApiError } from "@/lib/api-error";
import { executeMutation } from "@/lib/graphql/execute";
import { getValidAccessToken, isTokenLive, readCurrentUserIdFromToken } from "@/lib/server-utils";
import { ACCESS_TOKEN_COOKIE } from "@/lib/session-cookies";
import {
  AbandonPurchaseDocument,
  CancelOrderDocument,
  CreateOrderDocument,
  CreatePaymentDocument,
  CreateSeatedOrderDocument,
  RequestRefundDocument,
  SendAdmissionPassDocument,
  type SendPassOutcome,
} from "@/lib/graphql/generated";

export interface OrderState {
  error?: string;
  success?: string;
}

/** What the page learns from one order request. At most one of the outcomes is set. */
export interface PlaceOrderState {
  /** The order was refused, in the words the service used. */
  error?: string;
  orderId?: string;
  /** With `error`: the gateway refused, so this says nothing about an earlier request. */
  blocked?: boolean;
  /** No answer: the order may or may not exist. */
  unanswered?: boolean;
  /** The purchase being sent again belongs to another account. Nothing was sent. */
  otherBuyer?: boolean;
}

/** What came of giving up a purchase. Nothing set: it is not known. */
export interface AbandonState {
  /** It had already made this order. */
  orderId?: string;
  /** No order was made, and none can be. */
  abandoned?: boolean;
  /** The purchase belongs to another account. Nothing was asked. */
  otherBuyer?: boolean;
}

/** Statuses the gateway answers with before a request reaches order-service. */
const GATEWAY_REFUSALS = [401, 403, 429];

function isRedirectError(error: unknown): error is Error & { digest?: string } {
  if (!(error instanceof Error)) return false;
  if (error.message === "NEXT_REDIRECT") return true;
  const redirectError = error as Error & { digest?: string };
  return typeof redirectError.digest === "string" && redirectError.digest.startsWith("NEXT_REDIRECT");
}

/**
 * A buyer without a session is sent to sign in and brought back afterwards,
 * instead of being shown the gateway's refusal of an anonymous order.
 *
 * Returns the cookie to send with the order, so the token checked here is the
 * one used: a rejected refresh clears the cookie store, and reading it again
 * would send an order that was still allowed without any session.
 */
async function requireSession(returnTo: string): Promise<string> {
  const token = await getValidAccessToken();
  if (token && isTokenLive(token)) return `${ACCESS_TOKEN_COOKIE}=${token}`;
  redirect(`/auth/signin?next=${encodeURIComponent(returnTo)}`);
}

/**
 * The account a purchase is about to be made for. The page remembers it with
 * the purchase, so that it is never sent again under another account.
 */
export async function purchaseBuyer(ticketId: string, seated: boolean): Promise<string> {
  const cookie = await requireSession(`/tickets/${ticketId}${seated ? "/seats" : ""}`);
  return buyerOf(cookie) ?? "";
}

/** The signed-in account, or null. Unlike purchaseBuyer it sends nobody to sign in. */
export async function currentBuyer(): Promise<string | null> {
  const token = await getValidAccessToken();
  return token && isTokenLive(token) ? (readCurrentUserIdFromToken(token) ?? "") : null;
}

function buyerOf(cookie: string): string | null {
  return readCurrentUserIdFromToken(cookie.slice(cookie.indexOf("=") + 1));
}

async function attempt(send: () => Promise<string>): Promise<PlaceOrderState> {
  try {
    return { orderId: await send() };
  } catch (error) {
    // Without a status the gateway never answered; 408 and 5xx do not say what became of the order.
    if (!(error instanceof ApiError) || error.status === 408 || error.status >= 500) {
      return { unanswered: true };
    }
    return GATEWAY_REFUSALS.includes(error.status)
      ? { error: error.message, blocked: true }
      : { error: error.message };
  }
}

/**
 * Sends one order. The form may carry the purchase's idempotency key and buyer:
 * the key makes order-service answer a repeat with the order it already made.
 */
async function placeOrder(
  cookie: string,
  formData: FormData,
  send: (idempotencyKey: string | undefined) => Promise<string>
): Promise<PlaceOrderState> {
  const buyer = formData.get("buyer");
  if (buyer !== null && buyer !== (buyerOf(cookie) ?? "")) return { otherBuyer: true };
  const key = String(formData.get("idempotencyKey") ?? "") || undefined;

  let outcome = await attempt(() => send(key));
  // An error can arrive although the order was saved (a lost commit reply, or the router
  // losing order-service's answer). Asking once more with the same key finds that order.
  if (key && outcome.error && !outcome.blocked) {
    const again = await attempt(() => send(key));
    if (again.orderId) outcome = again;
    else if (again.unanswered || again.blocked) outcome = { unanswered: true };
  }
  if (outcome.orderId) revalidatePath("/orders");
  return outcome;
}

/**
 * Gives up a purchase's idempotency key before another purchase replaces it, so
 * that the two can never both become orders.
 */
export async function abandonPurchase(
  ticketId: string,
  seated: boolean,
  idempotencyKey: string,
  buyer: string
): Promise<AbandonState> {
  const cookie = await requireSession(`/tickets/${ticketId}${seated ? "/seats" : ""}`);
  if (buyer !== (buyerOf(cookie) ?? "")) return { otherBuyer: true };
  try {
    const data = await executeMutation(AbandonPurchaseDocument, { idempotencyKey }, { cookie });
    const { orderId } = data.abandonPurchase;
    if (!orderId) return { abandoned: true };
    revalidatePath("/orders");
    return { orderId };
  } catch {
    return {};
  }
}

export async function createOrder(
  ticketId: string,
  _prev: PlaceOrderState,
  formData: FormData
): Promise<PlaceOrderState> {
  const quantityRaw = formData.get("quantity");
  const quantity = quantityRaw ? parseInt(String(quantityRaw), 10) : 1;
  if (isNaN(quantity) || quantity < 1) {
    return { error: "Quantity must be at least 1." };
  }
  const cookie = await requireSession(`/tickets/${ticketId}`);

  return placeOrder(cookie, formData, async (idempotencyKey) => {
    const data = await executeMutation(CreateOrderDocument, {
      input: { ticketId, quantity, idempotencyKey },
    }, { cookie });
    return data.createOrder.id;
  });
}

export async function cancelOrder(
  orderId: string,
  prev: OrderState,
  formData: FormData
): Promise<OrderState> {
  void prev;
  void formData;

  try {
    await executeMutation(CancelOrderDocument, { id: orderId });
    revalidatePath("/orders");
    redirect("/orders");
  } catch (error) {
    if (isRedirectError(error)) throw error;
    return { error: error instanceof Error ? error.message : "Failed to cancel order." };
  }
}

export async function submitPayment(
  orderId: string,
  prev: OrderState,
  formData: FormData
): Promise<OrderState & { paymentStatus?: string }> {
  void prev;
  const paymentMethodId = String(formData.get("paymentMethodId") ?? "").trim();
  const savedPaymentMethodId = String(formData.get("savedPaymentMethodId") ?? "").trim();
  if (!paymentMethodId && !savedPaymentMethodId) {
    return { error: "Payment method is required." };
  }

  try {
    const input = savedPaymentMethodId
      ? { orderId, savedPaymentMethodId }
      : { orderId, token: paymentMethodId };
    // Payments legitimately take longer than the 5s client default (PSP
    // round-trip); under load a tight timeout surfaces as "operation aborted due
    // to timeout" instead of the real charge result. Allow 20s for this op.
    const data = await executeMutation(CreatePaymentDocument, { input }, { timeoutMs: 20_000 });
    revalidatePath(`/orders/${orderId}`);
    // A refusal can come back as a payment rather than as an error.
    const paymentStatus = data.createPayment.status;
    if (paymentStatus === "FAILED") return { error: "Payment failed." };
    return { paymentStatus };
  } catch (error) {
    if (isRedirectError(error)) throw error;
    return { error: error instanceof Error ? error.message : "Payment failed." };
  }
}

// ─── Seated order actions ─────────────────────────────────────────────────────

export type SeatedOrderState = PlaceOrderState;

/**
 * Creates a seated order for manually-selected seats.
 * Calls the GraphQL createSeatedOrder mutation with explicit seatIds.
 */
export async function createManualSeatedOrder(
  ticketId: string,
  planId: string,
  _prev: SeatedOrderState,
  formData: FormData
): Promise<SeatedOrderState> {
  const rawSeatIds = formData.get("seatIds");
  if (!rawSeatIds) return { error: "No seats selected." };

  let seatIds: string[];
  try {
    seatIds = JSON.parse(String(rawSeatIds)) as string[];
  } catch {
    return { error: "Invalid seat selection." };
  }
  if (!Array.isArray(seatIds) || seatIds.length === 0) {
    return { error: "At least one seat must be selected." };
  }
  const cookie = await requireSession(`/tickets/${ticketId}/seats`);

  return placeOrder(cookie, formData, async (idempotencyKey) => {
    const data = await executeMutation(CreateSeatedOrderDocument, {
      input: {
        ticketId,
        planId,
        seatIds,
        quantity: seatIds.length,
        idempotencyKey,
      },
    }, { cookie });
    return data.createSeatedOrder.id;
  });
}

/**
 * Creates a seated order using auto-assign (best-available).
 * Calls the GraphQL createSeatedOrder mutation with sectionId + quantity.
 */
export async function createAutoAssignSeatedOrder(
  ticketId: string,
  planId: string,
  _prev: SeatedOrderState,
  formData: FormData
): Promise<SeatedOrderState> {
  const sectionId = formData.get("sectionId") as string | null;
  const quantityRaw = formData.get("quantity");
  const quantity = quantityRaw ? parseInt(String(quantityRaw), 10) : 1;

  if (!sectionId) return { error: "Section is required for auto-assign." };
  if (isNaN(quantity) || quantity < 1) return { error: "Quantity must be at least 1." };
  const cookie = await requireSession(`/tickets/${ticketId}/seats`);

  return placeOrder(cookie, formData, async (idempotencyKey) => {
    const data = await executeMutation(CreateSeatedOrderDocument, {
      input: { ticketId, planId, sectionId, quantity, idempotencyKey },
    }, { cookie });
    return data.createSeatedOrder.id;
  });
}

/** Why a pass was not sent, in the words the customer reads. */
const SEND_REFUSALS: Record<Exclude<SendPassOutcome, "SENT">, string> = {
  ALREADY_USED: "This pass has already been used, so it was not sent.",
  ALREADY_PENDING: "This pass is already waiting for someone to accept it, so it was not sent again.",
  NO_LONGER_VALID: "This pass is no longer valid, so it was not sent.",
  NOT_HELD: "This pass is no longer in your account, so it was not sent.",
  RECIPIENT_NOT_FOUND: "No account uses that email address. Ask your friend to sign up first.",
  RECIPIENT_IS_SELF: "That is your own email address. Enter your friend's.",
};

export async function initiateTransfer(
  orderId: string,
  _prev: OrderState,
  formData: FormData
): Promise<OrderState> {
  const credentialId = String(formData.get("credentialId") ?? "").trim();
  const recipient = String(formData.get("recipient") ?? "").trim();
  if (!credentialId) {
    return { error: "Pass credential is required." };
  }
  if (!recipient) {
    return { error: "Recipient email is required." };
  }
  try {
    const data = await executeMutation(SendAdmissionPassDocument, {
      input: {
        credentialId,
        recipientEmail: recipient,
      },
    });
    // Also after a refusal: the pass has changed since the page was drawn.
    revalidatePath(`/orders/${orderId}`);
    revalidatePath(`/orders/${orderId}/transfer`);
    const { outcome } = data.sendAdmissionPass;
    return outcome === "SENT" ? { success: "Transfer request sent." } : { error: SEND_REFUSALS[outcome] };
  } catch (error) {
    if (isRedirectError(error)) throw error;
    return { error: "We couldn't confirm the transfer. Reload this page to see whether the pass was sent." };
  }
}

/** Refusals whose message the services write for the buyer. */
const REFUND_REFUSALS = new Set([
  "REFUND_REASON_REQUIRED",
  "REFUND_REASON_TOO_LONG",
  "ORDER_NOT_FOUND",
  "ORDER_NOT_REFUNDABLE",
  "ORDER_LOOKUP_FAILED",
  "PAYMENT_NOT_FOUND",
  "REFUND_NOT_ALLOWED",
  "REFUND_ALREADY_EXISTS",
  "REFUND_PASS_USED",
  "PASS_CHECK_UNAVAILABLE",
]);

export async function requestRefund(
  orderId: string,
  _prev: OrderState,
  formData: FormData
): Promise<OrderState> {
  const reason = String(formData.get("reason") ?? "").trim();
  if (!reason) {
    return { error: "Refund reason is required." };
  }
  try {
    await executeMutation(RequestRefundDocument, {
      input: { orderId, reason },
    });
    revalidatePath(`/orders/${orderId}`);
    revalidatePath(`/orders/${orderId}/refund`);
    return { success: "Refund request submitted." };
  } catch (error) {
    if (isRedirectError(error)) throw error;
    if (error instanceof ApiError) {
      // The production router replaces a service's refusal with this text, so the
      // sentence must hold for a used pass as well as for a passing fault.
      if (error.message === "Subgraph errors redacted") {
        return {
          error:
            "We couldn't confirm your refund request. Check your order before trying again. An order cannot be refunded once one of its passes has been used to enter.",
        };
      }
      const code = error.body?.graphQLErrors?.[0]?.extensions?.code;
      if (REFUND_REFUSALS.has(code)) return { error: error.message };
    }
    // Anything else may have failed after the refund was recorded.
    return { error: "We couldn't confirm your refund request. Check your order before trying again." };
  }
}
