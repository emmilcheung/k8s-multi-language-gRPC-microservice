// A popstate listener that runs before the App Router's.
//
// Chrome runs listeners on window in the order they were added, even when a
// later one asks to capture. One that a component adds therefore runs after the
// router's and only sees a page that is already being replaced.
// instrumentation-client.ts adds this one before the router exists; components
// switch it on and off.
type Guard = (e: PopStateEvent) => void;
let guard: Guard | undefined;

export function installHistoryGuard() {
  window.addEventListener("popstate", (e) => guard?.(e), true);
}

export function guardHistory(next: Guard) {
  guard = next;
  return () => {
    if (guard === next) guard = undefined;
  };
}
