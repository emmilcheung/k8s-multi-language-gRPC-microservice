import { isDeepStrictEqual as equal } from "node:util";
import { nodes, type Snapshot, type Zone } from "./draft-plan";
import type { SeatingPlan, Section } from "./types";

export function layout(plan: SeatingPlan, zones: Zone[]) {
  return {
    ...plan.layoutJson,
    nodes: zones.map(({ id, box: { x, y, width, height } }) => ({
      data: {},
      ...nodes(plan).find((n) => n.id === id),
      id,
      position: { x, y },
      size: { width, height },
    })),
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
function matches(s: Section, fields: ReturnType<typeof fieldsFor>) {
  return Object.entries(fields).every(([key, value]) =>
    key === "price"
      ? samePrice(s.price, fields.price)
      : s[key as keyof Section] === value,
  );
}

// Reconcile only an uncertain attempt, never a fresh edit. Match the complete
// section (including fields we didn't change) before adopting a server ID.
export function reconcile(saved: Snapshot, current: Snapshot, draft: Zone[]) {
  const { plan, sections, pending } = saved;
  const uncertain = (key: string) =>
    pending && (!pending.write || pending.write === key);
  const remote = current.sections;
  const attempted = pending?.zones ?? [];
  const order = reordered(sections, attempted);
  const ids = new Map<string, string>();
  const added = remote.filter((s) => !sections.some((old) => old.id === s.id));
  const deleted = sections.filter((s) => !remote.some((r) => r.id === s.id));
  if (
    current.plan.status !== "draft" ||
    current.plan.name !== plan.name ||
    (current.plan.pricingMode !== plan.pricingMode &&
      (!uncertain("mode") || current.plan.pricingMode !== pending?.mode))
  )
    return;
  if (
    deleted.some(
      (s) => !uncertain(s.id) || attempted.some((z) => z.id === s.id),
    )
  )
    return;
  for (const old of sections) {
    const actual = remote.find((s) => s.id === old.id);
    if (!actual || equal(old, actual)) continue;
    const i = attempted.findIndex((z) => z.id === old.id);
    if (i < 0 || !uncertain(old.id)) return;
    const fields = fieldsFor(attempted[i], old, order ? i : old.displayOrder);
    if (matches(old, fields) || !matches(actual, fields)) return;
  }
  for (const [i, z] of attempted.entries()) {
    if (!z.id.startsWith("new-")) continue;
    if (!added.length) break;
    if (!uncertain(z.id)) return;
    const fields = fieldsFor(z, undefined, order ? i : undefined);
    const match = added.findIndex((s) => matches(s, fields));
    if (match < 0) return;
    ids.set(z.id, added.splice(match, 1)[0].id);
  }
  if (added.length) return;
  const remap = (z: Zone) => ({ ...z, id: ids.get(z.id) ?? z.id });
  const afterDelete =
    deleted.length && Array.isArray(plan.layoutJson?.nodes)
      ? {
          ...plan.layoutJson,
          nodes: nodes(plan).filter((n) => !deleted.some((s) => s.id === n.id)),
        }
      : plan.layoutJson;
  if (
    !equal(current.plan.layoutJson, afterDelete) &&
    (!uncertain("layout") ||
      !equal(current.plan.layoutJson, layout(plan, attempted.map(remap))))
  )
    return;
  return draft.map(remap);
}
