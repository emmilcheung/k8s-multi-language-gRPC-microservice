import { seatDisplayLabel } from "@/lib/seat-label";

export type ZoneSeat = {
  id: string;
  label: string;
  status: string;
  rowLabel: string;
  columnNumber: number;
};
export type SeatResult = ZoneSeat;

export function skippedMessage(skipped: SeatResult[]) {
  return skipped.length
    ? "Skipped " +
        skipped.map((s) => seatDisplayLabel(s) + " (" + s.status + ")").join(", ") +
        "."
    : "";
}
