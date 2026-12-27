"use client";

import { useActionState, useEffect, useState } from "react";
import { useRouter } from "next/navigation";
import { useQuery } from "urql";
import { createAutoAssignSeatedOrder } from "@/app/actions/orders";
import { ZoneBalancesDocument } from "@/lib/graphql/generated";
import type { PriceTier, SeatingPlan } from "@/lib/types";
import { Button } from "@/components/ui/button";
import { Input } from "@/components/ui/input";

export function zoneRefusal(message: string) {
  if (/purchase limit exceeded/i.test(message)) return "You’ve reached your buyer limit or this quantity would exceed it. Check your other orders.";
  if (/not active/i.test(message)) return "Sales are paused. Check back later.";
  if (/not enough seats|no longer available/i.test(message)) return "Too few places left in this zone. Choose fewer or another zone.";
  return "We couldn’t reserve these places. Please try again.";
}

export function ZonePicker({ ticketId, plan, basePrice, priceTiers, limit }: {
  ticketId: string;
  plan: SeatingPlan;
  basePrice: string;
  priceTiers: PriceTier[];
  limit?: number;
}) {
  const router = useRouter();
  const [{ data, error }, refresh] = useQuery({
    query: ZoneBalancesDocument, variables: { id: plan.id }, requestPolicy: "network-only",
  });
  const [chosen, choose] = useState("");
  const [quantity, setQuantity] = useState("1");
  const [result, submit, pending] = useActionState(
    createAutoAssignSeatedOrder.bind(null, ticketId, plan.id), {},
  );
  useEffect(() => {
    const timer = setInterval(() => refresh({ requestPolicy: "network-only" }), 5000);
    return () => clearInterval(timer);
  }, [refresh]);

  const current = data?.seatingPlan;
  const sections = plan.sections ?? [];
  const changed = !!current && (current.sections.length !== sections.length ||
    current.sections.some(s => !sections.some(zone => zone.id === s.id)));
  useEffect(() => {
    if (changed) router.refresh();
  }, [changed, router]);

  if (error || (data && !current)) return (
    <div role="alert">Availability couldn’t be loaded. <Button onClick={() => refresh({ requestPolicy: "network-only" })}>Try again</Button></div>
  );
  if (!current || changed) return <p role="status">Checking availability…</p>;
  if (current.status !== "ACTIVE") return <p role="status">Sales are paused. Check back later.</p>;

  const balances = new Map(current.sections.map(s => [s.id, s]));
  const zones = sections.map(s => ({
    ...s,
    name: balances.get(s.id)!.name,
    left: balances.get(s.id)!.availableSeats,
    unit: Number(s.price ?? priceTiers.find(t => t.id === s.priceTierId)?.price ?? basePrice),
  }));
  const active = zones.find(z => z.id === chosen) ?? zones.find(z => z.left > 0) ?? zones[0];
  if (!active) return <p role="status">No zones available.</p>;
  const ga = active.type === "ga";
  const count = Number(quantity);
  const invalid = !Number.isSafeInteger(count) || count < 1 || count > Math.min(active.left, plan.maxSeatsPerOrder);
  const overLimit = ga && !!limit && count > limit;

  return (
    <div className="grid items-start gap-5 lg:grid-cols-[minmax(0,1fr)_320px]">
      <section aria-label="Choose a zone" className="grid gap-3">
        {zones.map(zone => (
          <button key={zone.id} type="button" aria-pressed={active.id === zone.id}
            disabled={pending || !zone.left}
            onClick={() => { choose(zone.id); setQuantity("1"); }}
            className="grid min-w-0 grid-cols-[1fr_auto] items-center gap-2 rounded-2xl border border-line bg-card p-4 text-left focus-visible:outline-2 focus-visible:outline-offset-2 disabled:opacity-65 aria-pressed:border-indigo-700 aria-pressed:bg-indigo-50 aria-pressed:text-slate-950">
            <span className="min-w-0 break-words font-semibold">{zone.name} • {zone.type.toUpperCase()}</span>
            <span className="font-mono font-semibold">${zone.unit.toFixed(2)}</span>
            <span className="col-span-2 text-sm" aria-live="polite">{zone.left ? zone.left + " left" : "Sold out"}</span>
          </button>
        ))}
      </section>
      <form action={submit} className="grid gap-4 rounded-2xl bg-slate-950 p-5 text-white">
        <input type="hidden" name="sectionId" value={active.id} />
        <h2 className="break-words text-xl font-bold">{active.name}</h2>
        <label htmlFor="auto-quantity">Quantity</label>
        <Input id="auto-quantity" name="quantity" type="number" min={1} max={Math.min(active.left, plan.maxSeatsPerOrder)}
          className="bg-white text-slate-950" required disabled={pending || !active.left}
          value={quantity} onChange={e => setQuantity(e.target.value)} />
        <p className="text-sm text-slate-300">
          Up to {plan.maxSeatsPerOrder} per order. {ga
            ? limit ? `Limit of ${limit} GA places across all zones and all orders.` : "General admission. No assigned seats."
            : "We’ll find the best available seats together."}
        </p>
        <div className="flex justify-between border-t border-white/20 pt-4">
          <span>Subtotal</span><strong className="font-mono">{invalid ? "—" : "$" + (count * active.unit).toFixed(2)}</strong>
        </div>
        <div role="alert" className="empty:hidden text-sm text-amber-200">
          {!active.left ? "Sold out. Choose another zone." : overLimit ? "This quantity exceeds your GA buyer limit."
            : count > active.left ? "Choose fewer places." : result.error && zoneRefusal(result.error)}
        </div>
        <Button className="bg-lime-200 text-slate-950 hover:bg-lime-100" type="submit" disabled={pending || invalid || overLimit}>
          {pending ? "Reserving…" : ga ? "Continue to order" : "Find Best Seats"}
        </Button>
      </form>
    </div>
  );
}
