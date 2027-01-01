"use client";
// Finds out what became of a purchase that was not answered, and says so.

import { useCallback, useEffect, useRef, useState, useSyncExternalStore } from "react";
import Link from "next/link";
import { useRouter } from "next/navigation";
import {
  createAutoAssignSeatedOrder,
  createManualSeatedOrder,
  createOrder,
  currentBuyer,
} from "@/app/actions/orders";
import { useOrderShown } from "@/components/order-shown";
import { useStoredPurchase } from "@/components/use-purchase";
import { Button } from "@/components/ui/button";
import {
  hasPurchases,
  isSending,
  refreshPurchases,
  sendPurchase,
  setAccount,
  shownPurchase,
  startOver,
  subscribePurchases,
  type PlaceOrder,
  type Purchase,
} from "@/lib/purchase-intent";

const CHECK_EVERY_MS = 5_000;
/** After this the page stops asking by itself and leaves it to the buyer. */
const STOP_AFTER_MS = 75_000;

function placeFor(ticketId: string, { kind, planId }: Purchase): PlaceOrder {
  if (kind === "ga") return createOrder.bind(null, ticketId);
  const action = kind === "seats" ? createManualSeatedOrder : createAutoAssignSeatedOrder;
  return action.bind(null, ticketId, planId!);
}

export function PurchaseRecovery({ ticketId }: { ticketId: string }) {
  const router = useRouter();
  const purchase = useStoredPurchase(ticketId);
  const key = purchase?.key;
  const quiet = useSyncExternalStore(
    subscribePurchases,
    () => !!key && isSending(key),
    () => false
  );
  const checking = purchase?.status === "checking" && !quiet;
  const [openedAt] = useState(() => Date.now());
  const [stopped, setStopped] = useState<string>();
  const [watched, setWatched] = useState<string>();
  if (checking && watched !== key) setWatched(key);
  const asked = useRef<string>(undefined);
  const busy = useRef(false);

  // Only the signed-in account's record is shown, checked or cleared. Who that is
  // may have changed while the page was away or while another tab was in use.
  useEffect(() => {
    let retry: ReturnType<typeof setTimeout>;
    const learn = () => {
      if (document.visibilityState === "hidden" || !hasPurchases(ticketId)) return;
      currentBuyer().then(setAccount, () => {
        clearTimeout(retry);
        retry = setTimeout(learn, CHECK_EVERY_MS);
      });
    };
    setAccount(null);
    learn();
    window.addEventListener("storage", learn);
    document.addEventListener("visibilitychange", learn);
    return () => {
      clearTimeout(retry);
      window.removeEventListener("storage", learn);
      document.removeEventListener("visibilitychange", learn);
    };
  }, [ticketId]);

  const check = useCallback(async () => {
    const current = shownPurchase(ticketId);
    // Gone since it was drawn, so draw again.
    if (!current) refreshPurchases();
    if (busy.current || current?.status !== "checking" || isSending(current.key)) return;
    busy.current = true;
    asked.current = current.key;
    try {
      const outcome = await sendPurchase(ticketId, current, placeFor(ticketId, current));
      if (outcome.orderId) router.push(`/orders/${outcome.orderId}`);
    } finally {
      busy.current = false;
    }
  }, [ticketId, router]);

  useEffect(() => {
    if (!checking) return;
    const timer = setInterval(() => {
      const current = shownPurchase(ticketId);
      if (!current || Date.now() - current.sentAt < CHECK_EVERY_MS) return;
      // Every view asks at least once, however old the purchase is.
      if (asked.current === current.key && Date.now() - current.startedAt > STOP_AFTER_MS) {
        setStopped(current.key);
        return;
      }
      void check();
    }, 1_000);
    return () => clearInterval(timer);
  }, [checking, ticketId, check]);

  const placed =
    purchase?.status === "ordered" && watched === key ? purchase.orderId : undefined;
  // The notice goes once the purchase has expired or another has taken its place.
  const stillPlaced = useCallback(
    (orderId: string) => shownPurchase(ticketId)?.orderId === orderId,
    [ticketId]
  );
  useOrderShown(placed, stillPlaced);

  const myOrders = (
    <Link href="/orders" className="font-semibold underline">
      My orders
    </Link>
  );
  let message;
  if (checking) {
    message = (
      <>
        <p>
          {stopped === key
            ? "We couldn’t confirm your order yet."
            : "We’re still checking your order."}{" "}
          It may already be placed: look in {myOrders} before you buy again.
        </p>
        {stopped === key && (
          <Button type="button" size="sm" variant="outline" onClick={() => void check()}>
            Check again
          </Button>
        )}
      </>
    );
  } else if (purchase?.status === "refused" && purchase.settledAt! > openedAt) {
    // Trying again asks about the same purchase; the button gives it up.
    message = (
      <>
        <p>
          We couldn’t confirm an order: {purchase.error}. Look in {myOrders} before you try again.
        </p>
        <Button
          type="button"
          size="sm"
          variant="outline"
          onClick={() => startOver(ticketId, purchase)}
        >
          Start a new order
        </Button>
      </>
    );
  } else if (placed) {
    message = (
      <p>
        Your order was placed.{" "}
        <Link href={`/orders/${placed}`} className="font-semibold underline">
          View order
        </Link>
      </p>
    );
  }
  if (!message) return null;

  return (
    <div
      role="status"
      className="mx-auto mb-4 flex w-full max-w-6xl flex-wrap items-center justify-between gap-3 rounded-xl border border-line bg-card px-4 py-3 text-sm wrap-anywhere"
    >
      {message}
    </div>
  );
}
