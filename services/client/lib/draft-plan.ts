import type { LayoutNode, SeatingPlan, Section } from "./types";

// A save whose result is unknown. When the whole reply went missing every write
// is uncertain; when only one API reply did, `write` names that write. The writes
// before it are confirmed and can hide that the save was changing the zone order,
// so `reorder` keeps that.
export type Attempt = {
  zones: Zone[];
  mode: Mode;
  write?: string;
  reorder?: boolean;
};
export type Snapshot = {
  plan: SeatingPlan;
  sections: Section[];
  // Every unconfirmed save since plan and sections were last read, oldest first.
  // The server may hold the result of any of them, so none replaces another.
  pending?: Attempt[];
};
export type Box = { x: number; y: number; width: number; height: number };
export type Zone = Pick<
  Section,
  "id" | "name" | "type" | "rowCount" | "columnCount"
> & { price: string; box: Box };
export type Mode = NonNullable<SeatingPlan["pricingMode"]>;
export const capacity = (z: Zone) =>
  z.columnCount * (z.type === "ga" ? 1 : z.rowCount);
export const validPrice = (price: string) =>
  /^\d{1,10}(\.\d{1,2})?$/.test(price);
export function overlaps(a: Box, b: Box) {
  return (
    b.x < a.x + a.width &&
    a.x < b.x + b.width &&
    b.y < a.y + a.height &&
    a.y < b.y + b.height
  );
}
export function fits(b: Box, others: Box[]) {
  return (
    Object.values(b).every(Number.isFinite) &&
    b.width >= 150 &&
    b.height >= 74 &&
    !others.some((a) => overlaps(a, b))
  );
}
export function place(others: Box[], size = { width: 360, height: 162 }): Box {
  for (let y = 16; ; y += size.height + 20) {
    for (const x of [16, 396]) {
      const box = { x, y, ...size };
      if (fits(box, others)) return box;
    }
  }
}
export function nodes(plan: SeatingPlan): LayoutNode[] {
  const list = plan.layoutJson?.nodes;
  return Array.isArray(list) ? list.filter((n) => n?.id) : [];
}
export function restore({ sections, plan }: Snapshot): Zone[] {
  const boxes = new Map<string, Box>();
  // Reserve saved positions first, even when a new zone comes first in the list.
  for (const node of nodes(plan)) {
    if (!sections.some((s) => s.id === node.id) || !node.position) continue;
    const { x, y } = node.position;
    const { width, height } = node.size ?? { width: 150, height: 74 };
    const box = { x, y, width, height };
    // A saved position is authoritative, even when old cards overlap.
    if (Number.isFinite(x) && Number.isFinite(y))
      boxes.set(
        node.id,
        fits(box, []) ? box : { x, y, width: 150, height: 74 },
      );
  }
  return sections.map((s) => {
    const box = boxes.get(s.id) ?? place([...boxes.values()]);
    boxes.set(s.id, box);
    return { ...s, price: s.price ?? "", box };
  });
}
