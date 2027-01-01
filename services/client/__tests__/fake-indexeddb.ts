/** The little of IndexedDB the claim uses. Transactions take turns, as real ones do. */
export function fakeIndexedDB() {
  const rows = new Map<string, unknown>();
  let turn = Promise.resolve();
  const database = {
    createObjectStore: () => {},
    close: () => {},
    transaction: () => {
      const steps: (() => void)[] = [];
      const transaction = {
        oncomplete: null as null | (() => void),
        onabort: null,
        objectStore: () => ({
          get: (key: string) => {
            const request = { result: undefined as unknown, onsuccess: null as null | (() => void) };
            steps.push(() => {
              request.result = rows.get(key);
              request.onsuccess?.();
            });
            return request;
          },
          put: (value: unknown, key: string) => void steps.push(() => rows.set(key, value)),
          delete: (key: string) => void steps.push(() => rows.delete(key)),
        }),
      };
      turn = turn.then(() => {
        while (steps.length) steps.shift()!();
        transaction.oncomplete?.();
      });
      return transaction;
    },
  };
  return {
    open: () => {
      const request = {
        result: database,
        onupgradeneeded: null as null | (() => void),
        onsuccess: null as null | (() => void),
        onerror: null,
      };
      void Promise.resolve().then(() => {
        request.onupgradeneeded?.();
        request.onsuccess?.();
      });
      return request;
    },
  };
}
