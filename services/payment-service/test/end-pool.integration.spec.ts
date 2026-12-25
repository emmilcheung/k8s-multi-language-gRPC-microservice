/**
 * The teardown helper, against a stand-in for Postgres that only completes the
 * startup handshake.
 */
import { afterEach, describe, expect, it } from 'vitest';
import { createServer, type AddressInfo, type Server, type Socket } from 'node:net';
import { Pool } from 'pg';
import { endPool } from './end-pool';

const AUTHENTICATION_OK = [0x52, 0, 0, 0, 8, 0, 0, 0, 0];
const READY_FOR_QUERY = [0x5a, 0, 0, 0, 5, 0x49];

let server: Server | undefined;

afterEach(() => {
  server?.close();
  server = undefined;
});

async function listen(onConnection: (socket: Socket) => void): Promise<number> {
  server = createServer(onConnection);
  await new Promise<void>((resolve) => server!.listen(0, '127.0.0.1', resolve));
  return (server.address() as AddressInfo).port;
}

function poolOn(port: number): Pool {
  return new Pool({ host: '127.0.0.1', port, user: 'u', database: 'd' });
}

describe('endPool', () => {
  it('endPool should resolve when a connection is still opening', async () => {
    let closed = false;
    const port = await listen((socket) => {
      socket.once('data', () => {
        socket.write(Buffer.from([...AUTHENTICATION_OK, ...READY_FOR_QUERY]));
      });
      socket.on('close', () => (closed = true));
    });
    const pool = poolOn(port);
    const connecting = pool.connect().then((client) => client.release());

    await endPool(pool);
    await connecting;

    expect(pool.totalCount).toBe(0);
    await expect.poll(() => closed).toBe(true);
  });

  it('endPool should resolve when a connection fails to open', async () => {
    const port = await listen((socket) => socket.destroy());
    const pool = poolOn(port);
    const connecting = expect(pool.connect()).rejects.toThrow();

    await endPool(pool);

    await connecting;
  });
});
