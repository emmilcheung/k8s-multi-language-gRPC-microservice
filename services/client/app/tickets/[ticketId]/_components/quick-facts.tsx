// Quick facts strip component — displays date, venue, age rating, status

import { Badge } from "@/components/ui/badge";
import { CalendarDays, MapPin } from "lucide-react";
import { saleState } from "@/lib/listing-price";
import { formatPrice } from "@/lib/money";
import type { EventTicket } from "@/lib/types";

interface QuickFactsProps {
  ticket: EventTicket;
  gaRemaining: number | null;
  /** The price is the lowest of several. */
  startingPrice?: boolean;
  paused?: boolean;
}

export function QuickFacts({ ticket, gaRemaining, startingPrice, paused }: QuickFactsProps) {
  const dateStr = ticket.event?.startsAt
    ? new Date(ticket.event.startsAt).toLocaleDateString("en-US", {
        weekday: "short",
        month: "long",
        day: "numeric",
      })
    : "—";

  const venueStr = ticket.event?.venueName ?? "TBA";
  const price = formatPrice(ticket.price);
  const status = saleState(ticket.available, paused);
  const onSale = status === "On sale";

  return (
    <div className="border-y border-line py-4 grid grid-cols-2 sm:grid-cols-4 gap-4">
      {/* Date */}
      <div className="flex flex-col gap-2">
        <div className="text-xs text-mute uppercase tracking-wider font-medium">
          Date
        </div>
        <div className="flex items-center gap-2">
          <CalendarDays className="w-4 h-4 text-accent shrink-0" />
          <span className="text-sm font-semibold text-ink">{dateStr}</span>
        </div>
      </div>

      {/* Venue */}
      <div className="flex flex-col gap-2">
        <div className="text-xs text-mute uppercase tracking-wider font-medium">
          Venue
        </div>
        <div className="flex items-center gap-2">
          <MapPin className="w-4 h-4 text-accent shrink-0" />
          <span className="text-sm font-semibold text-ink">{venueStr}</span>
        </div>
      </div>

      {/* Price */}
      <div className="flex flex-col gap-2">
        <div className="text-xs text-mute uppercase tracking-wider font-medium">
          {startingPrice && price !== null ? "From" : "Price"}
        </div>
        {price === null ? (
          <span className="text-sm text-mute">
            {/* Without a sale there may be no price to tell, which is no fault. */}
            {status === null || onSale ? "Price unavailable right now" : "—"}
          </span>
        ) : (
          <span className="text-sm font-semibold text-ink font-mono tabular-nums">
            {price}
          </span>
        )}
      </div>

      {/* Status / Availability */}
      <div className="flex flex-col gap-2">
        <div className="text-xs text-mute uppercase tracking-wider font-medium">
          Status
        </div>
        {status === null ? (
          <span className="text-sm text-mute">Status unavailable right now</span>
        ) : gaRemaining != null ? (
          <span className="text-sm font-semibold text-ink font-mono tabular-nums">
            {gaRemaining} left
          </span>
        ) : (
          <Badge tone={onSale ? "ok" : "bad"}>{status}</Badge>
        )}
      </div>
    </div>
  );
}
