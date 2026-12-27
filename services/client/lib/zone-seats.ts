export type SeatResult = { id: string; label: string; status: string };
export type ZoneSeat = SeatResult & { rowLabel: string; columnNumber: number };

export function skippedMessage(skipped: SeatResult[]) {
  return skipped.length
    ? "Skipped " +
        skipped.map((s) => s.label + " (" + s.status + ")").join(", ") +
        "."
    : "";
}
