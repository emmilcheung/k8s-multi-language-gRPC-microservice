"use client";
// components/seat-map-client.tsx — Interactive seat map for seated ticket checkout.
//
// Layout:
//  - Section tabs (if plan has multiple sections)
//  - Seat grid: colour-coded by status (available / held / reserved / sold / blocked)
//  - Selection sidebar: selected seats, total price, confirm / auto-assign CTA
//  - Auto-assign panel: section + quantity selector for best-available flow
//
// Availability is polled every 5 s via urql useQuery (network-only).
// Hold/release mutations go through Kong's /graphql endpoint via useMutation.
//
// Security: userId is NEVER sent from this component — it is derived server-side
// from the Kong-injected X-User-Id header.

import { useState, useEffect, useTransition, useRef, useMemo, useCallback } from "react";
import { useQuery, useMutation } from "urql";
import { Button } from "@/components/ui/button";
import {
  Loader2,
  AlertCircle,
  CheckCircle,
  Shuffle,
  X,
  RefreshCw,
} from "lucide-react";
import { seatChoice } from "@/lib/listing-price";
import { formatCents, toCents } from "@/lib/money";
import { cn } from "@/lib/utils";
import type { SeatingPlan, SeatStatus, Section, PriceTier } from "@/lib/types";
import {
  SeatingPlanAvailabilityDocument,
  HoldSeatsDocument,
  ReleaseSeatsDocument,
} from "@/lib/graphql/generated";
import {
  createManualSeatedOrder,
  createAutoAssignSeatedOrder,
} from "@/app/actions/orders";
import { usePurchase } from "@/components/use-purchase";
import { EarlierOrderQuestion } from "@/components/earlier-order-question";
import { Input } from "@/components/ui/input";
import { Label } from "@/components/ui/label";
import { Card, CardContent } from "@/components/ui/card";
import { MobileActionBar } from "@/components/mobile-action-bar";
import { SeatGrid } from "@/components/system/seat-grid";
import { HoldTimerRibbon } from "@/components/system/hold-timer";
import { seatDisplayLabel, seatName, seatParts } from "@/lib/seat-label";


interface SeatCell {
  id: string;
  label: string;
  row: string;
  number: string;
  showFullLabel: boolean;
  status: SeatStatus;
  sectionId: string;
  sectionName: string;
}

interface Props {
  ticketId: string;
  planId: string;
  plan: SeatingPlan;
  basePrice: string;
  priceTiers?: PriceTier[];
  /** From the seating plan: "manual" or "auto" */
  assignmentMode?: "manual" | "auto";
}

// ─── component ────────────────────────────────────────────────────────────────

export function SeatMapClient({ ticketId, planId, plan, basePrice, priceTiers = [], assignmentMode = "manual" }: Props) {
  // Availability via urql — network-only so every fetch bypasses cache.
  const [{ data: availData, error: availError, operation: availRequest }, reexecute] = useQuery({
    query: SeatingPlanAvailabilityDocument,
    variables: { id: planId },
    requestPolicy: "network-only",
  });
  const seatPlan = useMemo(() => seatChoice.safeParse(availData?.seatingPlan).data, [availData]);
  // `data: null` is an answer too; only `undefined` means that none has come.
  const loadError = availError || (availData !== undefined && !seatPlan) ? "Could not load seat availability. Please refresh." : null;

  // Keep every section's labels so switching tabs never changes a selection.
  const seatMap = useMemo(() => {
    const map: Record<string, SeatCell> = {};
    const names = new Map(plan.sections?.map((section) => [section.id, section.name]));
    for (const section of seatPlan?.sections ?? []) {
      for (const seat of section.seats) {
        const showFullLabel = !seat.label.trim();
        const [labelRow, labelNumber] = seatParts(seat.label);
        map[seat.id] = {
          id: seat.id,
          label: seatDisplayLabel({ rowLabel: "", columnNumber: 0, ...seat }),
          row: seat.rowLabel?.replace(/^R(\d+)$/i, "$1") || labelRow,
          number: showFullLabel ? String(seat.columnNumber) : labelNumber,
          showFullLabel,
          status: seat.status.toLowerCase() as SeatStatus,
          sectionId: section.id,
          sectionName: names.get(section.id) ?? "",
        };
      }
    }
    return map;
  }, [seatPlan, plan.sections]);

  // A reply may only change holds that existed when its request was sent. So
  // every confirmed hold gets a number, and every availability request carries
  // the last number given out by then.
  const holdCount = useRef(0);
  // The number of the latest confirmed hold of each seat.
  const confirmedRef = useRef(new Map<string, number>());
  // The latest hold request of each selected seat. Replies to earlier ones are stale.
  const attemptRef = useRef(new Map<string, symbol>());
  const refreshAvailability = useCallback(() => {
    reexecute({ requestPolicy: "network-only", holdsSeen: holdCount.current });
  }, [reexecute]);

  // Hold/release mutations through Kong /graphql.
  const [, executeHoldSeats] = useMutation(HoldSeatsDocument);
  const [, executeReleaseSeats] = useMutation(ReleaseSeatsDocument);

  // Currently selected seat IDs (manual selection mode).
  const [selectedIds, setSelectedIds] = useState<Set<string>>(new Set());
  // Seat IDs the current user has successfully held server-side.
  const [heldIds, setHeldIds] = useState<Set<string>>(new Set());
  // Hold expiry timestamp.
  const [holdExpiresAt, setHoldExpiresAt] = useState<string | null>(null);
  // Live countdown seconds remaining (null = no active hold).
  const [holdSecondsLeft, setHoldSecondsLeft] = useState<number | null>(null);
  const [holdJustExpired, setHoldJustExpired] = useState(false);

  // Section tab selection.
  const sections: Section[] = useMemo(() => plan.sections ?? [], [plan.sections]);
  const [activeSectionIdx, setActiveSectionIdx] = useState(0);
  const activeSection: Section | undefined = sections[activeSectionIdx];

  // Auto-assign mode is now determined by the plan, not buyer choice.
  const isAutoAssignMode = assignmentMode === "auto";
  const [autoQuantity, setAutoQuantity] = useState(1);

  // Hold action state.
  const [holdError, setHoldError] = useState<string | null>(null);
  const [, startHoldTransition] = useTransition();

  // Manual order action (bound below in JSX to avoid type issues with useActionState).
  const boundManual = createManualSeatedOrder.bind(null, ticketId, planId);
  const boundAutoAssign = createAutoAssignSeatedOrder.bind(null, ticketId, planId);
  const [manualState, manualFormAction, manualPending, keepManualForm, manualQuestion] = usePurchase(ticketId, "seats", boundManual, planId);
  const [autoState, autoFormAction, autoPending, keepAutoForm, autoQuestion] = usePurchase(ticketId, "auto", boundAutoAssign, planId);

  // ── 5 s availability polling ──────────────────────────────────────────────

  useEffect(() => {
    const timer = setInterval(refreshAvailability, 5000);
    return () => clearInterval(timer);
  }, [refreshAvailability]);

  // ── hold countdown timer ──────────────────────────────────────────────────

  useEffect(() => {
    if (!holdExpiresAt) {
      setHoldSecondsLeft(null);
      return;
    }

    const tick = () => {
      const secs = Math.max(0, Math.round((new Date(holdExpiresAt).getTime() - Date.now()) / 1000));
      setHoldSecondsLeft(secs);
    };

    tick();
    const timer = setInterval(tick, 1000);
    return () => clearInterval(timer);
  }, [holdExpiresAt]);

  // ── after a refused order ────────────────────────────────────────────────

  const prevSelectedRef = useRef<Set<string>>(new Set());
  // A refused or unanswered order may have freed held seats. The error does not
  // say which, so from then on availability decides.
  const orderRefused = useRef(false);

  useEffect(() => {
    if (!manualState.error) return;
    orderRefused.current = true;
    refreshAvailability();
  }, [manualState, refreshAvailability]);

  useEffect(() => {
    if (!orderRefused.current || availError) return;
    const holdsSeen: number = availRequest?.context.holdsSeen ?? 0;
    // A seat that is held or reserved, or that the answer lacks, may still be the buyer's.
    const freed = new Set([...heldIds].filter((id) =>
      confirmedRef.current.get(id)! <= holdsSeen
      && ["available", "sold", "blocked"].includes(seatMap[id]?.status ?? "")));
    if (freed.size === 0) return;
    const rest = (ids: Set<string>) => new Set([...ids].filter((id) => !freed.has(id)));
    // Forgotten here too, so that no release is sent for them.
    prevSelectedRef.current = rest(prevSelectedRef.current);
    setSelectedIds(rest);
    setHeldIds(rest);
    if (rest(heldIds).size === 0) setHoldExpiresAt(null);
    // Once for each answer.
    // eslint-disable-next-line react-hooks/exhaustive-deps
  }, [availData, seatMap]);

  // ── seat selection helpers ────────────────────────────────────────────────

  const seatStatus = (seatId: string): SeatStatus => {
    if (seatMap[seatId]?.status === "blocked") return "blocked";
    if (heldIds.has(seatId)) return "held"; // held by the current user
    return seatMap[seatId]?.status ?? "available";
  };

  const isSeatSelectable = (seatId: string): boolean =>
    seatStatus(seatId) === "available" || selectedIds.has(seatId);

  const toggleSeat = (seatId: string) => {
    if (!isSeatSelectable(seatId)) return;
    if (!selectedIds.has(seatId) && selectedIds.size >= plan.maxSeatsPerOrder) {
      setHoldError(`You can select up to ${plan.maxSeatsPerOrder} seats per order.`);
      return;
    }

    if (holdJustExpired) setHoldJustExpired(false);

    setSelectedIds((prev) => {
      const next = new Set(prev);
      if (next.has(seatId)) {
        next.delete(seatId);
      } else {
        next.add(seatId);
      }
      return next;
    });
  };

  // ── hold on selection change ──────────────────────────────────────────────

  useEffect(() => {
    if (holdExpiresAt && holdSecondsLeft === 0) {
      setHoldJustExpired(true);
      setSelectedIds(new Set());
      setHeldIds(new Set());
      setHoldExpiresAt(null);
      prevSelectedRef.current = new Set();
      refreshAvailability();
    }
  }, [holdExpiresAt, holdSecondsLeft, refreshAvailability]);

  useEffect(() => {
    const prev = prevSelectedRef.current;
    const current = selectedIds;

    const toHold = [...current].filter((id) => !prev.has(id));
    const toRelease = [...prev].filter((id) => !current.has(id));

    prevSelectedRef.current = new Set(current);
    toRelease.forEach((id) => attemptRef.current.delete(id));

    if (toHold.length > 0) {
      const attempt = Symbol("hold");
      toHold.forEach((id) => attemptRef.current.set(id, attempt));
      startHoldTransition(async () => {
        const { data: holdData, error: holdErr } = await executeHoldSeats({ planId, seatIds: toHold });
        // Seats released or chosen again since then are a newer matter.
        const current = toHold.filter((id) => attemptRef.current.get(id) === attempt);
        if (current.length === 0) return;
        if (holdErr) {
          setHoldError(holdErr.message);
          refreshAvailability();
          // Revert selection for seats that couldn't be held.
          setSelectedIds((prev) => {
            const next = new Set(prev);
            current.forEach((id) => next.delete(id));
            return next;
          });
        } else {
          const held = (holdData?.holdSeats.held ?? []).filter((id) => current.includes(id));
          holdCount.current += 1;
          held.forEach((id) => confirmedRef.current.set(id, holdCount.current));
          setHeldIds((prev) => new Set([...prev, ...held]));
          if (holdData?.holdSeats.expiresAt) setHoldExpiresAt(holdData.holdSeats.expiresAt);
          setHoldJustExpired(false);
          setHoldError(null);
        }
      });
    }

    if (toRelease.length > 0) {
      startHoldTransition(async () => {
        await executeReleaseSeats({ planId, seatIds: toRelease });
        // Not for a seat that has been chosen again meanwhile.
        const released = toRelease.filter((id) => !attemptRef.current.has(id));
        setHeldIds((prev) => {
          const next = new Set(prev);
          released.forEach((id) => next.delete(id));
          return next;
        });
      });
    }
    // eslint-disable-next-line react-hooks/exhaustive-deps
  }, [selectedIds]);

  // ── grid building ─────────────────────────────────────────────────────────

  const grid = Object.values(seatMap).filter((seat) => seat.sectionId === activeSection?.id);
  const selectionName = (id: string) => {
    const seat = seatMap[id];
    return seat ? seatName(seat.label, seat.sectionName) : "Seat unavailable";
  };

  // The price of one seat per section in cents: the section's own, that of its
  // price tier, or the event's. Null when the one that counts cannot be shown.
  const sectionCents = useMemo(() => {
    const map = new Map<string, number | null>();
    for (const section of sections) {
      map.set(section.id, toCents(
        section.price !== null ? section.price
          : section.priceTierId ? priceTiers.find((t) => t.id === section.priceTierId)?.price
          : basePrice));
    }
    return map;
  }, [sections, priceTiers, basePrice]);

  /** Null also for a seat that the last answer does not have: nobody knows its section then. */
  const seatCents = (sectionId?: string) => sectionCents.get(sectionId ?? "") ?? null;
  const activeCents = seatCents(activeSection?.id);
  const autoTotal = formatCents(activeCents === null ? null : autoQuantity * activeCents) ?? "—";

  const selectedArray = [...selectedIds];
  // Per-seat price from its section (look up sectionId via seat map).
  const seatTotalCents = selectedArray.reduce<number | null>((sum, seatId) => {
    const cents = seatCents(seatMap[seatId]?.sectionId);
    return sum === null || cents === null ? null : sum + cents;
  }, 0);
  const seatTotal = formatCents(seatTotalCents) ?? "—";

  // Nothing is sold at a price that the buyer cannot see.
  const noPrice = isAutoAssignMode ? Boolean(activeSection) && activeCents === null : seatTotalCents === null;
  const priceNote = noPrice && !loadError
    ? "The price can’t be shown right now, so these seats can’t be reserved. Please try again later." : null;

  // The sidebar's error is off screen on small screens, so the bar repeats it.
  const barError = priceNote ?? (isAutoAssignMode ? autoState?.error : manualState?.error);

  // ── render ────────────────────────────────────────────────────────────────

  return (
    <div className="flex flex-col gap-6">
      {/* Section tabs as filter chip row */}
      {sections.length > 1 && (
        <div className="flex gap-2 flex-wrap">
          {sections.map((sec, idx) => {
            const isActive = idx === activeSectionIdx;
            const price = sec.price === null && !sec.priceTierId ? null : formatCents(seatCents(sec.id));
            const label = `${sec.name} • ${sec.type.toUpperCase()}${price ? ` • ${price}` : ""}`;
            return (
              <button
                key={sec.id}
                onClick={() => setActiveSectionIdx(idx)}
                className={cn(
                  "px-3 py-1.5 rounded-sm text-xs font-medium border transition-colors",
                  isActive
                    ? "bg-accent text-accent-ink border-accent"
                    : "bg-subtle text-mute border-line hover:border-line/80"
                )}
              >
                {label}
              </button>
            );
          })}
        </div>
      )}

      {/* Mode indicator (no toggle — determined by seller's plan) */}
      <div className="flex items-center justify-between">
        <p className="text-sm text-mute">
          {isAutoAssignMode
            ? "Best available seats will be automatically selected for you."
            : "Click seats on the map to select them manually."}
        </p>
      </div>

      <div className="grid grid-cols-1 gap-4 lg:grid-cols-[minmax(0,1fr)_300px]">
        {/* Seat map */}
        <div className="flex flex-col gap-4">
          {/* Hold timer ribbon */}
          {holdExpiresAt && selectedArray.length > 0 && (
            <HoldTimerRibbon
              expiresAt={holdExpiresAt}
              tone="accent"
              onExpire={() => {
                // Trigger the existing hold-expiry handler
                setHoldJustExpired(true);
                setSelectedIds(new Set());
                setHeldIds(new Set());
                setHoldExpiresAt(null);
                prevSelectedRef.current = new Set();
                reexecute({ requestPolicy: "network-only" });
              }}
            />
          )}

          <Card className="p-6">
            {/* Legend */}
            <div className="flex flex-wrap gap-3 text-xs text-mute mb-4">
              <span className="flex items-center gap-1.5">
                <span className="w-3 h-3 rounded-sm bg-subtle border border-line" />
                Available
              </span>
              <span className="flex items-center gap-1.5">
                <span className="w-3 h-3 rounded-sm bg-warn-soft border border-warn" />
                On hold
              </span>
              <span className="flex items-center gap-1.5">
                <span className="w-3 h-3 rounded-sm bg-line border border-line" />
                Sold
              </span>
              <span className="flex items-center gap-1.5">
                <span className="w-3 h-3 rounded-sm bg-slate-200 text-slate-600 text-center leading-3">×</span>
                Blocked
              </span>
              <span className="flex items-center gap-1.5">
                <span className="w-3 h-3 rounded-sm bg-accent border border-accent" />
                Selected
              </span>
            </div>

            {loadError && (
              <div
                role="alert"
                className="flex items-start gap-2 text-sm text-bad bg-bad-soft border border-bad/20 rounded-md px-3 py-2.5 mb-4"
              >
                <AlertCircle className="w-4 h-4 shrink-0 mt-0.5" />
                <span>{loadError}</span>
                <button
                  onClick={() => reexecute({ requestPolicy: "network-only" })}
                  className="ml-auto shrink-0 text-bad hover:text-bad/80"
                  aria-label="Retry"
                >
                  <RefreshCw className="w-3.5 h-3.5" />
                </button>
              </div>
            )}

            {holdError && (
              <div
                role="alert"
                className="flex items-start gap-2 text-sm text-bad bg-bad-soft border border-bad/20 rounded-md px-3 py-2.5 mb-4"
              >
                <AlertCircle className="w-4 h-4 shrink-0 mt-0.5" />
                <span>{holdError}</span>
              </div>
            )}

            {/* Stage indicator */}
            <div className="text-center py-2 mb-4">
              <div className="h-px bg-line mx-8 mb-1" />
              <p className="text-[10px] text-mute uppercase tracking-widest">Stage</p>
            </div>

            {/* Grid or loading state */}
            {!seatPlan && !loadError ? (
              <div className="flex items-center justify-center py-12">
                <Loader2 className="w-6 h-6 animate-spin text-accent" />
              </div>
            ) : !seatPlan ? null : grid.length === 0 ? (
              <p className="text-center text-sm text-mute py-8">
                No seats found for this section.
              </p>
            ) : (
              <SeatGrid
                seats={grid.map((seat) => {
                  // Determine the displayed status:
                  // Blocked seats always win over stale selections.
                  // 1. If selected by current user → "selected"
                  // 2. If held by current user (server-side) → "selected" (they own it)
                  // 3. If held by someone else or sold → "held" or "sold"
                  // 4. Otherwise available
                  const isSelected = selectedIds.has(seat.id);
                  const isHeld = heldIds.has(seat.id);
                  const serverStatus = seatStatus(seat.id);

                  let displayStatus: "available" | "selected" | "held" | "sold" | "blocked" = "available";
                  if (serverStatus === "blocked") {
                    displayStatus = "blocked";
                  } else if (isSelected || isHeld) {
                    displayStatus = "selected";
                  } else if (serverStatus === "held" || serverStatus === "reserved") {
                    displayStatus = "held";
                  } else if (serverStatus === "sold") {
                    displayStatus = "sold";
                  }

                  return {
                    id: seat.id,
                    label: seat.label,
                    row: seat.row,
                    number: seat.number,
                    showFullLabel: seat.showFullLabel,
                    status: displayStatus,
                  };
                })}
                sectionLabel={activeSection?.name}
                onSelect={(seatId) => {
                  if (!isAutoAssignMode) {
                    toggleSeat(seatId);
                  }
                }}
                ariaLabel={`Seating map for ${activeSection?.name}`}
              />
            )}
          </Card>
        </div>

        {/* Sidebar */}
        <div className="flex flex-col gap-4">
          {/* Selection summary / auto-assign panel */}
          {isAutoAssignMode ? (
            <Card>
              <CardContent className="pt-4">
                <div className="flex flex-col gap-4">
                  <div>
                    <p className="font-semibold text-sm text-ink">Auto-assign seats</p>
                    <p className="text-xs text-mute mt-1">
                      We&apos;ll find the best available block of seats for you.
                    </p>
                  </div>

                  {autoState?.error && (
                    <div
                      role="alert"
                      className="hidden lg:flex items-start gap-2 text-sm text-bad bg-bad-soft border border-bad/20 rounded-md px-3 py-2.5"
                    >
                      <AlertCircle className="w-4 h-4 shrink-0 mt-0.5" />
                      <span>{autoState.error}</span>
                    </div>
                  )}

                  <form action={autoFormAction} ref={keepAutoForm} className="flex flex-col gap-3">
                    <input type="hidden" name="sectionId" value={activeSection?.id ?? ""} />

                    <div className="flex flex-col gap-1.5">
                      <Label htmlFor="auto-quantity" className="text-xs font-medium text-mute uppercase tracking-wider">
                        Number of seats
                      </Label>
                      <Input
                        id="auto-quantity"
                        name="quantity"
                        type="number"
                        min={1}
                        max={plan.maxSeatsPerOrder}
                        value={autoQuantity}
                        onChange={(e) => {
                          const parsed = parseInt(e.target.value, 10) || 1;
                          setAutoQuantity(Math.min(Math.max(parsed, 1), plan.maxSeatsPerOrder));
                        }}
                      />
                      <p className="text-xs text-mute">
                        Up to {plan.maxSeatsPerOrder} per order
                      </p>
                    </div>

                    <div className="h-px bg-line" />
                    <div className="flex justify-between text-sm">
                      <span className="text-mute">Estimated total</span>
                      <span className="font-mono tabular-nums font-semibold text-ink">
                        {autoTotal}
                      </span>
                    </div>
                    {priceNote && <p role="alert" className="hidden lg:block text-xs text-bad">{priceNote}</p>}

                    <Button
                      type="submit"
                      variant="primary"
                      className="w-full gap-2"
                      disabled={autoPending || !activeSection || noPrice}
                    >
                      {autoPending ? (
                        <>
                          <Loader2 className="w-4 h-4 animate-spin" />
                          Reserving…
                        </>
                      ) : (
                        <>
                          <Shuffle className="w-4 h-4" />
                          Find Best Seats
                        </>
                      )}
                    </Button>
                  </form>
                </div>
              </CardContent>
            </Card>
          ) : (
            <Card>
              <CardContent className="pt-4">
                <div className="flex flex-col gap-4">
                  <p className="font-semibold text-sm text-ink">
                    {selectedArray.length === 0
                      ? "No seats selected"
                      : `${selectedArray.length} seat${selectedArray.length > 1 ? "s" : ""} selected`}
                  </p>

                  {selectedArray.length >= plan.maxSeatsPerOrder && (
                    <p className="text-xs text-warn bg-warn-soft border border-warn/20 rounded-md px-3 py-2">
                      Max seats per order reached ({plan.maxSeatsPerOrder}).
                    </p>
                  )}

                  {holdJustExpired && (
                    <div
                      role="alert"
                      className="flex flex-col gap-2 text-sm text-bad bg-bad-soft border border-bad/20 rounded-md px-3 py-2.5"
                    >
                      <span>Your seat hold expired. Choose seats again to continue.</span>
                      <div className="flex gap-2">
                        <Button
                          type="button"
                          variant="outline"
                          size="sm"
                          className="text-xs"
                          onClick={() => {
                            setHoldJustExpired(false);
                            reexecute({ requestPolicy: "network-only" });
                          }}
                        >
                          Refresh seats
                        </Button>
                        <Button
                          type="button"
                          variant="ghost"
                          size="sm"
                          className="text-xs"
                          onClick={() => setHoldJustExpired(false)}
                        >
                          Dismiss
                        </Button>
                      </div>
                    </div>
                  )}

                  {selectedArray.length > 0 && (
                    <ul className="flex flex-col gap-1">
                      {selectedArray.map((id) => (
                        <li key={id} className="flex items-center justify-between text-xs">
                          <span className="font-mono tabular-nums text-mute">{selectionName(id)}</span>
                          <button
                            onClick={() => toggleSeat(id)}
                            className="text-mute hover:text-bad transition-colors"
                            aria-label={`Remove ${selectionName(id)}`}
                          >
                            <X className="w-3.5 h-3.5" />
                          </button>
                        </li>
                      ))}
                    </ul>
                  )}

                  {manualState?.error && (
                    <div
                      role="alert"
                      className="hidden lg:flex items-start gap-2 text-sm text-bad bg-bad-soft border border-bad/20 rounded-md px-3 py-2.5"
                    >
                      <AlertCircle className="w-4 h-4 shrink-0 mt-0.5" />
                      <span>{manualState.error}</span>
                    </div>
                  )}

                  {selectedArray.length > 0 && (
                    <>
                      <div className="h-px bg-line" />
                      <div className="flex justify-between text-sm">
                        <span className="text-mute">Total</span>
                        <span className="font-mono tabular-nums font-semibold text-ink">
                          {seatTotal}
                        </span>
                      </div>
                      {priceNote && <p role="alert" className="hidden lg:block text-xs text-bad">{priceNote}</p>}
                    </>
                  )}

                  <form action={manualFormAction} ref={keepManualForm}>
                    <input
                      type="hidden"
                      name="seatIds"
                      value={JSON.stringify(selectedArray)}
                    />
                    <Button
                      type="submit"
                      variant="primary"
                      className="w-full gap-2"
                      disabled={manualPending || selectedArray.length === 0 || noPrice}
                    >
                      {manualPending ? (
                        <>
                          <Loader2 className="w-4 h-4 animate-spin" />
                          Reserving…
                        </>
                      ) : (
                        <>
                          <CheckCircle className="w-4 h-4" />
                          Reserve {selectedArray.length > 0 ? `${selectedArray.length} Seat${selectedArray.length > 1 ? "s" : ""}` : "Seats"}
                        </>
                      )}
                    </Button>
                  </form>
                </div>
              </CardContent>
            </Card>
          )}

          {/* Plan info */}
          <Card size="sm">
            <CardContent className="pt-3">
              <div className="flex flex-col gap-2">
                <p className="text-xs text-mute uppercase tracking-wider font-medium">Plan details</p>
                <div className="flex flex-col gap-1 text-xs">
                  <div className="flex justify-between">
                    <span className="text-mute">Max per order</span>
                    <span className="font-mono tabular-nums text-ink">{plan.maxSeatsPerOrder}</span>
                  </div>
                  {seatPlan && (() => {
                    const counts = { available: 0, held: 0, sold: 0, blocked: 0 };
                    for (const e of Object.values(seatMap)) {
                      if (e.status === "available") counts.available += 1;
                      else if (e.status === "blocked") counts.blocked += 1;
                      else if (e.status === "held" || e.status === "reserved") counts.held += 1;
                      else if (e.status === "sold") counts.sold += 1;
                    }
                    return (
                      <>
                        <div className="flex justify-between">
                          <span className="text-mute">Available</span>
                          <span className="font-mono tabular-nums text-ok">{counts.available}</span>
                        </div>
                        <div className="flex justify-between">
                          <span className="text-mute">On hold</span>
                          <span className="font-mono tabular-nums text-warn">{counts.held}</span>
                        </div>
                        <div className="flex justify-between">
                          <span className="text-mute">Blocked</span>
                          <span className="font-mono tabular-nums">{counts.blocked}</span>
                        </div>
                        <div className="flex justify-between">
                          <span className="text-mute">Sold</span>
                          <span className="font-mono tabular-nums text-bad">{counts.sold}</span>
                        </div>
                      </>
                    );
                  })()}
                </div>
              </div>
            </CardContent>
          </Card>

          {/* View from seat placeholder */}
          {selectedArray.length === 1 && (
            <Card size="sm">
              <CardContent className="pt-3">
                <div className="flex flex-col gap-2">
                  <p className="text-xs text-mute uppercase tracking-wider font-medium">View from seat</p>
                  <p className="text-xs text-mute">Coming soon</p>
                  <div className="text-sm font-mono tabular-nums text-ink bg-subtle rounded-sm p-2 text-center">
                    {selectionName(selectedArray[0])}
                  </div>
                </div>
              </CardContent>
            </Card>
          )}
        </div>
      </div>

      <MobileActionBar>
        {barError && (
          <p role="alert" className="mx-auto mb-2 max-w-5xl text-sm text-bad">
            {barError}
          </p>
        )}
        <div className="mx-auto flex max-w-5xl items-center gap-3">
          {isAutoAssignMode ? (
            <>
              <div className="min-w-0 flex-1">
                <p className="text-[11px] uppercase tracking-wider text-mute">Auto-assign</p>
                <p className="text-sm text-ink">
                  {autoQuantity} seat{autoQuantity > 1 ? "s" : ""} · {autoTotal}
                </p>
              </div>
              <form action={autoFormAction} ref={keepAutoForm}>
                <input type="hidden" name="sectionId" value={activeSection?.id ?? ""} />
                <input type="hidden" name="quantity" value={String(autoQuantity)} />
                <Button type="submit" size="sm" disabled={autoPending || !activeSection || noPrice}>
                  {autoPending ? "Reserving…" : "Find seats"}
                </Button>
              </form>
            </>
          ) : (
            <>
              <div className="min-w-0 flex-1">
                <p className="text-[11px] uppercase tracking-wider text-mute">Selected</p>
                <p className="text-sm text-ink">
                  {selectedArray.length} seat{selectedArray.length === 1 ? "" : "s"} · {seatTotal}
                </p>
              </div>
              <form action={manualFormAction} ref={keepManualForm}>
                <input type="hidden" name="seatIds" value={JSON.stringify(selectedArray)} />
                <Button type="submit" size="sm" disabled={manualPending || selectedArray.length === 0 || noPrice}>
                  {manualPending ? "Reserving…" : "Reserve"}
                </Button>
              </form>
            </>
          )}
        </div>
      </MobileActionBar>
      <EarlierOrderQuestion {...(isAutoAssignMode ? autoQuestion : manualQuestion)} />
    </div>
  );
}
