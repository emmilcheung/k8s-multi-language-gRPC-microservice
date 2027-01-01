"use client";
// components/purchase-button.tsx — Client Component that submits createOrder.
// Full-width violet CTA with ShoppingCart icon and glow on hover.
// Supports an optional `maxQuantity` prop for GA tickets with quota; when > 1,
// shows a quantity stepper so the buyer can purchase multiple units at once.

import { useId } from "react";
import { Button } from "@/components/ui/button";
import { Input } from "@/components/ui/input";
import { Label } from "@/components/ui/label";
import { cn } from "@/lib/utils";
import { ShoppingCart, Loader2, AlertCircle } from "lucide-react";
import { createOrder } from "@/app/actions/orders";
import { usePurchase } from "@/components/use-purchase";
import { EarlierOrderQuestion } from "@/components/earlier-order-question";

interface PurchaseButtonProps {
  ticketId: string;
  /**
   * Maximum quantity the buyer can select (defaults to 1).
   * When > 1, a quantity stepper is shown above the CTA.
   */
  maxQuantity?: number;
  /** One-row layout for the mobile action bar. */
  compact?: boolean;
}

export function PurchaseButton({ ticketId, maxQuantity = 1, compact = false }: PurchaseButtonProps) {
  // The page renders this twice (side panel and mobile bar); ids must not clash.
  const quantityId = useId();
  const limitId = useId();
  const boundAction = createOrder.bind(null, ticketId);
  const [state, formAction, pending, keepForm, question] = usePurchase(ticketId, "ga", boundAction);

  return (
    <form
      action={formAction}
      ref={keepForm}
      className={cn("w-full flex gap-3", compact ? "flex-row flex-wrap items-end" : "flex-col")}
    >
      {state?.error && (
        <div
          role="alert"
          className="flex w-full items-start gap-2 text-sm text-destructive bg-destructive/10 border border-destructive/20 rounded-xl px-3 py-2.5"
        >
          <AlertCircle className="w-4 h-4 shrink-0 mt-0.5" />
          <span className="min-w-0 wrap-anywhere">{state.error}</span>
        </div>
      )}

      {/* Quantity stepper — only shown when quota > 1 */}
      {maxQuantity > 1 && (
        <div className={cn("flex flex-col gap-1.5", compact && "w-min min-w-16 shrink-0 gap-0.5")}>
          <Label htmlFor={quantityId} className="text-xs font-medium text-mute uppercase tracking-wider">
            Quantity
          </Label>
          <Input
            id={quantityId}
            aria-describedby={limitId}
            name="quantity"
            type="number"
            min={1}
            max={maxQuantity}
            defaultValue={1}
            className="w-full"
          />
          <p id={limitId} className={cn("text-xs text-mute", compact && "sr-only")}>
            Up to {maxQuantity} per order
          </p>
        </div>
      )}

      {/* Hidden quantity=1 for single-unit tickets (keeps server action contract stable). */}
      {maxQuantity <= 1 && (
        <input type="hidden" name="quantity" value="1" />
      )}

      <Button
        type="submit"
        className={cn(
          "gap-2 bg-accent hover:bg-accent/90 text-on-accent",
          // No min-w-0 here: the button keeps its label width and takes a new row.
          compact ? "flex-1" : "w-full",
        )}
        disabled={pending}
      >
        {pending ? (
          <>
            <Loader2 className="w-4 h-4 animate-spin" />
            Processing…
          </>
        ) : (
          <>
            <ShoppingCart className="w-4 h-4" />
            Purchase Ticket
          </>
        )}
      </Button>
      <EarlierOrderQuestion {...question} />
    </form>
  );
}
