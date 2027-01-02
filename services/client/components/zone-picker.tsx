"use client";

import { useEffect, useState } from "react";
import { useQuery } from "urql";
import { createAutoAssignSeatedOrder } from "@/app/actions/orders";
import { usePurchase } from "@/components/use-purchase";
import { EarlierOrderQuestion } from "@/components/earlier-order-question";
import { ZoneBalancesDocument } from "@/lib/graphql/generated";
import { zoneCents, zoneChoice } from "@/lib/listing-price";
import { formatCents } from "@/lib/money";
import type { SeatingPlan } from "@/lib/types";
import { Button } from "@/components/ui/button";
import { Input } from "@/components/ui/input";

export function zoneRefusal(message: string) {
  if (/purchase limit exceeded/i.test(message)) return "You’ve reached your buyer limit or this quantity would exceed it. Check your other orders.";
  if (/not active/i.test(message)) return "Sales are paused. Check back later.";
  if (/too high for one order/i.test(message)) return "The total is too high for one order. Choose fewer places.";
  if (/not enough seats|no longer available/i.test(message)) return "Too few places left in this zone. Choose fewer or another zone.";
  return "We couldn’t reserve these places. Please try again.";
}

export function ZonePicker({ ticketId, plan, basePrice, limit }: {
  ticketId: string;
  plan: SeatingPlan;
  basePrice: string;
  limit?: number;
}) {
  const [{ data, error }, refresh] = useQuery({
    query: ZoneBalancesDocument, variables: { id: plan.id }, requestPolicy: "network-only",
  });
  const [chosen, choose] = useState("");
  const [quantity, setQuantity] = useState("1");
  const [submitted, setSubmitted] = useState("");
  const [result, submit, pending, keepForm, question] = usePurchase(
    ticketId, "auto", createAutoAssignSeatedOrder.bind(null, ticketId, plan.id), plan.id,
  );
  useEffect(() => {
    const timer = setInterval(() => refresh({ requestPolicy: "network-only" }), 5000);
    return () => clearInterval(timer);
  }, [refresh]);

  // `data: null` is an answer too; only `undefined` means that none has come.
  if (data === undefined && !error) return <p role="status">Checking availability…</p>;
  const status = data?.seatingPlan?.status;
  if (!error && (status === "DRAFT" || status === "ARCHIVED")) return <p role="status">Sales are paused. Check back later.</p>;
  const current = zoneChoice.safeParse(data?.seatingPlan);
  if (error || status !== "ACTIVE" || !current.success) return (
    <div role="alert">Availability couldn’t be loaded. <Button onClick={() => refresh({ requestPolicy: "network-only" })}>Try again</Button></div>
  );

  const zones = current.data.sections.map(s => {
    const cents = zoneCents(s.price, basePrice);
    // A sold-out zone may still have the zero stored for events priced in the plan.
    return { ...s, left: s.availableSeats, unit: cents === 0 && !s.availableSeats ? null : cents };
  });
  const active = zones.find(z => z.id === chosen)
    ?? zones.find(z => z.left > 0 && z.unit !== null) ?? zones.find(z => z.left > 0) ?? zones[0];
  if (!active) return <p role="status">No zones available.</p>;
  const ga = active.type === "GA";
  const count = Number(quantity);
  const invalid = !Number.isSafeInteger(count) || count < 1 || count > Math.min(active.left, plan.maxSeatsPerOrder);
  const overLimit = ga && !!limit && count > limit;

  return (
    <div className="grid grid-cols-1 items-start gap-5 lg:grid-cols-[minmax(0,1fr)_320px]">
      <section aria-label="Choose a zone" className="grid gap-3">
        {zones.map(zone => (
          <button key={zone.id} type="button" aria-pressed={active.id === zone.id}
            disabled={pending || !zone.left}
            onClick={() => { choose(zone.id); setQuantity("1"); setSubmitted(""); }}
            className="grid min-w-0 grid-cols-[1fr_auto] items-center gap-2 rounded-2xl border border-line bg-card p-4 text-left focus-visible:outline-2 focus-visible:outline-offset-2 disabled:opacity-65 aria-pressed:border-indigo-700 aria-pressed:bg-indigo-50 aria-pressed:text-slate-950">
            <span className="min-w-0 break-words font-semibold">{zone.name} • {zone.type}</span>
            <span className="font-mono font-semibold">{formatCents(zone.unit) ?? "—"}</span>
            <span className="col-span-2 text-sm" aria-live="polite">{zone.left ? zone.left + " left" : "Sold out"}</span>
          </button>
        ))}
      </section>
      <form onSubmit={() => setSubmitted(active.id)} action={submit} ref={keepForm} className="grid min-w-0 grid-cols-1 gap-4 rounded-2xl bg-slate-950 p-5 text-white">
        <input type="hidden" name="sectionId" value={active.id} />
        <h2 className="break-words text-xl font-bold">{active.name}</h2>
        <label htmlFor="auto-quantity">Quantity</label>
        <Input id="auto-quantity" name="quantity" type="number" min={1} max={Math.min(active.left, plan.maxSeatsPerOrder)}
          className="bg-white text-slate-950" required disabled={pending || !active.left}
          value={quantity} onChange={e => { choose(active.id); setQuantity(e.target.value); setSubmitted(""); }} />
        <p className="text-sm text-slate-300">
          Up to {plan.maxSeatsPerOrder} per order. {ga
            ? limit ? `Limit of ${limit} GA places across all zones and all orders.` : "General admission. No assigned seats."
            : "We’ll find the best available seats together."}
        </p>
        <div className="flex justify-between border-t border-white/20 pt-4">
          <span>Subtotal</span><strong className="font-mono">{formatCents(invalid || active.unit === null ? null : count * active.unit) ?? "—"}</strong>
        </div>
        <div role="alert" className="empty:hidden text-sm text-amber-200">
          {!active.left ? "Sold out." : active.unit === null ? "The price of this zone can’t be shown right now, so it can’t be ordered. Please try again later." : overLimit ? "This quantity exceeds your GA buyer limit."
            : count > active.left ? "Choose fewer places." : submitted === active.id && result.error && zoneRefusal(result.error)}
        </div>
        <Button className="bg-lime-200 text-slate-950 hover:bg-lime-100" type="submit" disabled={pending || invalid || overLimit || active.unit === null}>
          {pending ? "Reserving…" : ga ? "Continue to order" : "Find Best Seats"}
        </Button>
        <EarlierOrderQuestion {...question} />
      </form>
    </div>
  );
}
