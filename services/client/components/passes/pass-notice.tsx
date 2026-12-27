import Link from "next/link";
import { Card, CardContent } from "@/components/ui/card";
import { buttonVariants } from "@/components/ui/button-variants";

interface Props {
  title: string;
  message: string;
  /** Reloads this address, for a lookup that failed. */
  retryHref?: string;
  orderId?: string;
  children?: React.ReactNode;
}

/** A page-level explanation shown in place of passes. */
export function PassNotice({ title, message, retryHref, orderId, children }: Props) {
  return (
    <div className="mx-auto flex max-w-2xl flex-col gap-6 py-8">
      <Card>
        <CardContent className="flex flex-col items-center gap-4 px-8 py-12 text-center">
          <h1 className="text-2xl font-semibold tracking-tight text-ink">{title}</h1>
          <p className="max-w-xl text-sm leading-6 text-mute">{message}</p>
          {children}
          <div className="flex flex-wrap justify-center gap-3">
            {retryHref ? (
              // A full reload, so a failed server render is attempted again.
              <a href={retryHref} className={buttonVariants({ variant: "primary" })}>
                Try again
              </a>
            ) : null}
            {orderId ? (
              <Link href={`/orders/${orderId}`} className={buttonVariants({ variant: "outline" })}>
                View order
              </Link>
            ) : null}
            <Link href="/orders" className={buttonVariants({ variant: "ghost" })}>
              My orders
            </Link>
          </div>
        </CardContent>
      </Card>
    </div>
  );
}
