import { createHmac } from 'crypto';
import { Global, INestApplication, Module, NotFoundException } from '@nestjs/common';
import { ConfigModule } from '@nestjs/config';
import { Test } from '@nestjs/testing';
import { Logger } from 'nestjs-pino';
import { afterAll, beforeAll, beforeEach, describe, expect, it, vi } from 'vitest';
import { GlobalExceptionFilter } from '../common/filters/global-exception.filter';
import { PaymentsModule } from '../modules/payments/payments.module';
import { PaymentsService } from '../modules/payments/payments.service';
import { PaymentGraphQLModule } from './graphql.module';

const KEY = 'test-signing-key-at-least-32-characters';

const payment = {
  id: 'pay-1',
  orderId: 'ord-1',
  userId: 'buyer',
  amount: 5000,
  currency: 'usd',
  status: 'completed',
  createdAt: new Date('2027-01-01T00:00:00Z'),
};
const savedCard = {
  id: 'pm-1',
  brand: 'visa',
  last4: '4242',
  expMonth: 1,
  expYear: 2030,
  isDefault: true,
};

const find = (matches: boolean) => {
  if (!matches) throw new NotFoundException();
  return Promise.resolve(payment);
};
const paymentsService = {
  findById: vi.fn((id: string) => find(id === payment.id)),
  findByOrderId: vi.fn((orderId: string) => find(orderId === payment.orderId)),
  listSavedPaymentMethods: vi.fn(() => Promise.resolve([savedCard])),
};

/** Stands in for the database and Stripe; everything GraphQL is the real module. */
@Module({
  providers: [{ provide: PaymentsService, useValue: paymentsService }],
  exports: [PaymentsService],
})
class StubPaymentsModule {}

const logger = { error: vi.fn() };

/** The app's logger module is global too. */
@Global()
@Module({ providers: [{ provide: Logger, useValue: logger }], exports: [Logger] })
class StubLoggerModule {}

function signature(userId: string, { key = KEY, minutesAgo = 0 } = {}): string {
  const minute = Math.floor(Date.now() / 60_000) - minutesAgo;
  return createHmac('sha256', key).update(`${userId}|${minute}`).digest('base64');
}

const REFUSED_SIGNATURES: [string, () => string | undefined][] = [
  ['no signature', () => undefined],
  ['a signature made with another key', () => signature('buyer', { key: 'x'.repeat(32) })],
  ['an expired signature', () => signature('buyer', { minutesAgo: 2 })],
  ["another user's signature", () => signature('someone-else')],
];

const reference = (typename: string, key: string, selection: string) =>
  `{ _entities(representations: [{ __typename: "${typename}", ${key} }]) { ... on ${typename} { ${selection} } } }`;

const LOOKUPS = {
  'Payment by id': reference('Payment', 'id: "pay-1"', 'orderId status'),
  'Payment by orderId': reference('Payment', 'orderId: "ord-1"', 'orderId status'),
  'User.paymentMethods': reference('User', 'id: "buyer"', 'paymentMethods { last4 }'),
};

describe('signature check on GraphQL lookups of payment data', () => {
  let app: INestApplication;
  let url: string;

  beforeAll(async () => {
    vi.stubEnv('X_USER_ID_SIGNING_KEY', KEY);
    const moduleRef = await Test.createTestingModule({
      imports: [
        ConfigModule.forRoot({ isGlobal: true, ignoreEnvFile: true }),
        StubLoggerModule,
        PaymentGraphQLModule,
      ],
    })
      .overrideModule(PaymentsModule)
      .useModule(StubPaymentsModule)
      .compile();
    app = moduleRef.createNestApplication({ logger: false });
    // As main.ts does, so errors have the shape callers see.
    app.useGlobalFilters(new GlobalExceptionFilter(logger as unknown as Logger));
    await app.listen(0, '127.0.0.1');
    url = `${await app.getUrl()}/graphql`;
  });

  afterAll(async () => {
    await app.close();
    vi.unstubAllEnvs();
  });

  beforeEach(() => vi.clearAllMocks());

  async function ask(query: string, userId?: string, sig?: string) {
    const response = await fetch(url, {
      method: 'POST',
      headers: {
        'content-type': 'application/json',
        ...(userId ? { 'x-user-id': userId } : {}),
        ...(sig ? { 'x-user-id-sig': sig } : {}),
      },
      body: JSON.stringify({ query }),
    });
    return (await response.json()) as {
      data?: Record<string, unknown> | null;
      errors?: { message: string; extensions: Record<string, unknown> }[];
    };
  }

  const kind = (result: Awaited<ReturnType<typeof ask>>) =>
    result.errors?.map(({ message, extensions: { code, statusCode } }) => ({
      message,
      code,
      statusCode,
    }));

  describe.each(Object.entries(LOOKUPS))('%s', (_name, query) => {
    it.each(REFUSED_SIGNATURES)('refuses %s as the payment query does', async (_case, sign) => {
      const guarded = await ask('{ payment(id: "pay-1") { orderId } }', 'buyer', sign());
      const result = await ask(query, 'buyer', sign());

      expect(guarded.errors?.[0]?.message).toBe('Invalid user identity signature');
      expect(kind(result)).toEqual(kind(guarded));
      expect(JSON.stringify(result.data)).not.toMatch(/ord-1|4242/);
      expect(paymentsService.findById).not.toHaveBeenCalled();
      expect(paymentsService.findByOrderId).not.toHaveBeenCalled();
      expect(paymentsService.listSavedPaymentMethods).not.toHaveBeenCalled();
    });
  });

  it.each(['Payment by id', 'Payment by orderId'] as const)(
    '%s returns the caller their payment',
    async (name) => {
      const result = await ask(LOOKUPS[name], 'buyer', signature('buyer'));

      expect(result).toEqual({ data: { _entities: [{ orderId: 'ord-1', status: 'CAPTURED' }] } });
    },
  );

  it('User.paymentMethods returns the caller their saved cards', async () => {
    const result = await ask(LOOKUPS['User.paymentMethods'], 'buyer', signature('buyer'));

    expect(result).toEqual({ data: { _entities: [{ paymentMethods: [{ last4: '4242' }] }] } });
  });

  it.each([
    ["another user's payment", 'id: "pay-1"', 'someone-else'],
    ["another user's order", 'orderId: "ord-1"', 'someone-else'],
    ['an id that has no payment', 'id: "missing"', 'buyer'],
    ['an order that has no payment', 'orderId: "missing"', 'buyer'],
  ])('a reference to %s resolves to null', async (_case, key, userId) => {
    const result = await ask(reference('Payment', key, 'orderId'), userId, signature(userId));

    expect(result).toEqual({ data: { _entities: [null] } });
  });

  it('returns nothing to a caller with no user id', async () => {
    expect(await ask(LOOKUPS['Payment by orderId'])).toEqual({ data: { _entities: [null] } });
    expect(await ask(LOOKUPS['User.paymentMethods'])).toEqual({
      data: { _entities: [{ paymentMethods: [] }] },
    });
    expect(paymentsService.listSavedPaymentMethods).not.toHaveBeenCalled();
  });

  describe('an unexpected error', () => {
    const sqlError = new Error(
      'Failed query: select "id", "user_id" from "payments" where "payments"."id" = $1\nparams: broken',
    );
    const fail = () => Promise.reject(sqlError);

    it.each([
      ['Payment by id', () => paymentsService.findById, LOOKUPS['Payment by id']],
      ['Payment by orderId', () => paymentsService.findByOrderId, LOOKUPS['Payment by orderId']],
      [
        'User.paymentMethods',
        () => paymentsService.listSavedPaymentMethods,
        LOOKUPS['User.paymentMethods'],
      ],
    ])('in %s is reported as the payment query reports it', async (_name, method, query) => {
      paymentsService.findById.mockImplementationOnce(fail);
      const guarded = await ask(
        '{ payment(id: "pay-1") { orderId } }',
        'buyer',
        signature('buyer'),
      );
      method().mockImplementationOnce(fail);
      const result = await ask(query, 'buyer', signature('buyer'));

      expect(guarded.errors?.[0]?.message).toBe('An unexpected error occurred');
      expect(kind(result)).toEqual(kind(guarded));
      expect(JSON.stringify(result)).not.toMatch(/Failed query|select|params/);
      expect(logger.error).toHaveBeenCalledTimes(2);
      expect(logger.error.mock.calls[1]).toEqual(logger.error.mock.calls[0]);
      expect(logger.error.mock.calls[1]?.[0]).toEqual({ err: sqlError });
    });

    it('in one reference leaves the others in the request alone', async () => {
      paymentsService.findById.mockImplementationOnce(fail);

      const result = await ask(
        '{ _entities(representations: [{ __typename: "Payment", id: "broken" }, { __typename: "Payment", id: "pay-1" }]) { ... on Payment { orderId } } }',
        'buyer',
        signature('buyer'),
      );

      expect(result.data).toEqual({ _entities: [null, { orderId: 'ord-1' }] });
      expect(result.errors).toHaveLength(1);
      expect(result.errors?.[0]?.message).toBe('An unexpected error occurred');
    });
  });
});
