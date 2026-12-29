/** Stands for a field that the reply leaves out. */
export const MISSING = Symbol("missing");

/** A copy of a reply with one field left out or replaced. The path is like "sections.1.price". */
export function spoil<T>(reply: T, path: string, value: unknown): T {
  const copy = structuredClone(reply);
  const keys = path.split(".");
  const last = keys.pop()!;
  const parent = keys.reduce((node, key) => {
    if (!(key in node)) throw new Error(`No ${path} in this reply`);
    return node[key] as Record<string, unknown>;
  }, copy as Record<string, unknown>);
  if (!(last in parent)) throw new Error(`No ${path} in this reply`);
  if (value === MISSING) delete parent[last];
  else parent[last] = value;
  return copy;
}

/** Each field left out, of the wrong type and null, as [path, what is sent, value]. */
export const spoiled = (fields: Record<string, unknown>) => Object.entries(fields).flatMap(
  ([path, wrong]): Array<[string, string, unknown]> => [
    [path, "missing", MISSING], [path, JSON.stringify(wrong), wrong], [path, "null", null],
  ]);
