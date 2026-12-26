import { isDeepStrictEqual as equal } from "node:util";
import { nodes, type Snapshot, type Zone } from "./draft-plan";
import type { SeatingPlan, Section } from "./types";

// Nodes that belong to no zone are not ours to remove.
export function layout(plan: SeatingPlan, zones: Zone[]) {
  const others = plan.layoutJson?.nodes;
  return {
    ...plan.layoutJson,
    nodes: [
      ...zones.map(({ id, box: { x, y, width, height } }) => ({
        data: {},
        ...nodes(plan).find((n) => n.id === id),
        id,
        position: { x, y },
        size: { width, height },
      })),
      ...(Array.isArray(others) ? others : []).filter(
        (n) => !zones.some((z) => z.id === n?.id),
      ),
    ],
  };
}
export function reordered(sections: Section[], zones: Zone[]) {
  const ids = sections
    .filter((s) => zones.some((z) => z.id === s.id))
    .map((s) => s.id);
  return !equal(
    zones.map((z) => z.id),
    [...ids, ...zones.filter((z) => z.id.startsWith("new-")).map((z) => z.id)],
  );
}
export function fieldsFor(z: Zone, old: Section | undefined, order?: number) {
  return {
    name: z.name.trim(),
    type: z.type,
    rowCount:
      z.type === "ga" ? (old?.type === "ga" ? old.rowCount : 1) : z.rowCount,
    columnCount: z.columnCount,
    price: z.price || null,
    ...(order === undefined ? {} : { displayOrder: order }),
  };
}
function samePrice(a?: string | null, b?: string | null) {
  return a == null || b == null ? a == b : Number(a) === Number(b);
}
// The server chooses the row count of a standing zone, and zone order is
// checked on its own because a save writes it only when the order changed.
function matches(s: Section, z: Zone) {
  const { name, type, rowCount, columnCount, price } = fieldsFor(z, s);
  return (
    s.name === name &&
    s.type === type &&
    s.rowCount === rowCount &&
    s.columnCount === columnCount &&
    samePrice(s.price, price)
  );
}

// Decides whether the server's plan is the last confirmed one plus nothing but
// our own unconfirmed saves, and returns the draft with the IDs those saves were
// given. Returns undefined when someone else's change is the only explanation.
//
// Each save writes a zone, the pricing and the layout separately and can stop
// after any of them, so each part may come from a different attempt.
export function reconcile(saved: Snapshot, current: Snapshot, draft: Zone[]) {
  const { plan, sections, pending = [] } = saved;
  const remote = current.sections;
  const attempts = (write: string) =>
    pending.filter((a) => !a.write || a.write === write);
  if (
    current.plan.status !== "draft" ||
    current.plan.name !== plan.name ||
    (current.plan.pricingMode !== plan.pricingMode &&
      !attempts("mode").some((a) => a.mode === current.plan.pricingMode))
  )
    return;
  for (const old of sections) {
    const actual = remote.find((s) => s.id === old.id);
    if (equal(old, actual)) continue;
    const tries = attempts(old.id).map((a) => ({
      zone: a.zones.find((z) => z.id === old.id),
      order: a.zones.findIndex((z) => z.id === old.id),
    }));
    const explained = actual
      ? tries.some((t) => t.zone && matches(actual, t.zone)) &&
        [old.displayOrder, ...tries.map((t) => t.order)].includes(
          actual.displayOrder,
        )
      : tries.some((t) => !t.zone);
    if (!explained) return;
  }
  // Everything in the layout but the nodes, such as the old canvas's viewport.
  const rest = (p: SeatingPlan) => ({ ...p.layoutJson, nodes: undefined });
  if (!equal(rest(plan), rest(current.plan))) return;
  const added = remote.filter((s) => !sections.some((old) => old.id === s.id));
  const layouts = [
    nodes(plan),
    ...attempts("layout").map((a) => layout(plan, a.zones).nodes),
  ];
  // The layout is one write, so one candidate has to explain every position. It
  // also tells apart new zones that are otherwise identical.
  for (const candidate of layouts) {
    const placed = (s: Section, id: string) => {
      const node = candidate.find((n) => n.id === id);
      return equal(
        nodes(current.plan).find((n) => n.id === s.id),
        node && { ...node, id: s.id },
      );
    };
    if (!remote.every((s) => added.includes(s) || placed(s, s.id))) continue;
    const ids = pair(added, (s) => [
      ...new Set(
        pending.flatMap((a) =>
          a.zones
            .filter(
              (z) =>
                z.id.startsWith("new-") &&
                (!a.write || a.write === z.id) &&
                matches(s, z) &&
                placed(s, z.id),
            )
            .map((z) => z.id),
        ),
      ),
    ]);
    if (ids) return draft.map((z) => ({ ...z, id: ids.get(z.id) ?? z.id }));
  }
}

// Gives every created section its own draft zone, moving earlier choices when a
// later section has no other candidate. Undefined when one is left over.
function pair(sections: Section[], options: (s: Section) => string[]) {
  const taken = new Map<string, Section>();
  const claim = (s: Section, tried: Set<string>): boolean =>
    options(s).some((id) => {
      if (tried.has(id)) return false;
      tried.add(id);
      const holder = taken.get(id);
      if (holder && !claim(holder, tried)) return false;
      taken.set(id, s);
      return true;
    });
  if (!sections.every((s) => claim(s, new Set()))) return;
  return new Map([...taken].map(([id, s]) => [id, s.id]));
}
