export function seatDisplayLabel(seat: { label: string; rowLabel: string; columnNumber: number }) {
  return seat.label.trim() ? seat.label : `${seat.rowLabel}·${seat.columnNumber}`;
}

// The venue label travels with the seat ID into the reservation and order.
// Split it only for layouts with separate row and seat fields. An unfamiliar
// label must remain readable rather than acquire a position-based name.
export function seatParts(label: string | undefined): [row: string, seat: string] {
  if (!label) return ["—", "—"];
  const parts = /^R(\d+)S(\d+)$/i.exec(label) ?? /^([A-Za-z]+)-?(\d+)$/.exec(label);
  return parts ? [parts[1], parts[2]] : [label, "—"];
}

export function compareRows(a: string, b: string): number {
  const numericA = /^\d+$/.test(a);
  const numericB = /^\d+$/.test(b);
  if (numericA !== numericB) return numericA ? -1 : 1;
  if (numericA && Number(a) !== Number(b)) return Number(a) - Number(b);
  return a < b ? -1 : a > b ? 1 : 0;
}

export function compareSeatLabels(a: string, b: string): number {
  const [rowA, seatA] = seatParts(a);
  const [rowB, seatB] = seatParts(b);
  return compareRows(rowA, rowB) || compareRows(seatA, seatB);
}

// Venue stock uses GA<number> for standing inventory and R<row>S<column>
// for seated inventory. Never present the internal GA index as a location.
export function standingPlace(label?: string) {
  return /^GA[0-9]+$/.test(label ?? "");
}

export function seatName(label: string, section?: string): string {
  if (standingPlace(label)) return section || "General admission";
  return section ? `${section} · Seat ${label}` : `Seat ${label}`;
}
