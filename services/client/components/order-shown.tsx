"use client";

import { useEffect } from "react";
import { orderShown } from "@/lib/purchase-intent";

const ALWAYS = () => true;

/**
 * Records that the buyer has seen an order in this tab, once the page naming it
 * is visible. In a background tab that is when the buyer comes back to it.
 * `stays` says whether the page will go on naming it: what it drew a while ago
 * may be about to leave the screen.
 */
export function useOrderShown(
  orderId: string | undefined,
  stays: (orderId: string) => boolean = ALWAYS
) {
  useEffect(() => {
    if (!orderId) return;
    const look = () => {
      if (document.visibilityState === "visible" && stays(orderId)) orderShown(orderId);
    };
    look();
    document.addEventListener("visibilitychange", look);
    return () => document.removeEventListener("visibilitychange", look);
  }, [orderId, stays]);
}

/** For a page rendered on the server. */
export function OrderShown({ orderId }: { orderId: string }) {
  useOrderShown(orderId);
  return null;
}
