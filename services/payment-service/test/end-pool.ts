import type { Socket } from 'node:net';
import type { Pool, PoolClient } from 'pg';

type Connected = PoolClient & { connection: { stream: Socket } };

/**
 * Ends a pool and waits for its connections to close. `pool.end()` alone
 * resolves while they are still open, and stopping the Postgres container then
 * makes the server terminate them, which surfaces as an uncaught 57P01.
 *
 * It watches sockets rather than counting pool events: a connection that is
 * still opening would be counted twice, and one that fails to open never emits
 * `remove`. `_clients` is pg-pool's own list, the only one that has those.
 *
 * `end` is whatever ends the pool, such as closing the application that owns it.
 */
export async function endPool(
  pool: Pool,
  end: () => Promise<unknown> = () => pool.end(),
): Promise<void> {
  const { _clients } = pool as unknown as { _clients: Connected[] };
  const sockets = new Set(_clients.map((client) => client.connection.stream));
  pool.on('connect', (client) => sockets.add((client as Connected).connection.stream));
  await end();
  const open = [...sockets].filter((socket) => !socket.closed);
  await Promise.all(open.map((socket) => new Promise((resolve) => socket.once('close', resolve))));
}
