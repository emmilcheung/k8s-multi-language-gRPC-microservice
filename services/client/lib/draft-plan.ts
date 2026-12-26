import type { LayoutNode, SeatingPlan, Section } from "./types";

export type Snapshot = { plan: SeatingPlan; sections: Section[] };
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
export function fits(b: Box, others: Box[]) {
  return (
    Object.values(b).every(Number.isFinite) &&
    b.width >= 180 &&
    b.height >= 100 &&
    !others.some(
      (a) =>
        b.x < a.x + a.width &&
        a.x < b.x + b.width &&
        b.y < a.y + a.height &&
        a.y < b.y + b.height,
    )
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
    const { width, height } = node.size ?? { width: 200, height: 140 };
    const box = { x, y, width, height };
    if (fits(box, [...boxes.values()])) boxes.set(node.id, box);
  }
  return sections.map((s) => {
    const box = boxes.get(s.id) ?? place([...boxes.values()]);
    boxes.set(s.id, box);
    return { ...s, price: s.price ?? "", box };
  });
}
