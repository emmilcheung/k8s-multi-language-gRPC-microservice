import { describe, it, expect, vi } from "vitest";
import { fireEvent, render, screen } from "@testing-library/react";
import { PurchaseButton } from "@/components/purchase-button";

const createOrder = vi.hoisted(() => vi.fn());
vi.mock("@/app/actions/orders", () => ({ createOrder, purchaseBuyer: async () => "buyer-1" }));

describe("PurchaseButton", () => {
  it("should show why an order was refused when its total is too high", async () => {
    const error = "The total is too high for one order. An order can be at most $999,999.99, fees included. Choose fewer tickets.";
    createOrder.mockResolvedValueOnce({ error });
    render(<PurchaseButton ticketId="ticket-123" maxQuantity={4} />);
    fireEvent.click(screen.getByRole("button", { name: /purchase ticket/i }));
    expect(await screen.findByRole("alert")).toHaveTextContent(error);
  });

  it("renders purchase CTA", () => {
    render(<PurchaseButton ticketId="ticket-123" />);
    expect(screen.getByRole("button", { name: /purchase ticket/i })).toBeInTheDocument();
  });
});
