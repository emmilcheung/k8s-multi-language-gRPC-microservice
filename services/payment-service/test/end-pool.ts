import type { Pool } from 'pg';

/**
 * Ends a pool and waits for its connections to close. `pool.end()` alone
 * resolves while they are still open, and stopping the Postgres container then
 * makes the server terminate them, which surfaces as an uncaught 57P01.
 *
 * `end` is whatever ends the pool, such as closing the application that owns it.
 */
export async function endPool(
  pool: Pool,
  end: () => Promise<unknown> = () => pool.end(),
): Promise<void> {
  let open = pool.totalCount;
  let ending = false;
  let allClosed = () => {};
  const closed = new Promise<void>((resolve) => (allClosed = resolve));
  const settle = () => {
    if (ending && open === 0) allClosed();
  };
  pool.on('connect', () => open++);
  pool.on('remove', () => {
    open--;
    settle();
  });
  await end();
  ending = true;
  settle();
  await closed;
}
