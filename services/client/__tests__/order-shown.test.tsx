import { render } from "@testing-library/react";
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";
import { OrderShown } from "@/components/order-shown";

const orderShown = vi.fn();
vi.mock("@/lib/purchase-intent", () => ({ orderShown: (id: string) => orderShown(id) }));

let visibility: DocumentVisibilityState;
const turnTo = (state: DocumentVisibilityState) => {
  visibility = state;
  document.dispatchEvent(new Event("visibilitychange"));
};

beforeEach(() => {
  orderShown.mockClear();
  visibility = "visible";
  vi.spyOn(document, "visibilityState", "get").mockImplementation(() => visibility);
});
afterEach(() => vi.restoreAllMocks());

describe("an order on the page", () => {
  it("should count as shown when the page is visible", () => {
    render(<OrderShown orderId="order-1" />);

    expect(orderShown).toHaveBeenCalledWith("order-1");
  });

  it("should not count in a background tab until the buyer comes back to it", () => {
    visibility = "hidden";
    render(<OrderShown orderId="order-1" />);
    expect(orderShown).not.toHaveBeenCalled();

    turnTo("visible");

    expect(orderShown).toHaveBeenCalledWith("order-1");
  });

  it("should not count when it left the screen before the buyer came back", () => {
    visibility = "hidden";
    render(<OrderShown orderId="order-1" />).unmount();

    turnTo("visible");

    expect(orderShown).not.toHaveBeenCalled();
  });
});
