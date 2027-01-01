"use client";
// Asks before another order is made while an earlier one may have gone unnoticed.

import { useRef } from "react";
import { AlertDialog } from "@base-ui/react/alert-dialog";
import { X } from "lucide-react";
import { Button } from "@/components/ui/button";

export interface EarlierOrderQuestionProps {
  /** The orders asked about, latest first. Empty: nothing is asked. */
  orders: string[];
  /** Where focus goes when the question closes. */
  returnFocus: () => HTMLElement | true;
  onClose: () => void;
  onView: () => void;
  onBuyAnother: () => void;
}

const reference = (orderId: string) => orderId.slice(0, 8).toUpperCase();

export function EarlierOrderQuestion({
  orders,
  returnFocus,
  onClose,
  onView,
  onBuyAnother,
}: EarlierOrderQuestionProps) {
  // Focus goes to the dialog, not to a button of it: Enter still held down from
  // the press that asked would otherwise choose one.
  const popup = useRef<HTMLDivElement>(null);
  const several = orders.length > 1;

  return (
    <AlertDialog.Root open={orders.length > 0} onOpenChange={(open) => !open && onClose()}>
      <AlertDialog.Portal>
        <AlertDialog.Backdrop className="fixed inset-0 z-50 bg-black/60" />
        <AlertDialog.Popup
          ref={popup}
          initialFocus={popup}
          finalFocus={returnFocus}
          className="fixed top-1/2 left-1/2 z-50 flex max-h-[calc(100dvh-2rem)] w-[calc(100vw-2rem)] max-w-sm -translate-x-1/2 -translate-y-1/2 flex-col gap-4 overflow-y-auto rounded-2xl border border-line bg-card p-5 text-left text-ink shadow-xl outline-none"
        >
          <div className="flex items-start justify-between gap-3">
            <AlertDialog.Title className="text-lg font-semibold">
              Nothing new ordered yet
            </AlertDialog.Title>
            <AlertDialog.Close render={<Button type="button" variant="ghost" size="icon-sm" />} aria-label="Close">
              <X />
            </AlertDialog.Close>
          </div>
          <AlertDialog.Description className="text-sm text-mute wrap-anywhere">
            {several ? "Earlier purchases did become orders" : "An earlier purchase did become an order"}
            {" "}({orders.map(reference).join(", ")}). Nothing has been ordered now.
          </AlertDialog.Description>
          <div className="flex flex-wrap justify-end gap-2">
            <Button type="button" variant="outline" size="lg" onClick={onView}>
              {several ? "View your orders" : "View that order"}
            </Button>
            <Button type="button" variant="primary" size="lg" onClick={onBuyAnother}>
              Buy another
            </Button>
          </div>
        </AlertDialog.Popup>
      </AlertDialog.Portal>
    </AlertDialog.Root>
  );
}
