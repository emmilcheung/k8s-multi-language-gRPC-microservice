"use client";
import { useDraftNavigation } from "./use-draft-navigation";
import { useEffect, useMemo, useRef, useState } from "react";
import { useRouter } from "next/navigation";
import Link from "next/link";
import {
  ArrowLeft,
  ArrowUp,
  ArrowDown,
  Copy,
  Trash2,
  Users,
  Check,
} from "lucide-react";
import { Button } from "@/components/ui/button";
import { Input } from "@/components/ui/input";
import { saveDraft, isPlanActive } from "@/app/actions/draft-plan";
import {
  capacity,
  place,
  restore,
  validPrice,
  type Snapshot,
  type Zone,
  type Mode,
} from "@/lib/draft-plan";
import { ActivatePlanButton } from "./activate-plan-button";
import { ZoneSeats } from "./zone-seats";
import { DraftHall } from "./draft-hall";

const selectStyle =
  "block w-full rounded-lg bg-subtle border border-line h-10 px-2 font-normal text-sm";
export function DraftEditor({
  lifecycle,
  children,
  ...initial
}: Snapshot & { lifecycle?: React.ReactNode; children?: React.ReactNode }) {
  const published =
    initial.plan.status === "active" || initial.plan.status === "inactive";
  const [notice, setNotice] = useState("");
  const [saved, setSaved] = useState(initial);
  const [zones, setZones] = useState(() => restore(initial));
  const [mode, setMode] = useState<Mode>(initial.plan.pricingMode ?? "single");
  const [index, select] = useState(0);
  const [dirty, setDirty] = useState(false);
  const [busy, setBusy] = useState(false);
  const [error, setError] = useState("");
  const [missing, setMissing] = useState<{ id: string; name: string }[]>([]);
  const price = useRef<HTMLInputElement>(null);
  const settled = useMemo(() => restore(saved), [saved]);
  const z = zones[index];
  const existing = saved.sections.find((s) => s.id === z?.id);
  const ga = zones.some((s) => s.type === "ga");
  const automatic = initial.plan.assignmentMode === "auto";
  const pricedStanding = mode === "single" && zones.find((s) => s.type === "ga" && s.price);
  const unpriced = zones.filter((s) => !s.price);
  useDraftNavigation(dirty);
  // Back and Forward show pages from the router's memory, however old. Once a
  // save may have reached the server, forget them all on the way out, so neither
  // this editor nor a page that summarises the plan comes back from before it.
  // Doing it here rather than after each save also covers a lost reply, and
  // cannot replace this screen while it holds edits.
  const router = useRouter();
  const attempted = useRef(false);
  useEffect(
    () => () => {
      if (attempted.current) router.refresh();
    },
    [router],
  );
  const earlier = useRef<HTMLButtonElement>(null);
  const later = useRef<HTMLButtonElement>(null);
  function edit(next: Zone[]) {
    setZones(next);
    setDirty(true);
    setNotice("");
    setError("");
    setMissing((m) =>
      m.filter((item) => next.some((s) => s.id === item.id && !s.price)),
    );
  }
  function update(values: Partial<Zone>, i = index) {
    edit(zones.map((s, j) => (j === i ? { ...s, ...values } : s)));
  }
  function add(source?: Zone) {
    const box = place(
      zones.map((s) => s.box),
      source && { width: source.box.width, height: source.box.height },
    );
    const fresh: Zone = {
      id: "new-" + crypto.randomUUID(),
      name: source ? source.name + " (copy)" : "Zone " + (zones.length + 1),
      type: source?.type ?? "seated",
      rowCount: source?.rowCount ?? 5,
      columnCount: source?.columnCount ?? 8,
      price: source?.price ?? "",
      box,
    };
    edit([...zones, fresh]);
    select(zones.length);
  }
  function reorder(delta: number) {
    const next = [...zones];
    next.splice(index, 1);
    next.splice(index + delta, 0, z);
    edit(next);
    select(index + delta);
    if (index + delta === 0 || index + delta === zones.length - 1) {
      requestAnimationFrame(() =>
        (delta < 0 ? later : earlier).current?.focus(),
      );
    }
  }
  function pricing(value: Mode) {
    if (
      value === "single" &&
      zones.some((s) => s.price) &&
      !window.confirm(
        "Remove all zone prices and use the event price when you save?",
      )
    )
      return;
    setMode(value);
    setMissing([]);
    edit(value === "single" ? zones.map((s) => ({ ...s, price: "" })) : zones);
  }
  async function save(activate: boolean) {
    const invalid = zones.findIndex(
      (s) =>
        !s.name.trim() ||
        (published &&
          mode === "section" &&
          !s.price &&
          !saved.sections.some((old) => old.id === s.id)) ||
        (s.price && !validPrice(s.price)) ||
        ![s.columnCount, ...(s.type === "ga" ? [] : [s.rowCount])].every(
          (n) => Number.isSafeInteger(n) && n > 0,
        ),
    );
    if (invalid !== -1) {
      select(invalid);
      setError(
        "Check zone " +
          (invalid + 1) +
          ". Enter a name, positive whole counts and a price with up to two decimal places, at most $9,999,999,999.99.",
      );
      return;
    }
    attempted.current = true;
    setBusy(true);
    setError("");
    setMissing([]);
    try {
      const result = await saveDraft(saved, zones, mode, activate);
      setNotice(result.notice ?? "");
      setSaved(result.saved);
      setZones(result.zones);
      setDirty(!activate && !!result.error);
      setError(result.error);
      setMissing(result.missing);
      if (!result.error && activate) {
        window.location.reload();
        return;
      }
    } catch {
      if (activate && (await isPlanActive(saved.plan.id).catch(() => false))) {
        window.location.reload();
        return;
      }
      // Retrying the same values again adds nothing to explain.
      const pending = saved.pending ?? [];
      const known = pending.some(
        (a) => !a.write && a.zones === zones && a.mode === mode,
      );
      if (!activate && !known)
        setSaved({ ...saved, pending: [...pending, { zones, mode }] });
      setError(
        activate
          ? "Activation could not be confirmed. Retry to check whether the plan is active."
          : "Save could not be confirmed. Check your connection and retry.",
      );
    }
    setBusy(false);
  }
  return (
    <div className="space-y-4">
      <Link
        href={
          initial.plan.ticketId
            ? "/tickets/" + initial.plan.ticketId
            : "/venues/" + initial.plan.venueId
        }
        className="inline-flex gap-2 items-center text-sm text-mute hover:text-ink"
      >
        <ArrowLeft size={15} />
        {initial.plan.ticketId ? "Back to Ticket" : "Back to Venue"}
      </Link>
      <fieldset disabled={busy} className="min-w-0 space-y-4">
        <div className="flex flex-wrap items-center justify-between gap-3">
          <div className="min-w-0">
            <div className="text-xs font-semibold tracking-widest text-accent mb-1">
              <span>
                {published ? initial.plan.status.toUpperCase() : "DRAFT"}
              </span>{" "}
              SEATING PLAN
            </div>
            <h1 className="font-bold tracking-tight text-2xl sm:text-3xl break-words">
              {initial.plan.name}
            </h1>
          </div>
          <div className="flex items-center gap-3">
            <span
              className="text-xs text-mute inline-flex items-center gap-1"
              role="status"
            >
              {busy ? (
                "Saving…"
              ) : dirty ? (
                "Unsaved changes"
              ) : (
                <>
                  <Check size={15} />
                  Saved
                </>
              )}
            </span>
            <Button
              size="lg"
              variant="outline"
              disabled={!dirty}
              onClick={() => save(false)}
            >
              Save changes
            </Button>
          </div>
        </div>
        <div className="flex flex-wrap items-center gap-x-4 gap-y-2">
          <select
            aria-label="Pricing"
            disabled={published || !!initial.plan.replacesPlanId}
            value={mode}
            onChange={(e) => pricing(e.target.value as Mode)}
            className={selectStyle + " max-w-48"}
          >
            <option value="single">One event price</option>
            <option disabled={ga && !automatic} value="section">
              Price per zone
            </option>
            {initial.plan.pricingMode === "seat" && (
              <option value="seat" disabled={ga}>
                Existing seat prices
              </option>
            )}
          </select>
          <p className="text-sm text-mute">
            {published
              ? "Pricing and zone types are fixed. Zones with sold or reserved seats cannot be renamed or moved."
              : pricedStanding
                ? "Clear the price override on " +
                  pricedStanding.name +
                  " before activating."
                : ga && !automatic
                  ? "Standing zones require one event price."
                  : mode === "single"
                    ? "Zones without a price use the event price."
                    : mode === "seat"
                      ? "Existing seat pricing is preserved."
                      : "Every zone needs a price. Enter 0 for free admission."}
          </p>
        </div>
        <div className="flex flex-wrap items-center gap-3 sm:gap-6 rounded-2xl bg-slate-950 px-4 sm:px-6 py-4 text-white text-sm">
          <strong className="text-lime-200 flex items-center gap-2 text-lg sm:text-xl">
            <Users size={20} />
            {zones
              .reduce((n, s) => n + capacity(s), 0)
              .toLocaleString("en-US")}{" "}
            people
          </strong>
          <span>
            {zones.length} {zones.length === 1 ? "zone" : "zones"}
          </span>
          {published && (
            <span>Max {initial.plan.maxSeatsPerOrder} {ga ? "places" : "seats"} per order</span>
          )}
          {mode === "section" && !!unpriced.length && (
            <span className="text-amber-200">
              {unpriced.length} missing{" "}
              {unpriced.length === 1 ? "price" : "prices"}
            </span>
          )}
          {published ? (
            <fieldset
              disabled={dirty}
              className="sm:ml-auto flex flex-wrap gap-2 text-ink"
            >
              {initial.plan.status === "inactive" && !!zones.length && (
                <ActivatePlanButton
                  planId={initial.plan.id}
                  label="Reactivate Plan"
                />
              )}
              {lifecycle}
            </fieldset>
          ) : (
            <Button
              size="lg"
              className="sm:ml-auto bg-lime-200 text-slate-950 hover:bg-lime-100 disabled:opacity-60"
              disabled={
                !zones.length ||
                dirty ||
                !!pricedStanding ||
                (ga && mode !== "single" && (!automatic || mode === "seat"))
              }
              onClick={() => save(true)}
            >
              Activate Plan
            </Button>
          )}
          {dirty && !published && (
            <span className="text-xs">Save before activating</span>
          )}
        </div>
        {notice && (
          <p
            role="status"
            className="rounded-xl bg-amber-100 text-amber-950 p-3 text-sm break-words"
          >
            {notice}
          </p>
        )}
        {(error || missing.length > 0) && (
          <div
            role="alert"
            className="rounded-xl border border-bad/30 bg-bad/5 p-3 text-sm text-bad"
          >
            {error || "Still missing a price:"}
            {published && dirty && !saved.pending && (
              <Button
                variant="outline"
                className="ml-2"
                onClick={() => {
                  setZones(settled);
                  select(0);
                  setError("");
                  setDirty(false);
                }}
              >
                Discard unsaved changes
              </Button>
            )}
            {missing.map((item) => (
              <button
                key={item.id}
                className="underline ml-3 font-semibold"
                onClick={() => {
                  const i = zones.findIndex((s) => s.id === item.id);
                  if (i < 0) {
                    window.location.reload();
                    return;
                  }
                  select(i);
                  requestAnimationFrame(() => price.current?.focus());
                }}
              >
                {zones.some((s) => s.id === item.id)
                  ? zones.findIndex((s) => s.id === item.id) +
                    1 +
                    " · " +
                    item.name
                  : "Reload to see " + item.name}
              </button>
            ))}
          </div>
        )}
        <div className="grid gap-4 lg:grid-cols-[minmax(0,1fr)_320px] items-start">
          <DraftHall
            busy={busy}
            saved={settled}
            zones={zones}
            mode={mode}
            selected={index}
            select={select}
            add={() => add()}
            move={(i, box) => update({ box }, i)}
          />
          <section className="rounded-2xl border border-line bg-card p-5 space-y-4 min-w-0 text-sm font-medium [&_label]:block [&_label>*]:mt-1.5 [&_input]:h-10">
            <div className="flex items-baseline justify-between">
              <h2 className="text-lg font-semibold">Zone settings</h2>
              {z && <span className="text-accent">{capacity(z)} people</span>}
            </div>
            {!z ? (
              <p className="text-mute">
                Add your first zone to set capacity and pricing.
              </p>
            ) : (
              <>
                <label>
                  Editing
                  <select
                    className={selectStyle + " text-accent"}
                    value={index}
                    onChange={(e) => select(Number(e.target.value))}
                  >
                    {zones.map((s, i) => (
                      <option key={s.id} value={i}>
                        {i + 1} · {s.name}
                      </option>
                    ))}
                  </select>
                </label>
                <label>
                  Zone name
                  <Input
                    value={z.name}
                    onChange={(e) => update({ name: e.target.value })}
                  />
                </label>
                <label>
                  Zone type
                  <select
                    className={selectStyle}
                    disabled={published && !!existing}
                    value={z.type}
                    onChange={(e) =>
                      update({
                        type: e.target.value as Zone["type"],
                        rowCount: z.rowCount || 1,
                      })
                    }
                  >
                    <option value="seated">Seated</option>
                    <option
                      value="ga"
                      disabled={mode === "seat" || (!automatic && (published || mode === "section")) || (!published && mode === "single" && !!z.price)}
                    >
                      Standing · GA
                    </option>
                  </select>
                </label>
                {(mode === "section" || published) && (
                  <label>
                    Zone price ($)
                    <Input
                      disabled={published && !!existing}
                      required={published && mode === "section"}
                      ref={price}
                      inputMode="decimal"
                      aria-invalid={missing.some((m) => m.id === z.id)}
                      placeholder={mode === "section" ? "Needs price" : "Event price"}
                      value={z.price}
                      onChange={(e) => update({ price: e.target.value })}
                    />
                  </label>
                )}
                {!published && mode === "single" && !!z.price && (
                  <Button
                    variant="outline"
                    onClick={() => update({ price: "" })}
                  >
                    Clear {z.price} override
                  </Button>
                )}
                <div className="flex gap-3 [&>label]:flex-1">
                  {z.type === "seated" && (
                    <label>
                      Rows
                      <Input
                        type="number"
                        min={1}
                        value={z.rowCount || ""}
                        onChange={(e) =>
                          update({ rowCount: Number(e.target.value) })
                        }
                      />
                    </label>
                  )}
                  <label>
                    {z.type === "ga" ? "Capacity" : "Seats per row"}
                    <Input
                      type="number"
                      min={1}
                      value={z.columnCount || ""}
                      onChange={(e) =>
                        update({ columnCount: Number(e.target.value) })
                      }
                    />
                  </label>
                </div>
                <p className="text-xs text-mute font-normal">
                  {published
                    ? z.type === "ga"
                      ? "You can reduce capacity only to the number of held, reserved and sold places."
                      : "Reducing counts closes surplus seats and keeps physical dimensions. Only zones without order history or live holds can be deleted."
                    : "Changing type or capacity regenerates seats on save."}
                </p>
                <div className="flex items-center gap-2 border-t border-line pt-4">
                  <span className="mr-auto">Zone order</span>
                  <Button
                    variant="outline"
                    ref={earlier}
                    aria-label="Move earlier"
                    disabled={!index}
                    onClick={() => reorder(-1)}
                  >
                    <ArrowUp />
                  </Button>
                  <Button
                    variant="outline"
                    ref={later}
                    aria-label="Move later"
                    disabled={index === zones.length - 1}
                    onClick={() => reorder(1)}
                  >
                    <ArrowDown />
                  </Button>
                </div>
                <div className="flex gap-2">
                  <Button
                    variant="outline"
                    disabled={published && z.type === "ga" && !automatic}
                    onClick={() => add(z)}
                  >
                    <Copy />
                    Duplicate
                  </Button>
                  <Button
                    variant="destructive"
                    onClick={() => {
                      if (
                        confirm(
                          "Delete " + z.name + " and its seats when you save?",
                        )
                      ) {
                        edit(zones.filter((s) => s !== z));
                        select(Math.max(0, index - 1));
                      }
                    }}
                  >
                    <Trash2 />
                    Delete
                  </Button>
                </div>
              </>
            )}
          </section>
        </div>
        {z?.type === "seated" &&
          (dirty || !existing ? (
            <p className="text-sm text-mute">
              Save changes to manage seat availability.
            </p>
          ) : (
            <ZoneSeats
              key={z.id}
              planId={initial.plan.id}
              sectionId={z.id}
              name={z.name}
              setBusy={setBusy}
            />
          ))}
        {children}
      </fieldset>
    </div>
  );
}
