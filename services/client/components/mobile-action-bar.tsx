"use client";

import { useEffect, useRef, type ReactNode } from "react";

/**
 * Bottom action bar for screens below `lg`. It sits above the mobile tab bar
 * (and the home indicator), and publishes its height so the page can reserve
 * the same space and nothing ends up underneath it.
 */
export function MobileActionBar({ children }: { children: ReactNode }) {
  const ref = useRef<HTMLDivElement>(null);

  useEffect(() => {
    const bar = ref.current;
    if (!bar || typeof ResizeObserver === "undefined") return;
    const root = document.documentElement;
    const publish = () => root.style.setProperty("--action-bar-h", `${bar.offsetHeight}px`);
    const observer = new ResizeObserver(publish);
    observer.observe(bar);
    publish();
    return () => {
      observer.disconnect();
      root.style.removeProperty("--action-bar-h");
    };
  }, []);

  return (
    <div
      ref={ref}
      data-testid="mobile-action-bar"
      className="fixed inset-x-0 bottom-(--tabbar-h) z-40 border-t border-line bg-card/95 pt-3 pr-[max(1rem,env(safe-area-inset-right))] pb-3 pl-[max(1rem,env(safe-area-inset-left))] backdrop-blur md:pb-[calc(0.75rem+env(safe-area-inset-bottom))] lg:hidden"
    >
      {children}
    </div>
  );
}
