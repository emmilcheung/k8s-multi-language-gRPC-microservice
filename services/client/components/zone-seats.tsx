"use client";
import { useRef, useState } from "react";
import { Button } from "@/components/ui/button";
import { getZoneSeats, changeZoneSeats } from "@/app/actions/zone-seats";
import { skippedMessage, type ZoneSeat } from "@/lib/zone-seats";

type Props = {
  planId: string;
  sectionId: string;
  name: string;
  setBusy?: (busy: boolean) => void;
};
const canChange = (seat: ZoneSeat) =>
  seat.status === "AVAILABLE" || seat.status === "BLOCKED";

export function ZoneSeats({ planId, sectionId, name, setBusy }: Props) {
  const [loading, setLoading] = useState(false);
  const [seats, setSeats] = useState<ZoneSeat[]>();
  const [message, setMessage] = useState("");
  const [error, setError] = useState("");
  const [range, setRange] = useState(false);
  const [anchor, setAnchor] = useState<ZoneSeat>();
  const [selection, setSelection] = useState<ZoneSeat[]>([]);
  const drag = useRef<ZoneSeat | null>(null);
  const moved = useRef(false);
  const selected = new Set(selection);
  const rows = new Map<string, ZoneSeat[]>();
  for (const seat of seats ?? []) {
    if (!rows.has(seat.rowLabel)) rows.set(seat.rowLabel, []);
    rows.get(seat.rowLabel)!.push(seat);
  }
  function rectangle(start: ZoneSeat, end: ZoneSeat) {
    const labels = [...rows.keys()];
    const a = labels.indexOf(start.rowLabel),
      b = labels.indexOf(end.rowLabel);
    const x = start.columnNumber,
      y = end.columnNumber;
    setSelection(
      labels
        .slice(Math.min(a, b), Math.max(a, b) + 1)
        .flatMap((label) => rows.get(label)!)
        .filter(
          (s) =>
            s.columnNumber >= Math.min(x, y) &&
            s.columnNumber <= Math.max(x, y),
        ),
    );
  }
  function reset() {
    setRange(false);
    setAnchor(undefined);
    setSelection([]);
  }
  async function refresh(closed?: boolean, group?: ZoneSeat[]) {
    setLoading(true);
    setBusy?.(true);
    setError("");
    setMessage("");
    reset();
    try {
      if (closed !== undefined) {
        const result = await changeZoneSeats(
          planId,
          sectionId,
          group
            ? { closed, seatIds: group.map((s) => s.id) }
            : { closed, all: true },
        );
        if ("error" in result) setError(result.error);
        else
          setMessage(
            `${result.changed} ${result.changed === 1 ? "seat" : "seats"} ${closed ? "closed" : "reopened"}. ${skippedMessage(result.skipped ?? [])}`,
          );
      }
      const result = await getZoneSeats(planId, sectionId);
      setSeats(result.seats);
      if (result.error) setError(result.error);
    } catch {
      setSeats(undefined);
      setError(
        "Could not confirm availability. Refresh seats before retrying.",
      );
    } finally {
      setLoading(false);
      setBusy?.(false);
    }
  }
  const blocked = seats?.filter((s) => s.status === "BLOCKED").length ?? 0;
  const available = seats?.filter((s) => s.status === "AVAILABLE").length ?? 0;
  return (
    <fieldset
      disabled={loading}
      aria-busy={loading}
      className="rounded-2xl border border-line bg-card p-5 space-y-4 min-w-0 text-sm"
    >
      <div className="flex flex-wrap items-center gap-3">
        <h2 className="text-lg font-semibold mr-auto break-all">
          {name} · Seat availability
        </h2>
        <Button variant="outline" onClick={() => refresh()}>
          {seats || error ? "Refresh seats" : "Manage seats"}
        </Button>
      </div>
      {message && (
        <p role="status" className="text-accent break-words">
          {message}
        </p>
      )}
      {error && (
        <p role="alert" className="text-bad">
          {error}
        </p>
      )}
      {seats && (
        <>
          <div className="flex gap-2 flex-wrap items-center">
            <strong className="mr-auto">
              {available} available · {blocked} blocked ·{" "}
              {seats.length - available - blocked} sold or held
            </strong>
            <Button variant="outline" onClick={() => refresh(true)}>
              Close zone
            </Button>
            <Button variant="outline" onClick={() => refresh(false)}>
              Reopen zone
            </Button>
          </div>
          <p className="text-mute">
            Changes save immediately. Click a seat or row to close or reopen it.
            Drag across seats or choose two corners with Select range. Sold and
            held seats stay protected.
          </p>
          <div className="flex flex-wrap items-center gap-2">
            <Button
              variant="outline"
              aria-pressed={range}
              onClick={() => {
                reset();
                setRange(!range);
              }}
            >
              {range ? "Cancel selection" : "Select range"}
            </Button>
            <Button
              disabled={!selection.length}
              onClick={() => refresh(true, selection)}
            >
              Close selected
            </Button>
            <Button
              variant="outline"
              disabled={!selection.length}
              onClick={() => refresh(false, selection)}
            >
              Reopen selected
            </Button>
            <span role="status">
              {anchor
                ? "Choose the opposite corner"
                : selection.length
                  ? selection.length + " selected"
                  : ""}
            </span>
          </div>
          <div
            className="overflow-x-auto space-y-1.5 pb-2 select-none"
            onPointerLeave={() => {
              drag.current = null;
            }}
            onPointerCancel={() => {
              drag.current = null;
            }}
          >
            {[...rows].map(([label, row]) => (
              <div key={label} className="flex gap-1.5 min-w-max">
                <button
                  className="min-w-12 font-semibold text-accent hover:underline"
                  aria-label={"Toggle row " + label}
                  onClick={() =>
                    refresh(
                      row.some((s) => s.status === "AVAILABLE"),
                      row,
                    )
                  }
                >
                  {label}
                </button>
                {row.map((s) => (
                  <button
                    key={s.id}
                    disabled={!canChange(s)}
                    title={s.label + " · " + s.status}
                    aria-label={s.label + " · " + s.status}
                    className={
                      "min-w-10 h-10 px-2 rounded-lg text-xs font-semibold disabled:cursor-not-allowed " +
                      (s.status === "AVAILABLE"
                        ? "bg-lime-100 text-green-950 hover:bg-lime-200"
                        : s.status === "BLOCKED"
                          ? "bg-slate-200 text-slate-700 hover:bg-slate-300"
                          : s.status === "SOLD"
                            ? "bg-slate-900 text-white"
                            : "bg-amber-100 text-amber-900") +
                      (selected.has(s) || anchor === s
                        ? " ring-inset ring-2 ring-accent"
                        : "")
                    }
                    onPointerDown={(e) => {
                      moved.current = false;
                      drag.current = e.pointerType === "mouse" ? s : null;
                    }}
                    onPointerEnter={(e) => {
                      if (
                        e.buttons === 1 &&
                        drag.current &&
                        drag.current !== s
                      ) {
                        moved.current = true;
                        setRange(true);
                        setAnchor(undefined);
                        rectangle(drag.current, s);
                      }
                    }}
                    onPointerUp={() => {
                      drag.current = null;
                    }}
                    onClick={(e) => {
                      if (e.detail && moved.current) return;
                      if (!range)
                        return void refresh(s.status === "AVAILABLE", [s]);
                      if (anchor) {
                        rectangle(anchor, s);
                        setAnchor(undefined);
                      } else {
                        setAnchor(s);
                        setSelection([]);
                      }
                    }}
                  >
                    {s.status === "BLOCKED"
                      ? "×"
                      : s.status === "SOLD"
                        ? "Sold"
                        : canChange(s)
                          ? s.columnNumber
                          : "Held"}
                  </button>
                ))}
              </div>
            ))}
          </div>
        </>
      )}
    </fieldset>
  );
}
