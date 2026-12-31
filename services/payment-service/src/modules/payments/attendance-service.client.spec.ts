import { ServiceUnavailableException } from '@nestjs/common';
import { ConfigService } from '@nestjs/config';
import { createServer, type IncomingHttpHeaders, type ServerResponse } from 'node:http';
import type { AddressInfo } from 'node:net';
import { setFlagsFromString } from 'node:v8';
import { runInNewContext } from 'node:vm';
import { PinoLogger } from 'nestjs-pino';
import { afterEach, describe, expect, it, vi } from 'vitest';
import { AttendanceServiceClient } from './attendance-service.client';

const ORDER_ID = '11111111-1111-4111-8111-111111111111';
const USER_ID = '22222222-2222-4222-8222-222222222222';
const UNAVAILABLE = {
  status: 503,
  response: { error: { code: 'PASS_CHECK_UNAVAILABLE' } },
};

const servers: ReturnType<typeof createServer>[] = [];

afterEach(async () => {
  await Promise.all(
    servers.splice(0).map(
      (server) =>
        new Promise((resolve) => {
          server.closeAllConnections();
          server.close(resolve);
        }),
    ),
  );
});

/** Starts a stand-in attendance-service and returns a client pointed at it. */
async function clientFor(
  respond: (res: ServerResponse) => void,
  seen: { url?: string; headers?: IncomingHttpHeaders } = {},
) {
  const server = createServer((req, res) => {
    seen.url = req.url;
    seen.headers = req.headers;
    respond(res);
  });
  servers.push(server);
  await new Promise<void>((resolve) => server.listen(0, '127.0.0.1', resolve));
  return clientAt(`http://127.0.0.1:${(server.address() as AddressInfo).port}`);
}

function clientAt(url: string, timeoutMs = 200) {
  const config = {
    getOrThrow: vi.fn().mockReturnValue(url),
    get: vi.fn().mockReturnValue(timeoutMs),
  };
  const logger = { warn: vi.fn() };
  return new AttendanceServiceClient(
    logger as unknown as PinoLogger,
    config as unknown as ConfigService,
  );
}

function reply(status: number, body: string) {
  return (res: ServerResponse) => {
    res.writeHead(status, { 'Content-Type': 'application/json' });
    res.end(body);
  };
}

describe('AttendanceServiceClient.hasUsedPass', () => {
  it.each([true, false])(
    'hasUsedPass should return %s when attendance-service says so',
    async (passUsed) => {
      const seen: { url?: string; headers?: IncomingHttpHeaders } = {};
      const client = await clientFor(
        reply(200, JSON.stringify({ orderId: ORDER_ID, passUsed })),
        seen,
      );

      await expect(client.hasUsedPass(ORDER_ID, USER_ID, 'sig-1')).resolves.toBe(passUsed);

      expect(seen.url).toBe(`/internal/orders/${ORDER_ID}/pass-usage`);
      expect(seen.headers).toMatchObject({ 'x-user-id': USER_ID, 'x-user-id-sig': 'sig-1' });
    },
  );

  it.each([
    ['is not JSON', reply(200, '<html>ok</html>')],
    ['has no answer', reply(200, JSON.stringify({ orderId: ORDER_ID }))],
    ['is not a boolean', reply(200, JSON.stringify({ orderId: ORDER_ID, passUsed: 'false' }))],
    ['is about another order', reply(200, JSON.stringify({ orderId: USER_ID, passUsed: false }))],
    ['is a 401', reply(401, '{}')],
    ['is a 404', reply(404, '{}')],
    ['is a 500', reply(500, JSON.stringify({ orderId: ORDER_ID, passUsed: false }))],
  ])('hasUsedPass should fail when the reply %s', async (_, respond) => {
    const client = await clientFor(respond);

    await expect(client.hasUsedPass(ORDER_ID, USER_ID)).rejects.toMatchObject(UNAVAILABLE);
  });

  it('hasUsedPass should fail when attendance-service is too slow', async () => {
    const client = await clientFor(() => {});

    await expect(client.hasUsedPass(ORDER_ID, USER_ID)).rejects.toMatchObject(UNAVAILABLE);
  });

  // Garbage collection is what detached AbortSignal.timeout from the body.
  it.each<[string, (res: ServerResponse) => void]>([
    ['stalls', () => undefined],
    [
      'drips',
      (res) => {
        const drip = setInterval(() => res.write(' '), 20);
        res.on('close', () => clearInterval(drip));
      },
    ],
    [
      'completes late',
      (res) => {
        const late = setTimeout(() => res.end(`"${ORDER_ID}","passUsed":false}`), 1_000);
        res.on('close', () => clearTimeout(late));
      },
    ],
  ])(
    'hasUsedPass should give up at its limit when the body %s after garbage collection',
    async (_, rest) => {
      setFlagsFromString('--expose-gc');
      const collectGarbage = runInNewContext('gc') as () => void;
      let hungUp: () => void;
      const connectionClosed = new Promise<void>((resolve) => (hungUp = resolve));
      const client = await clientFor((res) => {
        res.writeHead(200, { 'Content-Type': 'application/json' });
        res.write('{"orderId":');
        res.on('close', () => hungUp());
        rest(res);
      });
      const collecting = setInterval(collectGarbage, 20);

      try {
        await expect(client.hasUsedPass(ORDER_ID, USER_ID)).rejects.toMatchObject(UNAVAILABLE);
        await connectionClosed;
      } finally {
        clearInterval(collecting);
      }
    },
    3_000,
  );

  it('hasUsedPass should refuse an answer that is read after the limit', async () => {
    const client = await clientFor(
      reply(200, JSON.stringify({ orderId: ORDER_ID, passUsed: false })),
    );
    // The process is busy past the limit, so the overdue timer has not run yet.
    const now = vi.spyOn(performance, 'now').mockReturnValueOnce(0).mockReturnValue(10_000);

    try {
      await expect(client.hasUsedPass(ORDER_ID, USER_ID)).rejects.toMatchObject(UNAVAILABLE);
    } finally {
      now.mockRestore();
    }
  });

  it('hasUsedPass should fail when attendance-service is down', async () => {
    // Port 1 refuses connections.
    const client = clientAt('http://127.0.0.1:1');

    await expect(client.hasUsedPass(ORDER_ID, USER_ID)).rejects.toThrow(
      ServiceUnavailableException,
    );
  });
});
