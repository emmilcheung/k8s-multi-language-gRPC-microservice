import { beforeEach, describe, it, expect, vi } from "vitest";
import { saveDraft } from "@/app/actions/draft-plan";
import { restore, fits, type Zone } from "@/lib/draft-plan";
import { serverApi, ApiError } from "@/lib/api";
import type { SeatingPlan, Section } from "@/lib/types";
vi.mock("@/lib/api", async () => ({
  ...(await import("@/lib/api-error")),
  serverApi: vi.fn(),
}));
const api = vi.mocked(serverApi);
const plan = {
  id: "p",
  venueId: "v",
  organizerId: "o",
  maxSeatsPerOrder: 6,
  version: 1,
  name: "Main",
  status: "draft",
  pricingMode: "single",
  layoutJson: {
    nodes: [
      { id: "a", position: { x: 23, y: 44 }, data: { rowOffsets: { 1: 3 } } },
    ],
  },
} as SeatingPlan;
const a: Section = {
  id: "a",
  name: "Floor",
  type: "seated",
  rowCount: 5,
  columnCount: 8,
  price: null,
  updatedAt: "before",
};
const saved = { plan, sections: [a] };
beforeEach(() => {
  api.mockReset();
  api.mockResolvedValueOnce(plan).mockResolvedValueOnce({ sections: [a] });
});
it("keeps legacy data, places missing nodes and retries a layout failure without another POST", async () => {
  const zones = restore({ plan, sections: [{ ...a, id: "new-b" }, a] });
  expect(zones[1].box).toMatchObject({ x: 23, y: 44 });
  expect(fits(zones[0].box, [zones[1].box])).toBe(true);
  const b = { ...a, id: "b", displayOrder: 0 };
  const reordered = { ...a, displayOrder: 1 };
  api
    .mockResolvedValueOnce(b)
    .mockResolvedValueOnce(reordered)
    .mockRejectedValueOnce(new Error());
  const partial = await saveDraft(saved, zones, "single", false);
  expect(partial.error).toContain("try again");
  expect(partial.zones[0].id).toBe("b");
  api
    .mockResolvedValueOnce(plan)
    .mockResolvedValueOnce({ sections: [b, reordered] })
    .mockResolvedValueOnce(plan);
  expect(
    (await saveDraft(partial.saved, partial.zones, "single", false)).error,
  ).toBe("");
  expect(
    api.mock.calls.filter(([, opts]) => opts?.method === "POST"),
  ).toHaveLength(1);
  expect(
    JSON.parse(String(api.mock.calls.at(-1)?.[1]?.body)).layoutJson.nodes[1],
  ).toEqual({
    ...plan.layoutJson!.nodes[0],
    size: { width: 150, height: 74 },
  });
});
it("writes only changed fields and preserves a zero price", async () => {
  const zones = restore(saved);
  zones[0].price = "0";
  api
    .mockResolvedValueOnce({ ...a, price: "0.00" })
    .mockResolvedValueOnce({ ...plan, pricingMode: "section" })
    .mockResolvedValueOnce(plan);
  await saveDraft(saved, zones, "section", false);
  expect(api.mock.calls[2]).toEqual([
    "/api/seating-plans/p/sections/a",
    { method: "PATCH", body: '{"price":"0"}' },
  ]);
  expect(api.mock.calls[3][1]?.method).toBe("PUT");
});
it("surfaces activation IDs without rewriting a clean plan", async () => {
  const missing = [{ id: "a", name: "Floor" }];
  api.mockRejectedValueOnce(
    new ApiError(422, "", { unpricedSections: missing }),
  );
  expect(
    (await saveDraft(saved, restore(saved), "single", true)).missing,
  ).toEqual(missing);
  expect(api.mock.calls[2][0]).toMatch(/activate$/);
});
it("stops stale writes and explains reservation conflicts", async () => {
  const stale = { plan, sections: [{ ...a, updatedAt: "older" }] };
  expect((await saveDraft(stale, [], "single", false)).error).toContain(
    "reload",
  );
  expect(api).toHaveBeenCalledTimes(2);
  api
    .mockResolvedValueOnce(plan)
    .mockResolvedValueOnce({ sections: [a] })
    .mockRejectedValueOnce(new ApiError(409, ""));
  expect((await saveDraft(saved, [], "single", false)).error).toContain(
    "reservations",
  );
  expect(api.mock.calls[4][1]?.method).toBe("DELETE");
});

it("keeps close legacy positions and even existing overlaps during a rename", async () => {
  const sections = [40, 200, 360, 365].map((x) => ({ ...a, id: String(x) }));
  const nodes = sections.map(({ id }) => ({
    id,
    position: { x: Number(id), y: 40 },
    data: {},
  }));
  const legacy = { plan: { ...plan, layoutJson: { nodes } }, sections };
  const zones = restore(legacy);
  expect(zones.map((z) => z.box.x)).toEqual([40, 200, 360, 365]);
  zones[0].name = "New";
  api
    .mockReset()
    .mockResolvedValueOnce(legacy.plan)
    .mockResolvedValueOnce({ sections })
    .mockResolvedValueOnce({ ...sections[0], name: "New" })
    .mockResolvedValueOnce(legacy.plan);
  await saveDraft(legacy, zones, "single", false);
  expect(
    JSON.parse(String(api.mock.calls.at(-1)?.[1]?.body)).layoutJson.nodes,
  ).toEqual(nodes.map((n) => ({ ...n, size: { width: 150, height: 74 } })));
});

it.each(["create", "patch", "delete", "mode", "layout", "lost action"])(
  "reconciles an applied %s without repeating writes",
  async (kind) => {
    const current = structuredClone(plan);
    let sections = [a];
    const writes: string[] = [];
    let lost = false;
    api.mockReset().mockImplementation(async (path, opts) => {
      if (!opts)
        return structuredClone(
          path.endsWith("/sections") ? { sections } : current,
        );
      const data = JSON.parse(String(opts.body ?? "{}"));
      let operation, result;
      if (opts.method === "POST") {
        operation = "create";
        result = { ...data, id: "newly-stored", price: "0.00" };
        sections.push(result);
      } else if (opts.method === "DELETE") {
        operation = "delete";
        sections = sections.filter((s) => s.id !== "a");
        current.layoutJson = { nodes: [] };
      } else if (opts.method === "PUT") {
        operation = "mode";
        current.pricingMode = data.pricingMode;
        result = current;
      } else if (path.endsWith("/layout")) {
        operation = "layout";
        current.layoutJson = data.layoutJson;
        result = current;
      } else {
        operation = "patch";
        result = { ...a, ...data, updatedAt: "after" };
        sections[0] = result;
      }
      writes.push(operation);
      if (operation === kind && !lost) {
        lost = true;
        throw new ApiError(500, "lost");
      }
      return structuredClone(result);
    });
    const zones = restore(saved);
    zones[0].name = "Changed";
    zones.push({
      ...zones[0],
      id: "new-1",
      name: "Copy",
      price: "0",
      box: { x: 300, y: 40, width: 200, height: 140 },
    });
    if (kind === "delete") zones.shift();
    const first = await saveDraft(saved, zones, "section", false);
    const lostAction = kind === "lost action";
    expect(!!first.error).toBe(!lostAction);
    const retry = await saveDraft(
      lostAction
        ? { ...saved, pending: [{ zones, mode: "section" }] }
        : first.saved,
      lostAction ? zones : first.zones,
      "section",
      false,
    );
    expect(retry.error).toBe("");
    expect(new Set(writes).size).toBe(writes.length);
    expect(retry.zones.at(-1)?.id).toBe("newly-stored");
    expect(current.layoutJson?.nodes.at(-1)?.id).toBe("newly-stored");
    expect(current.pricingMode).toBe("section");
  },
);
it("keeps subsequent typing and refuses an unrelated edit after a lost response", async () => {
  const zones = restore(saved);
  zones[0].name = "Attempt";
  api.mockRejectedValueOnce(new Error());
  const first = await saveDraft(saved, zones, "single", false);
  api.mockResolvedValueOnce(plan).mockResolvedValueOnce({
    sections: [{ ...a, name: "Attempt", columnCount: 44 }],
  });
  const next = await saveDraft(
    first.saved,
    [{ ...zones[0], name: "New typing" }],
    "single",
    false,
  );
  expect(next.error).toContain("reload");
  expect(next.zones[0].name).toBe("New typing");
  expect(api).toHaveBeenCalledTimes(5);
});
it("confirms activation after a lost response and on retry", async () => {
  const active = { ...plan, status: "active" };
  api
    .mockRejectedValueOnce(new ApiError(500, "lost"))
    .mockResolvedValueOnce(active)
    .mockResolvedValueOnce(active)
    .mockResolvedValueOnce({ sections: [a] });
  for (let i = 0; i < 2; i++)
    expect((await saveDraft(saved, restore(saved), "single", true)).error).toBe(
      "",
    );
  expect(api.mock.calls.filter(([, o]) => o?.method === "POST")).toHaveLength(
    1,
  );
});
it("punctuates validation feedback", async () => {
  api.mockRejectedValueOnce(
    new ApiError(422, "", { error: "number out of range" }),
  );
  expect((await saveDraft(saved, [], "single", false)).error).toContain(
    "number out of range. Check",
  );
});

// Stands in for the venue service: stores what it is sent, lists sections by
// display order, then age, then ID, puts a new one last unless told otherwise,
// and can stop answering after a number of writes.
function venue(sections = [a]) {
  const stored = structuredClone({ plan, sections });
  const writes: string[] = [];
  let left = Infinity;
  api.mockReset().mockImplementation(async (path, opts) => {
    if (!opts)
      return structuredClone(
        path.endsWith("/sections")
          ? { sections: listed(stored.sections) }
          : stored.plan,
      );
    if (!left--) throw new Error("offline");
    const data = JSON.parse(String(opts.body ?? "{}"));
    const id = decodeURIComponent(path.split("/")[5] ?? "");
    const i = stored.sections.findIndex((s) => s.id === id);
    writes.push(opts.method + " " + (id || path.split("/")[4] || "plan"));
    if (opts.method === "POST") {
      const section = {
        displayOrder: Math.max(
          0,
          ...stored.sections.map((s) => s.displayOrder ?? 0),
        ),
        ...data,
        id: "s" + writes.length,
        createdAt: new Date(1e12 + writes.length).toISOString(),
      };
      stored.sections.push(section);
      return structuredClone(section);
    }
    if (opts.method === "DELETE") return void stored.sections.splice(i, 1);
    if (i >= 0)
      return structuredClone(
        (stored.sections[i] = {
          ...stored.sections[i],
          ...data,
          updatedAt: "write " + writes.length,
        }),
      );
    return structuredClone(Object.assign(stored.plan, data));
  });
  return { stored, writes, stopAfter: (n: number) => (left = n) };
}
const listed = (sections: Section[]) =>
  [...sections].sort(
    (x, y) =>
      (x.displayOrder ?? 0) - (y.displayOrder ?? 0) ||
      (x.createdAt ?? "").localeCompare(y.createdAt ?? "") ||
      x.id.localeCompare(y.id),
  );
const added = (id: string, name: string, x = 300): Zone => ({
  ...restore(saved)[0],
  id,
  name,
  box: { x, y: 300, width: 160, height: 80 },
});
const shown = (zones: Zone[]) =>
  zones.map(({ name, columnCount, box }) => ({ name, columnCount, box }));

// Three saves whose replies all went missing. The server ran one of them, and
// stopped after a given number of its writes.
it.each([0, 1, 2].flatMap((ran) => [1, 2, 3, Infinity].map((n) => [ran, n])))(
  "retries after three lost replies when the server ran save %i up to write %f",
  async (ran, count) => {
    const server = venue();
    const [first] = restore(saved);
    const drafts = [
      [{ ...first, name: "One" }, added("new-1", "Side")],
      [{ ...first, name: "Two" }, added("new-1", "Side wing", 320)],
      [
        { ...first, name: "Three" },
        added("new-1", "Side wing", 340),
        added("new-2", "Rear", 520),
      ],
    ];
    server.stopAfter(count);
    await saveDraft(saved, drafts[ran], "section", false);
    server.stopAfter(Infinity);
    const now = [
      { ...first, name: "Final" },
      { ...drafts[2][1], columnCount: 12 },
      drafts[2][2],
    ];
    const pending = drafts.map((zones) => ({
      zones,
      mode: "section" as const,
    }));
    const retry = await saveDraft({ ...saved, pending }, now, "section", false);
    expect(retry.error).toBe("");
    expect(server.stored.sections).toHaveLength(3);
    expect(shown(restore(server.stored))).toEqual(shown(now));
    expect(shown(retry.zones)).toEqual(shown(now));
    // Everything is confirmed again, so the next save compares strictly.
    expect(retry.saved.pending).toBeUndefined();
  },
);
it("still refuses someone else's change after several lost replies", async () => {
  const [first] = restore(saved);
  const drafts = [
    [{ ...first, name: "One" }, added("new-1", "Side")],
    [{ ...first, name: "Two" }, added("new-1", "Side wing")],
  ];
  const pending = drafts.map((zones) => ({ zones, mode: "single" as const }));
  const changes: ((s: ReturnType<typeof venue>["stored"]) => void)[] = [
    (s) => (s.sections[0].name = "Theirs"),
    (s) => (s.sections[0].displayOrder = 7),
    (s) => (s.sections[1].columnCount = 99),
    (s) => (s.plan.layoutJson!.nodes[0].position.x += 8),
    (s) => (s.plan.name = "Theirs"),
    (s) => Object.assign(s.plan.layoutJson!, { viewport: { zoom: 2 } }),
    (s) => (s.plan.pricingMode = "section"),
    (s) => void s.sections.push({ ...a, id: "theirs", name: "Theirs" }),
    // A second copy of our own zone cannot have come from us.
    (s) => void s.sections.push({ ...s.sections[1], id: "theirs" }),
    (s) => void s.sections.shift(),
  ];
  for (const change of changes) {
    const server = venue();
    await saveDraft(saved, drafts[0], "single", false);
    change(server.stored);
    const before = server.writes.length;
    const retry = await saveDraft(
      { ...saved, pending },
      drafts[1],
      "single",
      false,
    );
    expect(retry.error, String(change)).toContain("reload");
    expect(retry.zones).toEqual(drafts[1]);
    expect(server.writes).toHaveLength(before);
  }
});
it("tells identical new zones apart by where they were placed", async () => {
  const server = venue();
  const twins = [
    ...restore(saved),
    added("new-1", "Twin", 200),
    added("new-2", "Twin", 400),
  ];
  await saveDraft(saved, twins, "single", false);
  const now = [twins[0], twins[1], { ...twins[2], name: "Right" }];
  const retry = await saveDraft(
    { ...saved, pending: [{ zones: twins, mode: "single" }] },
    now,
    "single",
    false,
  );
  expect(retry.error).toBe("");
  expect(shown(restore(server.stored))).toEqual(shown(now));
});
it("removes a zone that a lost save created and the organizer then deleted", async () => {
  const server = venue();
  const zones = [...restore(saved), added("new-1", "Side")];
  await saveDraft(saved, zones, "single", false);
  const retry = await saveDraft(
    { ...saved, pending: [{ zones, mode: "single" }] },
    [zones[0]],
    "single",
    false,
  );
  expect(retry.error).toBe("");
  expect(server.stored.sections.map((s) => s.name)).toEqual(["Floor"]);
});
it("retries a lost save that turned a seated zone into a standing one", async () => {
  const server = venue();
  const zones = restore(saved);
  zones[0] = { ...zones[0], type: "ga", columnCount: 90 };
  await saveDraft(saved, zones, "single", false);
  const retry = await saveDraft(
    { ...saved, pending: [{ zones, mode: "single" }] },
    [{ ...zones[0], columnCount: 95 }],
    "single",
    false,
  );
  expect(retry.error).toBe("");
  expect(server.stored.sections[0]).toMatchObject({
    type: "ga",
    columnCount: 95,
  });
});
it("keeps layout entries that belong to no zone", async () => {
  const server = venue();
  const stage = { id: "stage", position: { x: 1, y: 2 }, data: { label: "S" } };
  const viewport = { x: 0, y: 0, zoom: 2 };
  server.stored.plan.layoutJson = {
    nodes: [stage, ...plan.layoutJson!.nodes],
    viewport,
  } as SeatingPlan["layoutJson"];
  const opened = structuredClone(server.stored);
  const zones = restore(opened);
  zones[0].name = "Renamed";
  expect((await saveDraft(opened, zones, "single", false)).error).toBe("");
  expect(server.stored.plan.layoutJson).toMatchObject({ viewport });
  expect(server.stored.plan.layoutJson!.nodes).toContainEqual(stage);
});

// Zone order. Each case starts with a save whose reply went missing, followed by
// someone else moving a zone in their own editor.
const floor: Section = { ...a, displayOrder: 0 };
const terrace: Section = { ...a, id: "b", name: "Terrace", displayOrder: 1 };
const read = (server: ReturnType<typeof venue>) =>
  structuredClone({
    plan: server.stored.plan,
    sections: listed(server.stored.sections),
  });
const names = (server: ReturnType<typeof venue>) =>
  read(server).sections.map((s) => s.name);
const arrange = (zones: Zone[], order: string[]) =>
  order.map((name) => zones.find((z) => z.name === name)!);
it.each([
  {
    moved: "new zones among themselves",
    ours: ["Floor", "Terrace", "Balcony", "Gallery"],
    theirs: ["Floor", "Terrace", "Gallery", "Balcony"],
  },
  {
    moved: "new zones around existing ones",
    ours: ["Balcony", "Floor", "Gallery", "Terrace"],
    theirs: ["Gallery", "Floor", "Balcony", "Terrace"],
  },
  {
    moved: "existing zones",
    ours: ["Floor", "Terrace", "Balcony", "Gallery"],
    theirs: ["Terrace", "Floor", "Balcony", "Gallery"],
  },
])("refuses to undo someone else's order of $moved", async (order) => {
  const server = venue([floor, terrace]);
  const opened = read(server);
  const ours = arrange(
    [
      ...restore(opened),
      added("new-1", "Balcony"),
      added("new-2", "Gallery", 480),
    ],
    order.ours,
  );
  await saveDraft(opened, ours, "single", false);
  const other = read(server);
  const moved = arrange(restore(other), order.theirs);
  expect((await saveDraft(other, moved, "single", false)).error).toBe("");
  expect(names(server)).toEqual(order.theirs);
  const before = server.writes.length;
  const renamed = ours.map((z) =>
    z.id === "new-2" ? { ...z, name: "Upper gallery" } : z,
  );
  const retry = await saveDraft(
    { ...opened, pending: [{ zones: ours, mode: "single" }] },
    renamed,
    "single",
    false,
  );
  expect(retry.error).toContain("reload");
  expect(retry.zones).toEqual(renamed);
  expect(server.writes).toHaveLength(before);
  expect(names(server)).toEqual(order.theirs);
});
it("refuses to undo someone else moving zones back to the order we started from", async () => {
  const server = venue([floor, terrace]);
  const opened = read(server);
  const ours = restore(opened).reverse();
  await saveDraft(opened, ours, "single", false);
  const other = read(server);
  await saveDraft(other, restore(other).reverse(), "single", false);
  const before = server.writes.length;
  const retry = await saveDraft(
    { ...opened, pending: [{ zones: ours, mode: "single" }] },
    ours,
    "single",
    false,
  );
  expect(retry.error).toContain("reload");
  expect(server.writes).toHaveLength(before);
  expect(names(server)).toEqual(["Floor", "Terrace"]);
});
// The first save ran up to one write and the second up to another, or not at all.
it.each(
  [0, 1, 2, 3, 4, 5, Infinity].flatMap((n) =>
    [0, 1, 2, 3, Infinity].map((m) => [n, m]),
  ),
)(
  "accepts the order of two lost saves that stopped after %f and %f writes",
  async (one, two) => {
    const server = venue([floor, terrace]);
    const opened = read(server);
    const zones = [
      ...restore(opened),
      added("new-1", "Balcony"),
      added("new-2", "Gallery", 480),
    ];
    const orders = [
      ["Gallery", "Floor", "Balcony", "Terrace"],
      ["Terrace", "Balcony", "Gallery", "Floor"],
    ].map((order) => arrange(zones, order));
    const pending: { zones: Zone[]; mode: "single" }[] = [];
    for (const [i, count] of [one, two].entries()) {
      server.stopAfter(count);
      await saveDraft({ ...opened, pending }, orders[i], "single", false);
      pending.push({ zones: orders[i], mode: "single" });
    }
    server.stopAfter(Infinity);
    const now = arrange(zones, ["Balcony", "Terrace", "Floor", "Gallery"]);
    const retry = await saveDraft({ ...opened, pending }, now, "single", false);
    expect(retry.error).toBe("");
    expect(shown(restore(read(server)))).toEqual(shown(now));
  },
);
it("accepts a lost order write after the earlier writes already settled the order", async () => {
  const server = venue([
    { ...floor, displayOrder: 1 },
    { ...terrace, displayOrder: 1 },
  ]);
  const opened = read(server);
  const zones = [added("new-1", "Balcony"), ...restore(opened)];
  const answer = api.getMockImplementation()!;
  let lost = false;
  api.mockImplementation(async (path, opts) => {
    const reply = await answer(path, opts);
    if (lost || opts?.method !== "PATCH") return reply;
    lost = true;
    throw new Error("lost");
  });
  const first = await saveDraft(opened, zones, "single", false);
  expect(first.error).toContain("try again");
  const retry = await saveDraft(first.saved, first.zones, "single", false);
  expect(retry.error).toBe("");
  expect(names(server)).toEqual(["Balcony", "Floor", "Terrace"]);
});
it("keeps settings the editor does not show when someone changes them before a retry", async () => {
  const server = venue([floor]);
  const opened = read(server);
  const zones = [...restore(opened), added("new-1", "Balcony")];
  await saveDraft(opened, zones, "single", false);
  const stage = { id: "stage", position: { x: 1, y: 2 }, data: {} };
  server.stored.plan.layoutJson!.nodes.push(stage);
  server.stored.plan.maxSeatsPerOrder = 9;
  const retry = await saveDraft(
    { ...opened, pending: [{ zones, mode: "single" }] },
    [{ ...zones[0], name: "Pit" }, zones[1]],
    "section",
    false,
  );
  expect(retry.error).toBe("");
  expect(server.stored.plan.layoutJson!.nodes).toContainEqual(stage);
  expect(server.stored.plan.maxSeatsPerOrder).toBe(9);
});
it("gives up in time on saves that could have ended in endless ways", async () => {
  const sections = Array.from({ length: 30 }, (_, i) => ({
    ...a,
    id: "z" + i,
    displayOrder: i,
  }));
  const server = venue(sections);
  const opened = read(server);
  const zones = restore(opened);
  const pending = Array.from({ length: 8 }, (_, n) => ({
    zones: zones.map((z) => ({ ...z, name: z.id + " " + n })),
    mode: "single" as const,
  }));
  server.stored.sections[0].name = "Theirs";
  const retry = await saveDraft({ ...opened, pending }, zones, "single", false);
  expect(retry.error).toContain("reload");
  expect(server.writes).toEqual([]);
});
it("accepts a zone that our own lost saves moved and then moved back", async () => {
  const server = venue([floor, terrace]);
  const opened = read(server);
  const there = restore(opened).reverse();
  const back = restore(opened);
  // Both saves stop before the layout, so the zones alone tell what happened.
  server.stopAfter(2);
  await saveDraft(opened, there, "single", false);
  const pending = [there, back].map((zones) => ({
    zones,
    mode: "single" as const,
  }));
  server.stopAfter(1);
  await saveDraft(
    { ...opened, pending: pending.slice(0, 1) },
    back,
    "single",
    false,
  );
  server.stopAfter(Infinity);
  const retry = await saveDraft({ ...opened, pending }, back, "single", false);
  expect(retry.error).toBe("");
  expect(names(server)).toEqual(["Floor", "Terrace"]);
});

// Zones copied from a venue template can share one creation time, and the server
// then lists those with the same display order by ID. The first save stops after
// one order write, which leaves two zones level.
describe("zones created at the same time", () => {
  async function interrupted() {
    const createdAt = "2026-01-05T10:00:00.123456Z";
    const server = venue([
      { ...floor, id: "f", createdAt },
      { ...terrace, id: "b", createdAt },
    ]);
    const opened = read(server);
    const first = restore(opened).reverse();
    server.stopAfter(1);
    await saveDraft(opened, first, "single", false);
    server.stopAfter(Infinity);
    const second = [
      { ...first[0], box: { ...first[0].box, y: 300 } },
      first[1],
    ];
    const pending = [{ zones: first, mode: "single" as const }];
    await saveDraft({ ...opened, pending }, second, "single", false);
    pending.push({ zones: second, mode: "single" });
    const now = [{ ...second[0], name: "Roof" }, second[1]];
    return { server, saved: { ...opened, pending }, now };
  }
  it("recovers two lost saves", async () => {
    const { server, saved, now } = await interrupted();
    expect(names(server)).toEqual(["Terrace", "Floor"]);
    const retry = await saveDraft(saved, now, "single", false);
    expect(retry.error).toBe("");
    expect(shown(restore(read(server)))).toEqual(shown(now));
  });
  it("refuses to undo someone else's order", async () => {
    const { server, saved, now } = await interrupted();
    const other = read(server);
    const theirs = restore(other).reverse();
    expect((await saveDraft(other, theirs, "single", false)).error).toBe("");
    const before = server.writes.length;
    const retry = await saveDraft(saved, now, "single", false);
    expect(retry.error).toContain("reload");
    expect(server.writes).toHaveLength(before);
    expect(names(server)).toEqual(["Floor", "Terrace"]);
  });
});

it("reports the actual standing capacity protected by reservations", async () => {
  const live = { ...plan, status: "active", assignmentMode: "auto", pricingMode: "section" } as SeatingPlan;
  const floor = { ...a, type: "ga", rowCount: 1, price: "10" } as Section;
  const snapshot = { plan: live, sections: [floor] };
  api.mockReset().mockResolvedValueOnce(live).mockResolvedValueOnce({ sections: [floor] })
    .mockResolvedValueOnce({ ...floor, columnCount: 6 }).mockResolvedValueOnce(live);
  const zones = restore(snapshot);
  zones[0].columnCount = 2;
  const result = await saveDraft(snapshot, zones, "section", false);
  expect(result.error).toBe("");
  expect(JSON.parse(String(api.mock.calls[2][1]?.body))).toEqual({ columnCount: 2 });
  expect(result.zones[0].columnCount).toBe(6);
  expect(result.notice).toMatch(/Capacity is now 6.*reserved/);
});
