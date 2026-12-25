import { randomUUID } from 'node:crypto';
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest';
import { ConfigService } from '@nestjs/config';
import { PinoLogger } from 'nestjs-pino';
import { type EachBatchPayload, type Producer } from 'kafkajs';
import { OrdersConsumer } from './orders.consumer';
import { OrdersConsumerStatus } from './consumer-status';
import { type PaymentsService } from '../modules/payments/payments.service';

const never = () => new Promise<never>(() => undefined);

function makeBatch(value: string) {
  const resolveOffset = vi.fn();
  const payload = {
    batch: {
      topic: 'orders.order.created',
      partition: 0,
      messages: [{ key: null, value: Buffer.from(value), offset: '7', headers: {} }],
    },
    isRunning: () => true,
    isStale: () => false,
    heartbeat: vi.fn().mockResolvedValue(undefined),
    resolveOffset,
    pause: vi.fn(),
  };
  return { payload: payload as unknown as EachBatchPayload, resolveOffset };
}

function makeConsumer(processOrderCreatedEvent: () => Promise<void>, send: () => Promise<unknown>) {
  const consumer = new OrdersConsumer(
    { info: vi.fn(), warn: vi.fn(), error: vi.fn() } as unknown as PinoLogger,
    {} as ConfigService,
    { processOrderCreatedEvent } as unknown as PaymentsService,
    new OrdersConsumerStatus(),
  );
  const internals = consumer as unknown as {
    producer: Producer;
    handleBatch(payload: EachBatchPayload): Promise<void>;
  };
  internals.producer = { send, disconnect: never } as unknown as Producer;
  return { consumer, handle: (p: EachBatchPayload) => internals.handleBatch(p) };
}

describe('OrdersConsumer shutdown', () => {
  beforeEach(() => {
    vi.useFakeTimers();
  });
  afterEach(() => {
    vi.useRealTimers();
  });

  it('should not commit a record whose .dlq send it gave up', async () => {
    const { consumer, handle } = makeConsumer(vi.fn(), never);
    const { payload, resolveOffset } = makeBatch('not json');
    const batch = handle(payload);
    await vi.advanceTimersByTimeAsync(60_000);

    const destroyed = consumer.onModuleDestroy();
    await vi.advanceTimersByTimeAsync(10_000);

    await Promise.all([batch, destroyed]);
    expect(resolveOffset).not.toHaveBeenCalled();
  });

  it('should wait past the Kafka limits for the record in progress', async () => {
    let finish!: () => void;
    const work = new Promise<void>((resolve) => (finish = resolve));
    const { consumer, handle } = makeConsumer(() => work, never);
    const { payload, resolveOffset } = makeBatch(
      JSON.stringify({ data: { orderId: randomUUID(), userId: randomUUID(), amount: 100 } }),
    );
    const batch = handle(payload);
    await vi.advanceTimersByTimeAsync(0);

    const destroyed = vi.fn();
    const destroy = consumer.onModuleDestroy().then(destroyed);
    await vi.advanceTimersByTimeAsync(20_000);
    expect(destroyed).not.toHaveBeenCalled();

    finish();
    await vi.advanceTimersByTimeAsync(10_000);
    await Promise.all([batch, destroy]);
    expect(resolveOffset).toHaveBeenCalledWith('7');
  });
});
