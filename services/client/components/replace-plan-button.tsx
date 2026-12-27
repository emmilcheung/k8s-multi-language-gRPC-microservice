import { Button } from "@/components/ui/button";

export function ReplacePlanButton() {
  return (
    <div className="flex flex-col gap-1 max-w-xs">
      <Button variant="outline" disabled aria-describedby="replacement-reason">
        Create Replacement Plan
      </Button>
      <p id="replacement-reason" className="text-xs text-slate-200">
        Edit the current plan to keep existing holds and orders linked during the pause.
      </p>
    </div>
  );
}
