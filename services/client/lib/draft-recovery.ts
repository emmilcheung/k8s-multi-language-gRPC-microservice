import { isDeepStrictEqual as equal } from "node:util";
import {
  nodes,
  restore,
  type Attempt,
  type Mode,
  type Snapshot,
  type Zone,
} from "./draft-plan";
import type { LayoutNode, SeatingPlan, Section } from "./types";

// Nodes that belong to no zone are not ours to remove.
export function layout(
  plan: SeatingPlan,
  zones: Zone[],
  original: Section[],
  before = plan,
) {
  // Untouched live zones must retain their exact node (including absence).
  // Older layouts may have neither a size nor a position on record.
  const baseline =
    plan.status === "draft"
      ? []
      : restore({ plan: before, sections: original });
  const others = plan.layoutJson?.nodes;
  return {
    ...plan.layoutJson,
    nodes: [
      ...zones.flatMap(({ id, box }) => {
        const previous = nodes(plan).filter((n) => n.id === id);
        if (equal(baseline.find((z) => z.id === id)?.box, box)) return previous;
        const { x, y, width, height } = box;
        return [
          {
            data: {},
            ...previous.at(0),
            id,
            position: { x, y },
            size: { width, height },
          },
        ];
      }),
      ...(Array.isArray(others) ? others : []).filter(
        (n) => !zones.some((z) => z.id === n?.id),
      ),
    ],
  };
}
export function reordered(sections: Section[], zones: Zone[]) {
  const known = sections.filter((s) => zones.some((z) => z.id === s.id));
  const added = zones.filter((z) => !known.some((s) => s.id === z.id));
  return !equal(
    zones.map((z) => z.id),
    [...known, ...added].map((s) => s.id),
  );
}
// What a save sends for one zone: everything for a new one, otherwise only what
// differs. The order is given only when the save changes it.
export function changesTo(old: Section | undefined, z: Zone, order?: number) {
  const price = z.price || null;
  const fields = {
    name: z.name.trim(),
    type: z.type,
    rowCount:
      z.type === "ga" ? (old?.type === "ga" ? old.rowCount : 1) : z.rowCount,
    columnCount: z.columnCount,
    price: samePrice(old?.price, price) ? old?.price : price,
    ...(order === undefined ? {} : { displayOrder: order }),
  };
  return Object.fromEntries(
    Object.entries(fields).filter(
      ([k, v]) => !old || old[k as keyof Section] !== v,
    ),
  ) as Partial<Section>;
}
function samePrice(a?: string | null, b?: string | null) {
  return a == null || b == null
    ? a == null && b == null
    : Number(a) === Number(b);
}

// What a save can change on the server. Sections stay in the order the server
// lists those with the same display order: by age, then by ID.
type Stored = {
  published: boolean;
  sections: Section[];
  mode?: Mode;
  nodes: LayoutNode[];
};
const order = (s: Section) => s.displayOrder ?? 0;
const listed = (sections: Section[]) =>
  [...sections].sort((a, b) => order(a) - order(b));
// Server timestamps drop trailing zeros, so compare them without the zone.
const created = (s: Section) => (s.createdAt ?? "").replace(/Z$/, "");
const compare = (a: string, b: string) => (a < b ? -1 : a > b ? 1 : 0);

// Repeats a save on what the server held before it and gives what the server
// holds after each write. Must make the same writes as saveDraft.
function* replay(
  stored: Stored,
  { zones, mode, reorder }: Attempt,
  nodes: LayoutNode[],
): Generator<Stored> {
  const before = listed(stored.sections);
  reorder ??= reordered(before, zones);
  for (const [index, z] of zones.entries()) {
    const { sections } = stored;
    const old = sections.find((s) => s.id === z.id);
    const changes = changesTo(old, z, reorder ? index : undefined);
    if (!Object.keys(changes).length) continue;
    // Without an order the server puts a new zone level with the last one, and
    // a standing zone gets one row when its capacity is set.
    const next = {
      id: z.id,
      displayOrder: Math.max(...(sections.length ? sections.map(order) : [0])),
      ...old,
      ...changes,
      ...(stored.published && old && z.type === "seated"
        ? {
            rowCount: Math.max(old.rowCount, z.rowCount),
            columnCount: Math.max(old.columnCount, z.columnCount),
          }
        : {}),
      ...(z.type === "ga" && changes.columnCount ? { rowCount: 1 } : {}),
      // Sets a zone we moved and moved back apart from one we never wrote.
      updatedAt: undefined,
    } as Section;
    stored = {
      ...stored,
      sections: old
        ? sections.map((s) => (s === old ? next : s))
        : [...sections, next],
    };
    yield stored;
  }
  for (const { id } of before) {
    if (zones.some((z) => z.id === id)) continue;
    stored = {
      ...stored,
      sections: stored.sections.filter((s) => s.id !== id),
    };
    yield stored;
  }
  if (mode !== stored.mode) yield (stored = { ...stored, mode });
  if (nodes !== stored.nodes) yield { ...stored, nodes };
}

// Everything the server can hold after our unconfirmed saves. They were sent one
// after another, and each ran completely, stopped after any of its writes, or
// never arrived. Saves that ran completely are tried first, then combinations
// with one that stopped halfway, then with two, and so on. That finds likely
// results early, so the limit on zones looked at only ends a search that is all
// but hopeless. The saves come from the browser and could be made to run forever.
const LIMIT = 500_000;
function* reachable({ plan, sections, pending = [] }: Snapshot) {
  const base = nodes(plan);
  const layouts = pending.map((a) => {
    const wanted = layout(plan, a.zones, sections).nodes;
    return equal(wanted, base) ? base : wanted;
  });
  const start = {
    published: plan.status !== "draft",
    // Zones copied from a venue template can share one creation time.
    sections: [...sections].sort(
      (a, b) => compare(created(a), created(b)) || compare(a.id, b.id),
    ),
    mode: plan.pricingMode,
    nodes: base,
  };
  yield start;
  // The first save that can follow each state, so none is searched twice.
  const seen = new Map<string, number>();
  let work = 0;
  let states: [Stored, number][] = [[start, 0]];
  while (states.length) {
    const halfway: typeof states = [];
    for (const [stored, from] of states) {
      for (let i = from; i < pending.length; i++) {
        const { write } = pending[i];
        // The same save may have been sent again, so it can follow itself.
        const next = write ? i + 1 : i;
        const writes = replay(stored, pending[i], layouts[i]);
        let step = writes.next();
        while (!step.done) {
          const result = step.value;
          work += result.sections.length + 1;
          if (work > LIMIT) return;
          // Every write before the one in doubt is in the baseline already.
          step = write ? { done: true, value: undefined } : writes.next();
          const key = JSON.stringify([
            result.sections,
            result.mode,
            layouts.indexOf(result.nodes),
          ]);
          const known = seen.get(key) ?? Infinity;
          if (known <= next) continue;
          seen.set(key, next);
          if (known === Infinity) yield result;
          (step.done ? states : halfway).push([result, next]);
        }
      }
    }
    states = halfway;
  }
}

// Decides whether the server's plan is the last confirmed one plus nothing but
// our own unconfirmed saves, and returns the draft with the IDs those saves were
// given. Returns undefined when someone else's change is the only explanation.
export function reconcile(saved: Snapshot, current: Snapshot, draft: Zone[]) {
  // Everything in the layout but the nodes, such as the old canvas's viewport.
  const rest = (p: SeatingPlan) => ({ ...p.layoutJson, nodes: undefined });
  if (
    current.plan.status !== saved.plan.status ||
    current.plan.name !== saved.plan.name ||
    !equal(rest(saved.plan), rest(current.plan))
  )
    return;
  for (const stored of reachable(saved)) {
    const ids = explain(stored, saved, current);
    if (ids) return draft.map((z) => ({ ...z, id: ids.get(z.id) ?? z.id }));
  }
}

// Gives the server's ID for each zone when the server holds exactly this. New
// zones have only their place in the list to go by, so identical ones are told
// apart by order.
function explain(
  stored: Stored,
  saved: Snapshot,
  { plan, sections }: Snapshot,
) {
  if (
    stored.mode !== plan.pricingMode ||
    stored.sections.length !== sections.length
  )
    return;
  const existing = (s: Section) => saved.sections.some((o) => o.id === s.id);
  const added = sections.filter((s) => !existing(s));
  const ids = new Map<string, string>();
  for (const s of listed(stored.sections)) {
    const actual = existing(s)
      ? sections.find((o) => o.id === s.id)
      : added.shift();
    const node = stored.nodes.find((n) => n.id === s.id);
    if (
      !actual ||
      // A zone none of the saves wrote must be untouched, timestamp included.
      !(saved.sections.includes(s) ? equal(s, actual) : same(s, actual)) ||
      !equal(
        nodes(plan).find((n) => n.id === actual.id),
        node && { ...node, id: actual.id },
      )
    )
      return;
    ids.set(s.id, actual.id);
  }
  return ids;
}
function same(a: Section, b: Section) {
  return (
    a.name === b.name &&
    a.type === b.type &&
    a.rowCount === b.rowCount &&
    a.columnCount === b.columnCount &&
    samePrice(a.price, b.price) &&
    order(a) === order(b)
  );
}
