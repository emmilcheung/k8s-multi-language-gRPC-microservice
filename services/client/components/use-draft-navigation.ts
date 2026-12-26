"use client";
import { useEffect } from "react";

// App Router links and same-document history traversal skip beforeunload.
// Intercept before Next's delegated click and popstate handlers unmount us.
export function useDraftNavigation(dirty: boolean) {
  useEffect(() => {
    if (!dirty) return;
    const url = location.href;
    const state = history.state;
    const navigation = (
      window as Window & { navigation?: { currentEntry?: { index: number } } }
    ).navigation;
    const index = navigation?.currentEntry?.index;
    const discard = () => window.confirm("Discard unsaved changes?");
    function unload(e: BeforeUnloadEvent) {
      e.preventDefault();
      e.returnValue = true;
    }
    function click(e: MouseEvent) {
      const link = e.target instanceof Element ? e.target.closest("a") : null;
      if (
        !link ||
        !link.href ||
        link.origin !== location.origin ||
        (link.target && link.target !== "_self") ||
        link.hasAttribute("download") ||
        e.button ||
        e.metaKey ||
        e.ctrlKey ||
        e.shiftKey ||
        e.altKey ||
        e.defaultPrevented
      )
        return;
      if (
        link.pathname === location.pathname &&
        link.search === location.search
      )
        return;
      if (!discard()) {
        e.preventDefault();
        e.stopImmediatePropagation();
      }
    }
    function back(e: PopStateEvent) {
      if (location.href === url || discard()) return;
      e.stopImmediatePropagation();
      const current = navigation?.currentEntry?.index;
      if (index != null && current != null && index !== current)
        history.go(index - current);
      else history.pushState(state, "", url);
    }
    window.addEventListener("beforeunload", unload);
    window.addEventListener("click", click, true);
    window.addEventListener("popstate", back, true);
    return () => {
      window.removeEventListener("beforeunload", unload);
      window.removeEventListener("click", click, true);
      window.removeEventListener("popstate", back, true);
    };
  }, [dirty]);
}
