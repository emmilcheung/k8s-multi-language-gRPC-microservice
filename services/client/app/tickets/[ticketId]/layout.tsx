import { PurchaseRecovery } from "@/components/purchase-recovery";

/**
 * Above every page of a ticket, including those that no longer offer to sell it:
 * an unanswered purchase may be the reason it now reads as sold out.
 */
export default async function TicketLayout({
  children,
  params,
}: {
  children: React.ReactNode;
  params: Promise<{ ticketId: string }>;
}) {
  const { ticketId } = await params;
  return (
    <>
      <PurchaseRecovery ticketId={ticketId} />
      {children}
    </>
  );
}
