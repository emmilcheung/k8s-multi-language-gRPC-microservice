"use client";

import {
  startTransition,
  useActionState,
  useCallback,
  useEffect,
  useMemo,
  useRef,
  useState,
  useSyncExternalStore,
} from "react";
import { useRouter } from "next/navigation";
import { abandonPurchase, purchaseBuyer, type PlaceOrderState } from "@/app/actions/orders";
import {
  buy,
  expiresIn,
  parsePurchase,
  purchaseSnapshot,
  refreshPurchases,
  subscribePurchases,
  type PlaceOrder,
  type PurchaseKind,
  type Question,
} from "@/lib/purchase-intent";
import type { EarlierOrderQuestionProps } from "@/components/earlier-order-question";

export function useStoredPurchase(ticketId: string) {
  const raw = useSyncExternalStore(
    subscribePurchases,
    () => purchaseSnapshot(ticketId),
    () => null
  );
  const purchase = useMemo(() => parsePurchase(raw), [raw]);
  // Nothing is written when a record expires, so the page has to be told.
  useEffect(() => {
    if (!purchase) return;
    const timer = setTimeout(refreshPurchases, expiresIn(purchase) + 50);
    return () => clearTimeout(timer);
  }, [purchase]);
  return purchase;
}

/** A press of the buy button, or the answer to what an earlier one asked. */
interface Press {
  form: FormData;
  pressedAt: number;
  answered?: Question;
}

/** A question on screen, with the form whose press it held back. */
interface Asked {
  question: Question;
  form: FormData;
  opener: Element | null;
}

/**
 * `useActionState` for a buy form. The third value stays true while an earlier
 * purchase of this ticket is unresolved, so that it is not bought again. The form
 * takes the fourth as its `ref`, and `EarlierOrderQuestion` takes the fifth.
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
  const [asked, setAsked] = useState<Asked>();
  // Read and cleared at once, so that an answer is used only once.
  const unanswered = useRef<Asked>(undefined);
  // React resets a form once its action is done; a press that asked keeps it.
  const keepForm = useRef(false);
  // Listened to on the form itself: React calls no handler while it commits.
  const formRef = useCallback((form: HTMLFormElement | null) => {
    const stop = (event: Event) => {
      if (keepForm.current) event.preventDefault();
    };
    form?.addEventListener("reset", stop);
    return () => form?.removeEventListener("reset", stop);
  }, []);
  const [state, submit, pending] = useActionState(
    async (
      _previous: PlaceOrderState,
      { form, pressedAt, answered }: Press
    ): Promise<PlaceOrderState> => {
      const opener = document.activeElement;
      keepForm.current = false;
      const outcome = await buy(
        ticketId,
        {
          kind,
          planId,
          place,
          abandon: (key, buyer) => abandonPurchase(ticketId, kind !== "ga", key, buyer),
          identify: () => purchaseBuyer(ticketId, kind !== "ga"),
          answered,
          pressedAt,
        },
        form,
        openedAt
      );
      if (outcome.ask) {
        keepForm.current = true;
        unanswered.current = { question: outcome.ask, form, opener };
        setAsked(unanswered.current);
      }
      if (outcome.orderId) router.push(`/orders/${outcome.orderId}`);
      return outcome.error ? { error: outcome.error } : {};
    },
    {}
  );
  const close = () => {
    const open = unanswered.current;
    unanswered.current = undefined;
    // `opener` stays, for focus to go back to it.
    setAsked((shown) => shown && { ...shown, question: { ...shown.question, orders: [] } });
    return open;
  };
  const dialog: EarlierOrderQuestionProps = {
    orders: asked?.question.orders ?? [],
    returnFocus: () => (asked?.opener instanceof HTMLElement ? asked.opener : true),
    onClose: () => void close(),
    onView: () => {
      const open = close();
      if (!open) return;
      const [latest, another] = open.question.orders;
      router.push(another ? "/orders" : `/orders/${latest}`);
    },
    onBuyAnother: () => {
      const open = close();
      if (!open) return;
      const press = { form: open.form, pressedAt: Date.now(), answered: open.question };
      startTransition(() => submit(press));
    },
  };
  // A refusal learned by checking afterwards shows where an immediate one would.
  const late =
    purchase?.kind === kind && purchase.status === "refused" && purchase.settledAt! > openedAt
      ? purchase.error
      : undefined;
  const shown = useMemo(() => (late ? { error: late } : state), [late, state]);
  // Timed at the press: one made while another is running waits for its turn.
  const press = useCallback(
    (form: FormData) => submit({ form, pressedAt: Date.now() }),
    [submit]
  );
  return [shown, press, pending || purchase?.status === "checking", formRef, dialog] as const;
}
