"use client";

import { useActionState, useMemo, useState, useSyncExternalStore } from "react";
import { useRouter } from "next/navigation";
import { purchaseBuyer, type PlaceOrderState } from "@/app/actions/orders";
import {
  buy,
  parsePurchase,
  purchaseSnapshot,
  subscribePurchases,
  type PlaceOrder,
  type PurchaseKind,
} from "@/lib/purchase-intent";

export function useStoredPurchase(ticketId: string) {
  const raw = useSyncExternalStore(
    subscribePurchases,
    () => purchaseSnapshot(ticketId),
    () => null
  );
  return useMemo(() => parsePurchase(raw), [raw]);
}

/**
 * `useActionState` for a buy form. The third value stays true while an earlier
 * purchase of this ticket is unresolved, so that it is not bought again.
 */
export function usePurchase(
  ticketId: string,
  kind: PurchaseKind,
  place: PlaceOrder,
  planId?: string
) {
  const router = useRouter();
  const [openedAt] = useState(() => Date.now());
  const purchase = useStoredPurchase(ticketId);
  const [state, submit, pending] = useActionState(
    async (_previous: PlaceOrderState, formData: FormData): Promise<PlaceOrderState> => {
      const outcome = await buy(
        ticketId,
        { kind, planId, place, identify: () => purchaseBuyer(ticketId, kind !== "ga") },
        formData,
        openedAt
      );
      if (outcome.orderId) router.push(`/orders/${outcome.orderId}`);
      return outcome.error ? { error: outcome.error } : {};
    },
    {}
  );
  // A refusal learned by checking afterwards shows where an immediate one would.
  const late =
    purchase?.kind === kind && purchase.status === "refused" && purchase.settledAt! > openedAt
      ? purchase.error
      : undefined;
  const shown = useMemo(() => (late ? { error: late } : state), [late, state]);
  return [shown, submit, pending || purchase?.status === "checking"] as const;
}
