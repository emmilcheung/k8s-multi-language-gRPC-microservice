"use client";

import Link from "next/link";
import { usePathname } from "next/navigation";
import { useEffect, useState } from "react";
import { buttonVariants } from "@/components/ui/button-variants";
import { Button } from "@/components/ui/button";
import { signout } from "@/app/actions/auth";
import { getNavAccess } from "@/app/actions/accounts";
import { LOGGED_IN_HINT_COOKIE } from "@/lib/session-cookies";
import { cn } from "@/lib/utils";
import {
  Tag,
  Building2,
  LayoutDashboard,
  LogOut,
  LogIn,
  UserPlus,
  Settings,
  Home,
  Briefcase,
  ShieldCheck,
} from "lucide-react";

export function NavBar() {
  const [mounted, setMounted] = useState(false);
  const [isLoggedIn, setIsLoggedIn] = useState(false);
  const [access, setAccess] = useState({ organizer: false, admin: false });
  const pathname = usePathname();

  // Resolve session state client-side from the non-httpOnly hint cookie so the
  // root layout can stay free of cookies() (which would force every route
  // dynamic and bake per-user nav into cacheable HTML). Reading document.cookie
  // is synchronous — no server round-trip, no flash. Re-read on every navigation
  // (pathname dep): the root layout persists across client-side navigation, so a
  // one-time effect would miss login/logout state changes after signin/signout.
  useEffect(() => {
    const loggedIn = document.cookie
      .split("; ")
      .some((c) => c.startsWith(`${LOGGED_IN_HINT_COOKIE}=`));
    // eslint-disable-next-line react-hooks/set-state-in-effect
    setIsLoggedIn(loggedIn);
    setMounted(true);
    if (!loggedIn) {
      setAccess({ organizer: false, admin: false });
      return;
    }
    // Presentation only: organizer links show to members and the admin link to
    // platform admins; the services enforce every permission themselves.
    let cancelled = false;
    getNavAccess()
      .then((next) => {
        if (!cancelled) setAccess(next);
      })
      .catch(() => undefined);
    return () => {
      cancelled = true;
    };
  }, [pathname]);

  return (
    <header className="sticky top-0 z-50 bg-bg border-b border-line">
      <div className="container mx-auto px-4 max-w-6xl h-14 flex items-center justify-between gap-4">
        {/* Brand */}
        <Link href="/" className="flex items-center gap-2.5 group shrink-0">
          <span className="flex items-center justify-center size-7 rounded bg-accent">
            <span className="text-accent-ink font-sans font-extrabold text-xs tracking-widest leading-none">
              M
            </span>
          </span>
          <span className="font-sans font-extrabold text-sm tracking-[0.12em] uppercase text-ink">
            Marquee
          </span>
        </Link>

        {/* Desktop nav */}
        <nav
          className={cn(
            "hidden md:flex items-center gap-0.5 transition-opacity",
            mounted ? "opacity-100" : "opacity-0"
          )}
        >
          {isLoggedIn ? (
            <>
              {access.organizer ? (
                <>
                  <Link
                    href="/organizer"
                    className={cn(
                      buttonVariants({ variant: "ghost", size: "sm" }),
                      "gap-1.5 text-mute hover:text-ink text-xs font-medium"
                    )}
                  >
                    <Briefcase className="size-3.5" />
                    Organizer console
                  </Link>
                  <Link
                    href="/tickets/new"
                    className={cn(
                      buttonVariants({ variant: "ghost", size: "sm" }),
                      "gap-1.5 text-mute hover:text-ink text-xs font-medium"
                    )}
                  >
                    <Tag className="size-3.5" />
                    Sell
                  </Link>
                  <Link
                    href="/venues"
                    className={cn(
                      buttonVariants({ variant: "ghost", size: "sm" }),
                      "gap-1.5 text-mute hover:text-ink text-xs font-medium"
                    )}
                  >
                    <Building2 className="size-3.5" />
                    Venues
                  </Link>
                </>
              ) : (
                <Link
                  href="/organizer/new-account"
                  className={cn(
                    buttonVariants({ variant: "ghost", size: "sm" }),
                    "gap-1.5 text-mute hover:text-ink text-xs font-medium"
                  )}
                >
                  <Briefcase className="size-3.5" />
                  Become an organizer
                </Link>
              )}
              {access.admin && (
                <Link
                  href="/admin"
                  className={cn(
                    buttonVariants({ variant: "ghost", size: "sm" }),
                    "gap-1.5 text-mute hover:text-ink text-xs font-medium"
                  )}
                >
                  <ShieldCheck className="size-3.5" />
                  Admin
                </Link>
              )}
              <Link
                href="/orders"
                className={cn(
                  buttonVariants({ variant: "ghost", size: "sm" }),
                  "gap-1.5 text-mute hover:text-ink text-xs font-medium"
                )}
              >
                <LayoutDashboard className="size-3.5" />
                Orders
              </Link>
              <Link
                href="/settings"
                className={cn(
                  buttonVariants({ variant: "ghost", size: "sm" }),
                  "gap-1.5 text-mute hover:text-ink text-xs font-medium"
                )}
              >
                <Settings className="size-3.5" />
                Settings
              </Link>
              <form action={signout} className="ml-1">
                <Button
                  type="submit"
                  variant="ghost"
                  size="sm"
                  className="gap-1.5 text-mute hover:text-ink text-xs font-medium"
                >
                  <LogOut className="size-3.5" />
                  Sign Out
                </Button>
              </form>
            </>
          ) : (
            <>
              <Link
                href="/auth/signin"
                className={cn(
                  buttonVariants({ variant: "ghost", size: "sm" }),
                  "gap-1.5 text-mute hover:text-ink text-xs font-medium"
                )}
              >
                <LogIn className="size-3.5" />
                Sign In
              </Link>
              <Link
                href="/auth/signup"
                className={cn(
                  buttonVariants({ size: "sm" }),
                  "gap-1.5 bg-accent hover:bg-accent/90 text-accent-ink text-xs font-semibold ml-1"
                )}
              >
                <UserPlus className="size-3.5" />
                Sign Up
              </Link>
            </>
          )}
        </nav>
      </div>

      {/* Mobile bottom tab bar */}
      <nav className="fixed inset-x-0 bottom-0 z-50 border-t border-line bg-bg/95 pb-[env(safe-area-inset-bottom)] backdrop-blur md:hidden">
        <div className="mx-auto flex h-14 max-w-6xl items-center justify-around px-2">
          {isLoggedIn ? (
            <>
              <Link href="/" className="inline-flex flex-col items-center gap-0.5 text-[11px] text-mute">
                <Home className="size-4" />
                Browse
              </Link>
              {access.organizer ? (
                <>
                  <Link href="/organizer" className="inline-flex flex-col items-center gap-0.5 text-[11px] text-mute">
                    <Briefcase className="size-4" />
                    Organizer console
                  </Link>
                  <Link href="/tickets/new" className="inline-flex flex-col items-center gap-0.5 text-[11px] text-mute">
                    <Tag className="size-4" />
                    Sell
                  </Link>
                  <Link href="/venues" className="inline-flex flex-col items-center gap-0.5 text-[11px] text-mute">
                    <Building2 className="size-4" />
                    Venues
                  </Link>
                </>
              ) : (
                <Link href="/organizer/new-account" className="inline-flex flex-col items-center gap-0.5 text-[11px] text-mute">
                  <Briefcase className="size-4" />
                  Become an organizer
                </Link>
              )}
              {access.admin && (
                <Link href="/admin" className="inline-flex flex-col items-center gap-0.5 text-[11px] text-mute">
                  <ShieldCheck className="size-4" />
                  Admin
                </Link>
              )}
              <Link href="/orders" className="inline-flex flex-col items-center gap-0.5 text-[11px] text-mute">
                <LayoutDashboard className="size-4" />
                Orders
              </Link>
              <Link href="/settings" className="inline-flex flex-col items-center gap-0.5 text-[11px] text-mute">
                <Settings className="size-4" />
                Settings
              </Link>
            </>
          ) : (
            <>
              <Link href="/" className="inline-flex flex-col items-center gap-0.5 text-[11px] text-mute">
                <Home className="size-4" />
                Browse
              </Link>
              <Link href="/auth/signin" className="inline-flex flex-col items-center gap-0.5 text-[11px] text-mute">
                <LogIn className="size-4" />
                Sign in
              </Link>
              <Link href="/auth/signup" className="inline-flex flex-col items-center gap-0.5 text-[11px] text-mute">
                <UserPlus className="size-4" />
                Sign up
              </Link>
            </>
          )}
        </div>
      </nav>
    </header>
  );
}
