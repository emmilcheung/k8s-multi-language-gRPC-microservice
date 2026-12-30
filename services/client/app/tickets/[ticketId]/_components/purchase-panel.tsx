"use client";
// Purchase panel component — sticky right-side panel with pricing, CTA, and trust strip

import Link from "next/link";
import { Card } from "@/components/ui/card";
import { Button } from "@/components/ui/button";
import { Badge } from "@/components/ui/badge";
import { MobileActionBar } from "@/components/mobile-action-bar";
import { PurchaseButton } from "@/components/purchase-button";
import { EventCountdown } from "./event-countdown";
import { Check, MapPin } from "lucide-react";
import { saleState } from "@/lib/listing-price";
import { formatPrice } from "@/lib/money";
import type { EventTicket } from "@/lib/types";

interface PurchasePanelProps {
  ticket: EventTicket;
  isSeated: boolean;
  /** Null when the plan could not be read: nobody knows what kind of page follows. */
  zoned?: boolean | null;
  paused?: boolean;
  gaMaxQuantity: number;
  purchaseGate: {
    label: string;
    badge: string;
    badgeClass: string;
    message: string;
  } | null;
}

export function PurchasePanel({
  ticket,
  isSeated,
  zoned,
  paused,
  gaMaxQuantity,
  purchaseGate,
}: PurchasePanelProps) {

  const price = formatPrice(ticket.price);
  const status = saleState(ticket.available, paused);
  const noPrice = status === null || status === "On sale" ? "Price unavailable right now" : status;
  // Nothing is sold at a price that the buyer cannot see. Zones and seats have
  // prices of their own, so their pickers decide this for each one.
  const priceNote = !purchaseGate && !isSeated && price === null
    ? "The price can’t be shown right now, so this ticket can’t be ordered. Please try again later." : null;
  const renderPrimaryAction = (compact = false) => {
    if (purchaseGate) {
      if (purchaseGate.label === "Already Reserved") {
        return (
          <Link href="/orders" className="w-full">
            <Button variant="outline" className="w-full">
              View your orders
            </Button>
          </Link>
        );
      }
      return (
        <Button disabled variant="outline" className="w-full">
          {purchaseGate.label}
        </Button>
      );
    }

    if (isSeated) {
      return (
        <Link href={`/tickets/${ticket.id}/seats`} className="w-full">
          <Button variant="primary" className="w-full">
            {zoned === null ? "Choose your places" : zoned ? "Choose a zone" : "Continue to seat map"}
          </Button>
        </Link>
      );
    }

    if (priceNote) {
      return (
        <Button disabled variant="outline" className="w-full">
          Purchase Ticket
        </Button>
      );
    }

    return (
      <PurchaseButton ticketId={ticket.id} maxQuantity={gaMaxQuantity} compact={compact} />
    );
  };

  return (
    <>
      <aside className="hidden self-start lg:sticky lg:top-20 lg:block">
      <Card elev className="gap-0 p-0">
        {/* From-price ribbon */}
        <div className="flex items-end justify-between gap-3 border-b border-line px-[18px] py-4">
          {price === null ? (
            <p className="text-sm text-mute">{noPrice}</p>
          ) : (
            <div className="flex flex-col gap-0.5">
              <span className="text-[11px] font-semibold uppercase tracking-[0.08em] text-mute">From</span>
              <div className="flex items-baseline gap-1.5">
                <span className="font-mono text-[28px] font-semibold leading-none tracking-tight tabular-nums text-ink">
                  {price}
                </span>
                <span className="text-xs text-mute">+ fees at checkout</span>
              </div>
            </div>
          )}
          {!isSeated && (ticket.available ?? 0) > 0 && (
            <Badge tone="warn" dot>{ticket.available} left</Badge>
          )}
        </div>

        {/* Body */}
        <div className="flex flex-col gap-3.5 px-[18px] py-[18px]">
          {/* Ticket type badges */}
          <div className="flex flex-wrap gap-2">
            {zoned !== null && <Badge tone="accent">{ticket.ticketType ?? "General"}</Badge>}
            {status && <Badge tone="neutral" dot>{status}</Badge>}
            {isSeated && zoned === false && (
              <Badge tone="accent">
                <MapPin className="mr-1 h-3 w-3" />
                Seated
              </Badge>
            )}
          </div>

          {/* Primary CTA */}
          <div className="flex flex-col gap-2">
            {renderPrimaryAction()}

            <p className="text-center text-xs text-mute">
              {purchaseGate
                ? purchaseGate.message
                : priceNote ?? "No hidden fees. Cancel before payment completes."}
            </p>
          </div>

          {/* Event countdown */}
          {ticket.event?.startsAt && (
            <div className="border-t border-line pt-3.5">
              <EventCountdown startsAt={ticket.event.startsAt} />
            </div>
          )}

          {/* Trust strip */}
          <div className="flex flex-wrap gap-x-4 gap-y-1.5 border-t border-line pt-3.5 text-xs text-mute">
            <span className="inline-flex items-center gap-1.5"><Check className="h-3.5 w-3.5 text-ok" />Mobile entry</span>
            <span className="inline-flex items-center gap-1.5"><Check className="h-3.5 w-3.5 text-ok" />Refund-protected</span>
            <span className="inline-flex items-center gap-1.5"><Check className="h-3.5 w-3.5 text-ok" />Transferable</span>
          </div>
        </div>
      </Card>
      </aside>

      <MobileActionBar>
        {/* Wraps, so with large text the action drops below the price instead of being squeezed. */}
        <div className="mx-auto flex max-w-6xl flex-wrap items-end gap-3">
          <div className="shrink-0">
            {price === null ? (
              <p className="text-sm text-mute">{noPrice}</p>
            ) : (
              <>
                <div className="text-[11px] uppercase tracking-wider text-mute">From</div>
                <div className="font-mono text-lg font-semibold text-ink tabular-nums">{price}</div>
              </>
            )}
          </div>
          <div className="flex-1">{renderPrimaryAction(true)}</div>
          {priceNote && <p className="w-full text-xs text-mute">{priceNote}</p>}
        </div>
      </MobileActionBar>
    </>
  );
}
