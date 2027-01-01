"use client";

import { useEffect } from "react";
import { orderShown } from "@/lib/purchase-intent";

/**
 * Records that the buyer has seen an order in this tab, once the page naming it
 * is visible. In a background tab that is when the buyer comes back to it.
 */
export function useOrderShown(orderId: string | undefined) {
  useEffect(() => {
    if (!orderId) return;
    const look = () => {
      if (document.visibilityState === "visible") orderShown(orderId);
    };
    look();
    document.addEventListener("visibilitychange", look);
    return () => document.removeEventListener("visibilitychange", look);
  }, [orderId]);
}

/** For a page rendered on the server. */
export function OrderShown({ orderId }: { orderId: string }) {
  useOrderShown(orderId);
  return null;
}
