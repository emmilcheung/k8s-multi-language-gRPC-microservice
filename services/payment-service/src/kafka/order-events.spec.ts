import { describe, expect, it } from 'vitest';
import { orderCreatedSchema, orderUnfulfillableSchema } from './order-events';

// As order-service writes them: UUID.toString() and OffsetDateTime.toString().
const orderId = '3f8b0c1e-9a4d-4c7b-8f21-5d6e7a8b9c0d';
const userId = 'A1B2C3D4-0000-4000-8000-1234567890AB';

describe('order event schemas', () => {
  // OffsetDateTime.toString() drops zero seconds and writes 0, 3, 6 or 9
  // fraction digits.
  it.each([
    '2026-12-25T10:15Z',
    '2026-12-25T10:15+08:00',
    '2026-12-25T10:15:30Z',
    '2026-12-25T18:15:30+08:00',
    '2026-12-25T06:45:30-03:30',
    '2026-12-25T10:15:30.100Z',
    '2026-12-25T10:15:30.123456Z',
    '2026-12-25T15:07:25.886821+08:00',
    '2026-12-25T10:15:00.000000001Z',
    '2028-02-29T23:59:30.123456789+05:45',
  ])('order.created should be accepted when expiresAt is %s', (expiresAt) => {
    const data = { orderId, userId, amount: 2500, expiresAt };

    expect(orderCreatedSchema.parse({ data }).data).toEqual(data);
  });

  it('order.created should be accepted without an amount, as order-service sends it', () => {
    const data = { orderId, userId, seatIds: null, ticketPrice: 50.0, quantity: 2 };

    expect(orderCreatedSchema.parse({ data }).data).toEqual({ orderId, userId });
  });

  it.each(['ORDER_CANCELLED', 'RESERVATION_RELEASED'])(
    'unfulfillable should be accepted when the reason is %s',
    (reason) => {
      const data = { orderId, reason };

      expect(orderUnfulfillableSchema.parse({ data: { ...data, userId } }).data).toEqual(data);
    },
  );

  it.each([
    ['orderId', 'abc'],
    ['orderId', { private: 'x' }],
    ['userId', 'abc'],
    ['amount', '100'],
    ['amount', null],
    ['amount', 0],
    ['amount', 1.5],
    ['amount', -1],
    ['amount', 2 ** 31],
    ['currency', 'zzz'],
    ['currency', { private: 'x' }],
    ['currency', '\u017fek'],
    ['expiresAt', 'expires-9999'],
    ['expiresAt', 'card 4242'],
    ['expiresAt', '2099-02-30T00:00:00Z'],
    ['expiresAt', '2099-01-01T00:00:00'],
    ['expiresAt', '2099-01-01'],
    ['expiresAt', 'soon'],
    ['expiresAt', ''],
    ['expiresAt', null],
  ])('order.created should be rejected when %s is %j', (field, value) => {
    const data = { orderId, userId, amount: 2500, [field]: value };

    expect(orderCreatedSchema.safeParse({ data }).success).toBe(false);
  });

  it.each(['free text', 'lower_case', { private: 'x' }])(
    'unfulfillable should be rejected when the reason is %j',
    (reason) => {
      expect(orderUnfulfillableSchema.safeParse({ data: { orderId, reason } }).success).toBe(false);
    },
  );
});
