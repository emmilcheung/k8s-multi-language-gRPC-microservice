"use client";
import { useEffect } from "react";
import { guardHistory } from "@/lib/history-guard";

type Settled = { committed: Promise<unknown>; finished: Promise<unknown> };
type NavigationWindow = Window & {
  navigation?: {
    currentEntry?: { key: string } | null;
    traverseTo: (key: string) => Settled;
  };
};

// App Router links and same-document history traversal skip beforeunload.
// Intercept before Next's delegated click and popstate handlers unmount us.
export function useDraftNavigation(dirty: boolean) {
  useEffect(() => {
    if (!dirty) return;
    const url = location.href;
    const state = history.state;
    const { navigation } = window as NavigationWindow;
    const home = navigation?.currentEntry?.key;
    let away = false;
    let timer: ReturnType<typeof setTimeout> | undefined;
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
    // Another press of Back can cancel the way back, so repeat it until we are
    // there. Asking again for an entry already on its way changes nothing.
    function comeBack() {
      if (!away || !home || !navigation) return;
      const { committed, finished } = navigation.traverseTo(home);
      committed.catch(() => {});
      finished.catch(() => {});
      timer = setTimeout(comeBack, 250);
    }
    // The browser has already moved when popstate fires. Keeping the edits
    // means the router must hear of neither that move nor the one that undoes it.
    function back(e: PopStateEvent) {
      if (location.href === url) {
        if (away) e.stopImmediatePropagation();
        away = false;
        clearTimeout(timer);
        return;
      }
      // Moving on while we are on the way back needs no second question.
      if (away) return e.stopImmediatePropagation();
      if (discard()) return;
      e.stopImmediatePropagation();
      if (home) {
        away = true;
        comeBack();
      } else history.pushState(state, "", url);
    }
    window.addEventListener("beforeunload", unload);
    window.addEventListener("click", click, true);
    const release = guardHistory(back);
    return () => {
      clearTimeout(timer);
      window.removeEventListener("beforeunload", unload);
      window.removeEventListener("click", click, true);
      release();
    };
  }, [dirty]);
}
