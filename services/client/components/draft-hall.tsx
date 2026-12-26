"use client";
import { useRef, useState } from "react";
import { Plus } from "lucide-react";
import { Button } from "@/components/ui/button";
import {
  capacity,
  fits,
  overlaps,
  validPrice,
  type Box,
  type Zone,
  type Mode,
} from "@/lib/draft-plan";

const colors = [
  "bg-indigo-100",
  "bg-teal-100",
  "bg-orange-100",
  "bg-purple-100",
  "bg-sky-100",
  "bg-rose-100",
];
function priceLabel(z: Zone, mode: Mode) {
  if (!z.price)
    return mode === "single"
      ? "Event price"
      : mode === "seat"
        ? "Seat pricing"
        : "Needs price";
  return !validPrice(z.price)
    ? "Check price"
    : Number(z.price) === 0
      ? "Free"
      : "$" + Number(z.price).toFixed(2);
}
// The hall as drawn: its edges in plan units, and the least it may be shrunk.
type Frame = {
  left: number;
  top: number;
  right: number;
  bottom: number;
  scale: number;
};
// A plan saved earlier may already reach past the usual hall, so it is drawn
// around whatever is there.
function frameAround(boxes: Box[]): Frame {
  return {
    left: Math.min(0, ...boxes.map((b) => b.x)),
    top: Math.min(0, ...boxes.map((b) => b.y)),
    right: Math.max(772, ...boxes.map((b) => b.x + b.width)),
    bottom: Math.max(460, ...boxes.map((b) => b.y + b.height)),
    // Scroll inside the hall instead of shrinking cards below three lines.
    scale: Math.max(
      0.42,
      ...boxes.map((b) => Math.max(136 / b.width, 68 / b.height)),
    ),
  };
}
const clamp = (n: number, min: number, max: number) =>
  Math.max(min, Math.min(n, max));
export function DraftHall({
  busy,
  saved,
  zones,
  selected,
  mode,
  select,
  add,
  move,
}: {
  busy: boolean;
  saved: Zone[];
  zones: Zone[];
  selected: number;
  mode: Mode;
  select: (i: number) => void;
  add: () => void;
  move: (index: number, box: Box) => void;
}) {
  const [notice, setNotice] = useState("");
  const drag = useRef<{
    x: number;
    y: number;
    box: Box;
    resize: boolean;
    pointer: number;
    started: boolean;
  } | null>(null);
  // Moving a zone must not change the hall it moves in: that would rescale every
  // zone and pull this one away from the pointer. The edges therefore include
  // the saved plan, and nothing about the hall changes while the pointer is down.
  const [held, hold] = useState<{ id: string; frame: Frame } | null>(null);
  const frame =
    held && zones.some((zone) => zone.id === held.id)
      ? held.frame
      : frameAround([...saved, ...zones].map((zone) => zone.box));
  const { left, top, right, bottom, scale } = frame;
  const width = right - left;
  const height = bottom - top;
  function change(i: number, b: Box, dx: number, dy: number, resize: boolean) {
    if (busy) return;
    // Stop at the edge, even when a fast drag jumps past it. A zone saved
    // outside the hall may come in from there but not go further out.
    const next = resize
      ? {
          ...b,
          width: clamp(b.width + dx, 150, right - b.x),
          height: clamp(b.height + dy, 74, bottom - b.y),
        }
      : {
          ...b,
          x: clamp(b.x + dx, Math.min(0, b.x), right - b.width),
          y: clamp(b.y + dy, Math.min(0, b.y), bottom - b.height),
        };
    const small =
      resize && (b.width + dx < next.width || b.height + dy < next.height);
    const outside = resize
      ? b.width + dx > next.width || b.height + dy > next.height
      : next.x !== b.x + dx || next.y !== b.y + dy;
    // Legacy overlaps may take several steps to escape in either direction.
    // Compare with the last accepted box, not the pointer's drag origin, so
    // each cleared neighbour immediately becomes a boundary again.
    const current = zones[i].box;
    const growing = next.width > current.width || next.height > current.height;
    const obstacles = zones
      .filter((z, j) => j !== i && (growing || !overlaps(current, z.box)))
      .map((z) => z.box);
    if (!fits(next, obstacles))
      return setNotice("Zones cannot overlap. Move into an open space.");
    setNotice(
      small
        ? "This zone is at its minimum size."
        : outside
          ? "Keep the zone inside the hall."
          : "",
    );
    const same = (["x", "y", "width", "height"] as const).every(
      (side) => next[side] === current[side],
    );
    if (!same) move(i, next);
  }
  // Where the pointer is in the hall, so that scrolling it, or text wrapping
  // above it, does not separate the zone from the pointer.
  function position(e: React.PointerEvent<HTMLElement>) {
    const hall = e.currentTarget.parentElement!;
    const { left: x, top: y } = hall.getBoundingClientRect();
    const units = width / hall.clientWidth;
    return { x: (e.clientX - x) * units, y: (e.clientY - y) * units, units };
  }
  return (
    <section className="min-w-0 rounded-2xl border border-line bg-card p-3 sm:p-5">
      <div className="flex items-center justify-between mb-4">
        <h2 className="font-semibold text-lg">Hall plan</h2>
        <Button onClick={add}>
          <Plus />
          Add zone
        </Button>
      </div>
      <div className="mx-auto w-2/3 rounded-b-3xl bg-slate-900 text-white text-center text-[10px] font-semibold tracking-[.32em] py-1.5 mb-4">
        STAGE
      </div>
      <div
        className="overflow-auto max-h-[65vh] rounded-xl border border-line bg-subtle/40"
        style={{
          backgroundImage: "radial-gradient(var(--line) 1px, transparent 1px)",
          backgroundSize: "14px 14px",
        }}
      >
        <div
          className="relative"
          style={{ aspectRatio: width + "/" + height, minWidth: width * scale }}
        >
          {!zones.length && (
            <div className="absolute inset-0 flex items-center justify-center text-sm text-mute">
              Add a zone to start your hall plan.
            </div>
          )}
          {zones.map((z, i) => {
            const b = z.box;
            return (
              <button
                key={z.id}
                aria-pressed={i === selected}
                aria-label={"Arrange " + z.name}
                aria-describedby={"zone-info-" + z.id}
                title={z.name + " · " + priceLabel(z, mode)}
                className={`absolute touch-none select-none cursor-move overflow-hidden rounded-lg border-2 p-1.5 text-left text-slate-900 text-[11px] leading-4 sm:text-[13px] sm:leading-[17px] ${colors[i % colors.length]} ${selected === i ? "border-accent ring-2 ring-accent ring-offset-2" : "border-transparent hover:border-accent/40"}`}
                style={{
                  zIndex: i === selected ? 1 : 0,
                  left: ((b.x - left) / width) * 100 + "%",
                  top: ((b.y - top) / height) * 100 + "%",
                  width: (b.width / width) * 100 + "%",
                  height: (b.height / height) * 100 + "%",
                }}
                onClick={() => select(i)}
                onPointerDown={(e) => {
                  if (busy || !e.isPrimary) return;
                  setNotice("");
                  select(i);
                  e.currentTarget.setPointerCapture(e.pointerId);
                  hold({ id: z.id, frame });
                  const { x, y } = position(e);
                  drag.current = {
                    pointer: e.pointerId,
                    started: false,
                    x,
                    y,
                    box: b,
                    resize:
                      e.target instanceof HTMLElement &&
                      e.target.hasAttribute("data-resize"),
                  };
                }}
                onLostPointerCapture={() => {
                  drag.current = null;
                  hold(null);
                }}
                onPointerMove={(e) => {
                  const d = drag.current;
                  if (busy) {
                    drag.current = null;
                    return;
                  }
                  if (!d || e.pointerId !== d.pointer) return;
                  const { x, y, units } = position(e);
                  const dx = x - d.x;
                  const dy = y - d.y;
                  if (!d.started && Math.hypot(dx, dy) < 5 * units) return;
                  d.started = true;
                  change(i, d.box, Math.round(dx), Math.round(dy), d.resize);
                }}
                onKeyDown={(e) => {
                  if (busy) return;
                  const dx =
                    e.key === "ArrowLeft" ? -8 : e.key === "ArrowRight" ? 8 : 0;
                  const dy =
                    e.key === "ArrowUp" ? -8 : e.key === "ArrowDown" ? 8 : 0;
                  if (dx || dy) {
                    e.preventDefault();
                    select(i);
                    change(i, b, dx, dy, e.shiftKey);
                    const zone = e.currentTarget;
                    requestAnimationFrame(() =>
                      zone.scrollIntoView({
                        block: "nearest",
                        inline: "nearest",
                      }),
                    );
                  }
                }}
              >
                <strong className="block truncate">
                  {i + 1} · {z.name || "Untitled"}
                </strong>
                <span id={"zone-info-" + z.id}>
                  <span className="block truncate">
                    {capacity(z).toLocaleString("en-US")}{" "}
                    {z.type === "ga" ? "standing" : "seats"}
                  </span>
                  <span
                    className={
                      mode === "section" && !z.price
                        ? "font-semibold text-red-800"
                        : ""
                    }
                  >
                    {priceLabel(z, mode)}
                  </span>
                </span>
                <span
                  data-resize=""
                  aria-hidden
                  className="absolute bottom-0 right-0 size-8 cursor-nwse-resize after:absolute after:bottom-1 after:right-1 after:border-[6px] after:border-transparent after:border-b-accent after:border-r-accent"
                />
              </button>
            );
          })}
        </div>
      </div>
      <p aria-live="polite" className="text-sm text-bad">
        {notice}
      </p>
      <p className="mt-3 text-xs leading-5 text-mute">
        Drag a zone to move it or its corner to resize. Use arrow keys to move
        and Shift + arrows to resize. Size on the plan doesn’t change capacity.
      </p>
    </section>
  );
}
