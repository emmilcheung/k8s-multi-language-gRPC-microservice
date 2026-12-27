"use client";

import { useEffect, useState } from "react";
import { useRouter } from "next/navigation";
import { Loader2 } from "lucide-react";
import { Button } from "@/components/ui/button";

/**
 * Re-renders the current page on a timer while passes are still being issued,
 * then stops and offers a manual check.
 */
export function AutoRefresh({
  orderId,
  intervalMs = 3000,
  attempts = 20,
}: {
  orderId: string;
  intervalMs?: number;
  attempts?: number;
}) {
  const router = useRouter();
  const [tried, setTried] = useState(0);
  const waiting = tried < attempts;

  useEffect(() => {
    if (!waiting) return;
    const timer = setTimeout(() => {
      router.refresh();
      setTried((count) => count + 1);
    }, intervalMs);
    return () => clearTimeout(timer);
  }, [tried, waiting, intervalMs, router]);

  return (
    <div role="status" className="flex flex-col items-center gap-3 text-sm text-mute">
      {waiting ? (
        <p className="flex items-center gap-2">
          <Loader2 className="size-4 animate-spin" />
          Checking again automatically…
        </p>
      ) : (
        <>
          <p>
            This is taking longer than usual. If it keeps happening, contact support and quote order{" "}
            <span className="font-mono">{orderId}</span>.
          </p>
          <Button type="button" variant="outline" size="sm" onClick={() => setTried(0)}>
            Check again
          </Button>
        </>
      )}
    </div>
  );
}
