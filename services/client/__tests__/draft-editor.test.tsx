import Link from "next/link";
import { fireEvent, render, screen, waitFor } from "@testing-library/react";
import { it, expect, vi } from "vitest";
import { DraftEditor } from "@/components/draft-editor";
import { saveDraft, isPlanActive } from "@/app/actions/draft-plan";
import { installHistoryGuard } from "@/lib/history-guard";
import type { SeatingPlan, Section } from "@/lib/types";
vi.mock("@/app/actions/draft-plan", () => ({
  saveDraft: vi.fn(),
  isPlanActive: vi.fn(),
}));
const plan = { id: "p", name: "Hall", pricingMode: "section" } as SeatingPlan;
const a: Section = {
  id: "a",
  name: "Front",
  type: "seated",
  rowCount: 5,
  columnCount: 8,
  price: "0.00",
};
const sections = [a, { ...a, id: "b", name: "Rear", price: null }];
const button = (name: string) => screen.getByRole("button", { name });
const change = (name: string, value: string) =>
  fireEvent.change(screen.getByLabelText(name), { target: { value } });
it("distinguishes free, missing and priced zones and focuses a refused price", async () => {
  vi.mocked(saveDraft).mockImplementationOnce(async (saved, zones) => ({
    saved,
    zones,
    error: "Price needed",
    missing: [{ id: "b", name: "Rear" }],
  }));
  render(<DraftEditor plan={plan} sections={sections} />);
  expect(screen.getByText(/^draft$/i)).toBeVisible();
  expect(button("Arrange Front")).toHaveTextContent("Free");
  expect(button("Arrange Rear")).toHaveTextContent("Needs price");
  fireEvent.click(button("Activate Plan"));
  await screen.findByText("Price needed");
  fireEvent.click(button("2 · Rear"));
  await waitFor(() =>
    expect(screen.getByLabelText("Zone price ($)")).toHaveFocus(),
  );
  change("Zone price ($)", "33");
  expect(button("Arrange Rear")).toHaveTextContent("$33.00");
  expect(button("Activate Plan")).toBeDisabled();
});
it("retains failed edits including a reordered copy and refuses overlap", async () => {
  vi.mocked(saveDraft).mockImplementationOnce(async (saved, zones) => ({
    saved,
    zones,
    error: "Retry",
    missing: [],
  }));
  render(<DraftEditor plan={plan} sections={sections} />);
  const front = button("Arrange Front");
  const width = front.style.width;
  for (let i = 0; i < 3; i++)
    fireEvent.keyDown(front, { key: "ArrowRight", shiftKey: true });
  expect(front.style.width).not.toBe(width);
  const limit = front.style.width;
  fireEvent.keyDown(front, { key: "ArrowRight", shiftKey: true });
  expect(front.style.width).toBe(limit);
  fireEvent.click(button("Duplicate"));
  fireEvent.click(button("Move earlier"));
  change("Zone name", "Side");
  change("Rows", "3");
  expect(button("Arrange Side")).toHaveTextContent("2 · Side24 seats");
  fireEvent.click(button("Save changes"));
  await screen.findByText("Retry");
  expect(screen.getByLabelText("Zone name")).toHaveValue("Side");
  expect(button("Save changes")).toBeEnabled();
});
it("keeps standing capacity on the event price", () => {
  render(
    <DraftEditor plan={{ ...plan, pricingMode: "single" }} sections={[]} />,
  );
  fireEvent.click(button("Add zone"));
  change("Zone type", "ga");
  change("Capacity", "78");
  expect(screen.getByRole("option", { name: "Price per zone" })).toBeDisabled();
  expect(button("Arrange Zone 1")).toHaveTextContent("78 standingEvent price");
});
it("announces limits, describes seats and prices and keeps reorder focus", async () => {
  render(<DraftEditor plan={plan} sections={sections} />);
  const front = button("Arrange Front");
  expect(front).toHaveAccessibleDescription(/40 seats.*Free/);
  fireEvent.keyDown(front, { key: "ArrowRight", shiftKey: true });
  for (let i = 0; i < 3; i++)
    fireEvent.keyDown(front, { key: "ArrowRight", shiftKey: true });
  expect(screen.getByText(/cannot overlap/)).toHaveAttribute(
    "aria-live",
    "polite",
  );
  fireEvent.click(button("Move later"));
  await waitFor(() => expect(button("Move earlier")).toHaveFocus());
  fireEvent.click(button("Move earlier"));
  await waitFor(() => expect(button("Move later")).toHaveFocus());
});
it("ignores pointer jitter and blocks dragging and resizing while saving", () => {
  vi.mocked(saveDraft).mockImplementationOnce(() => new Promise(() => {}));
  render(<DraftEditor plan={plan} sections={sections} />);
  const front = button("Arrange Front");
  Object.defineProperty(front.parentElement, "clientWidth", { value: 772 });
  front.setPointerCapture = vi.fn();
  const original = front.style.cssText;
  function drag(target: Element, dx: number) {
    const init = { pointerId: 1, isPrimary: true, clientX: 20, clientY: 20 };
    fireEvent.pointerDown(target, init);
    fireEvent.pointerMove(front, { ...init, clientX: 20 + dx });
  }
  drag(front, 0);
  drag(front, 4);
  expect(button("Save changes")).toBeDisabled();
  expect(front.style.cssText).toBe(original);
  drag(front, 6);
  expect(front.style.cssText).not.toBe(original);
  const moved = front.style.cssText;
  fireEvent.click(button("Save changes"));
  drag(front, -8);
  drag(front.querySelector("[data-resize]")!, -10);
  expect(front.style.cssText).toBe(moved);
});
it("numbers duplicate names and retains the attempted values after a lost server action", async () => {
  vi.mocked(saveDraft)
    .mockImplementationOnce(async (saved, zones) => ({
      saved,
      zones,
      error: "Price needed",
      missing: zones.map(({ id, name }) => ({ id, name })),
    }))
    .mockRejectedValueOnce(new Error())
    .mockImplementationOnce(async (saved, zones) => ({
      saved,
      zones,
      error: "retry",
      missing: [],
    }));
  render(
    <DraftEditor
      plan={plan}
      sections={sections.map((s) => ({ ...s, name: "Same", price: null }))}
    />,
  );
  fireEvent.click(button("Activate Plan"));
  await screen.findByText("Price needed");
  expect(button("1 · Same")).toBeVisible();
  fireEvent.click(button("2 · Same"));
  change("Zone price ($)", "12");
  fireEvent.click(button("Save changes"));
  await screen.findByText(/could not be confirmed/);
  change("Zone price ($)", "13");
  fireEvent.click(button("Save changes"));
  await screen.findByText("retry");
  const call = vi.mocked(saveDraft).mock.calls.at(-1)!;
  expect(call[0].pending?.map((p) => p.zones[1].price)).toEqual(["12"]);
  expect(call[1][1].price).toBe("13");
});
it("remembers every save whose reply was lost, each once", async () => {
  vi.mocked(saveDraft).mockReset().mockRejectedValue(new Error());
  render(<DraftEditor plan={plan} sections={sections} />);
  const calls = vi.mocked(saveDraft).mock.calls;
  async function save() {
    const next = calls.length + 1;
    fireEvent.click(button("Save changes"));
    await waitFor(() => expect(calls).toHaveLength(next));
    await waitFor(() => expect(button("Save changes")).toBeEnabled());
  }
  for (const name of ["One", "Two", "Three"]) {
    change("Zone name", name);
    await save();
    await save();
  }
  change("Zone name", "Four");
  await save();
  const [snapshot, zones] = calls.at(-1)!;
  expect(snapshot.pending?.map((p) => p.zones[0].name)).toEqual([
    "One",
    "Two",
    "Three",
  ]);
  expect(zones[0].name).toBe("Four");
});
it("guards in-app links when dirty", () => {
  const confirm = vi.spyOn(window, "confirm").mockReturnValue(false);
  render(
    <>
      <Link href="/orders">Orders</Link>
      <DraftEditor plan={plan} sections={sections} />
    </>,
  );
  change("Zone name", "Unsaved");
  expect(fireEvent.click(screen.getByText("Orders"))).toBe(false);
  expect(confirm).toHaveBeenCalledTimes(1);
  confirm.mockRestore();
});
// jsdom runs capturing listeners on window first, which Chrome does not. The
// stand-in router captures too, so that here as there the first one added wins.
// The real router is covered by tests/e2e/draft-seating.spec.ts.
it("asks before a router that was listening first can leave the page", () => {
  installHistoryGuard();
  const router = vi.fn();
  window.addEventListener("popstate", router, true);
  const confirm = vi.spyOn(window, "confirm").mockReturnValue(false);
  const url = location.href;
  const pop = () => {
    history.pushState(null, "", "/outside");
    window.dispatchEvent(new PopStateEvent("popstate"));
  };
  const { unmount } = render(<DraftEditor plan={plan} sections={sections} />);
  pop();
  expect(confirm).not.toHaveBeenCalled();
  expect(router).toHaveBeenCalledTimes(1);
  history.pushState(null, "", url);
  change("Zone name", "Unsaved");
  pop();
  expect(confirm).toHaveBeenCalledTimes(1);
  expect(router).toHaveBeenCalledTimes(1);
  expect(location.href).toBe(url);
  confirm.mockReturnValue(true);
  pop();
  expect(router).toHaveBeenCalledTimes(2);
  expect(location.pathname).toBe("/outside");
  unmount();
  pop();
  expect(confirm).toHaveBeenCalledTimes(2);
  window.removeEventListener("popstate", router, true);
  history.pushState(null, "", url);
  confirm.mockRestore();
});
it("checks activation status when the entire action response goes missing", async () => {
  vi.mocked(saveDraft).mockRejectedValueOnce(new Error());
  vi.mocked(isPlanActive).mockResolvedValueOnce(false);
  render(<DraftEditor plan={plan} sections={sections} />);
  fireEvent.click(button("Activate Plan"));
  await screen.findByText(/Activation could not be confirmed/);
  expect(isPlanActive).toHaveBeenCalledWith("p");
});

it.each(["keyboard", "pointer"])(
  "allows small %s steps within a legacy overlap but prevents re-entry",
  (input) => {
    const nodes = sections.map(({ id }, i) => ({
      id,
      position: { x: 80 + i * 160, y: 80 },
      size: { width: 200, height: 120 },
      data: {},
    }));
    render(
      <DraftEditor
        plan={{ ...plan, layoutJson: { nodes } }}
        sections={sections}
      />,
    );
    const front = button("Arrange Front");
    Object.defineProperty(front.parentElement, "clientWidth", { value: 772 });
    front.setPointerCapture = vi.fn();
    const pointer = {
      pointerId: 1,
      isPrimary: true,
      clientX: 100,
      clientY: 80,
    };
    function steps(resize: boolean, deltas: number[]) {
      let x = pointer.clientX;
      if (input === "pointer") {
        const target = resize ? front.querySelector("[data-resize]")! : front;
        fireEvent.pointerDown(target, pointer);
      }
      for (const dx of deltas) {
        if (input === "pointer") {
          x += dx;
          fireEvent.pointerMove(front, { ...pointer, clientX: x });
        } else {
          fireEvent.keyDown(front, {
            key: dx < 0 ? "ArrowLeft" : "ArrowRight",
            shiftKey: resize,
          });
        }
      }
    }
    const pixels = (value: string) =>
      Math.round((parseFloat(value) * 772) / 100);
    // The first step goes deeper into the overlap. Reversing must still work.
    steps(false, [8]);
    expect(pixels(front.style.left)).toBe(88);
    steps(true, [-8, -8]);
    expect(pixels(front.style.width)).toBe(184);
    // Four steps reach the edge. Even the same drag cannot cross it again.
    steps(false, [-8, -8, -8, -8, 8]);
    expect(pixels(front.style.left)).toBe(56);
    expect(screen.getByText(/cannot overlap/)).toBeVisible();
    steps(true, [8]);
    expect(pixels(front.style.width)).toBe(184);
  },
);

// Drags with the hall drawn at one pixel per plan unit.
function pointer(target: HTMLElement) {
  const hall = target.parentElement!;
  Object.defineProperty(hall, "clientWidth", { value: 772 });
  target.setPointerCapture = vi.fn();
  const init = { pointerId: 1, isPrimary: true };
  return {
    down: (x: number, y: number, from: Element = target) =>
      fireEvent.pointerDown(from, { ...init, clientX: x, clientY: y }),
    move: (x: number, y: number) =>
      fireEvent.pointerMove(target, { ...init, clientX: x, clientY: y }),
    up: () => fireEvent.lostPointerCapture(target, init),
  };
}
const at = (x: number, y: number, width = 200, height = 120) => ({
  position: { x, y },
  size: { width, height },
  data: {},
});
async function savedBox() {
  vi.mocked(saveDraft)
    .mockReset()
    .mockImplementationOnce(async (saved, zones) => ({
      saved,
      zones,
      error: "stop",
      missing: [],
    }));
  fireEvent.click(button("Save changes"));
  await screen.findByText("stop");
  return vi.mocked(saveDraft).mock.calls[0][1][0].box;
}
it.each([
  ["top left", -8, { x: 0, y: 0 }],
  ["bottom right", 8, { x: 572, y: 340 }],
])(
  "stops a zone at the %s edge without rescaling the hall",
  async (_, step, corner) => {
    const nodes = [
      { id: "a", ...at(300, 170) },
      { id: "b", ...at(300, 10, 150, 74) },
    ];
    render(
      <DraftEditor
        plan={{ ...plan, layoutJson: { nodes } }}
        sections={sections}
      />,
    );
    const front = button("Arrange Front");
    const rear = button("Arrange Rear");
    const hall = front.parentElement!;
    const before = [hall.style.cssText, rear.style.cssText];
    const drag = pointer(front);
    // Around the other zone, then well past the edge in small steps.
    const side = step < 0 ? -210 : 210;
    drag.down(400, 230);
    drag.move(400 + side, 230);
    for (let i = 1; i <= 100; i++)
      drag.move(400 + side + i * step, 230 + i * step);
    expect([hall.style.cssText, rear.style.cssText]).toEqual(before);
    expect(screen.getByText("Keep the zone inside the hall.")).toBeVisible();
    drag.up();
    expect([hall.style.cssText, rear.style.cssText]).toEqual(before);
    expect(await savedBox()).toEqual({ ...corner, width: 200, height: 120 });
  },
);
it("opens a zone saved outside the hall where it is, and lets it come in", async () => {
  const nodes = [
    { id: "a", ...at(-60, -30) },
    { id: "b", ...at(300, 300) },
  ];
  render(
    <DraftEditor
      plan={{ ...plan, layoutJson: { nodes } }}
      sections={sections}
    />,
  );
  const front = button("Arrange Front");
  const size = front.parentElement!.style.cssText;
  expect(front.style.left).toBe("0%");
  fireEvent.keyDown(front, { key: "ArrowLeft" });
  expect(screen.getByText("Keep the zone inside the hall.")).toBeVisible();
  expect(button("Save changes")).toBeDisabled();
  for (let i = 0; i < 3; i++) fireEvent.keyDown(front, { key: "ArrowRight" });
  // The hall keeps its size until this is saved.
  expect(front.parentElement!.style.cssText).toBe(size);
  expect(await savedBox()).toMatchObject({ x: -36, y: -30 });
});
it("keeps the zone under the pointer when the hall scrolls or shifts", () => {
  render(<DraftEditor plan={plan} sections={sections} />);
  const front = button("Arrange Front");
  const hall = front.parentElement!;
  const drag = pointer(front);
  const left = () => Math.round((parseFloat(front.style.left) * 772) / 100);
  const start = left();
  drag.down(100, 60);
  // Scrolled down by 240 while the pointer stays where it is.
  hall.getBoundingClientRect = () => ({ left: 0, top: -240 }) as DOMRect;
  drag.move(100, 60);
  const top = Math.round((parseFloat(front.style.top) * 460) / 100);
  expect([left(), top]).toEqual([start, 256]);
});
it("stops resizing at the edge and at the smallest size", async () => {
  const nodes = [
    { id: "a", ...at(300, 200) },
    { id: "b", ...at(0, 0, 150, 74) },
  ];
  render(
    <DraftEditor
      plan={{ ...plan, layoutJson: { nodes } }}
      sections={sections}
    />,
  );
  const front = button("Arrange Front");
  const drag = pointer(front);
  const size = front.parentElement!.style.cssText;
  drag.down(500, 320, front.querySelector("[data-resize]")!);
  drag.move(200, 100);
  expect(screen.getByText("This zone is at its minimum size.")).toBeVisible();
  for (let x = 500; x < 1500; x += 50) drag.move(x, 900);
  expect(front.parentElement!.style.cssText).toBe(size);
  expect(await savedBox()).toEqual({ x: 300, y: 200, width: 472, height: 260 });
});
it("scrolls a zone moved with the keyboard into view", async () => {
  render(<DraftEditor plan={plan} sections={sections} />);
  const front = button("Arrange Front");
  const scroll = vi.spyOn(front, "scrollIntoView");
  fireEvent.keyDown(front, { key: "ArrowDown" });
  await waitFor(() => expect(scroll).toHaveBeenCalled());
});

it("allows priced standing zones and capacity edits on live automatic plans", () => {
  render(<DraftEditor plan={{ ...plan, status: "active", assignmentMode: "auto" }}
    sections={[{ ...a, type: "ga", rowCount: 1 }]} />);
  expect(screen.getByLabelText("Capacity")).toBeEnabled();
  expect(screen.getByLabelText(/Zone price/)).toBeDisabled();
  fireEvent.click(button("Add zone"));
  change("Zone type", "ga");
  change("Capacity", "90");
  change("Zone price ($)", "15");
  expect(screen.getByLabelText("Capacity")).toHaveValue(90);
  expect(button("Save changes")).toBeEnabled();
});
