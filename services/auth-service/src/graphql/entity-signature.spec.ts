import { createHmac } from 'crypto';
import { Global, INestApplication, Module } from '@nestjs/common';
import { ConfigModule } from '@nestjs/config';
import { Test } from '@nestjs/testing';
import { Logger } from 'nestjs-pino';
import {
  afterAll,
  beforeAll,
  beforeEach,
  describe,
  expect,
  it,
  vi,
} from 'vitest';
import { GlobalExceptionFilter } from '../common/filters/global-exception.filter';
import { AuthModule } from '../modules/auth/auth.module';
import { AuthService } from '../modules/auth/auth.service';
import { RefreshTokenService } from '../modules/auth/refresh-token.service';
import { UsersModule } from '../modules/users/users.module';
import { UsersRepository } from '../modules/users/users.repository';
import { AuthGraphQLModule } from './graphql.module';

const KEY = 'test-signing-key-at-least-32-characters';

const users = [
  { id: 'buyer', email: 'buyer@example.com' },
  { id: 'organizer', email: 'organizer@example.com' },
];
const findById = (id: string) =>
  Promise.resolve(users.find((user) => user.id === id) ?? null);
const usersRepository = { findById: vi.fn(findById) };

/** Stands in for the database and Redis; everything GraphQL is the real module. */
@Module({
  providers: [{ provide: UsersRepository, useValue: usersRepository }],
  exports: [UsersRepository],
})
class StubUsersModule {}

@Module({
  providers: [
    { provide: AuthService, useValue: {} },
    { provide: RefreshTokenService, useValue: {} },
  ],
  exports: [AuthService, RefreshTokenService],
})
class StubAuthModule {}

const logger = { error: vi.fn() };

/** The app's logger module is global too. */
@Global()
@Module({
  providers: [{ provide: Logger, useValue: logger }],
  exports: [Logger],
})
class StubLoggerModule {}

function signature(userId: string, { key = KEY, minutesAgo = 0 } = {}): string {
  const minute = Math.floor(Date.now() / 60_000) - minutesAgo;
  return createHmac('sha256', key)
    .update(`${userId}|${minute}`)
    .digest('base64');
}

const REFUSED_SIGNATURES: [string, () => string | undefined][] = [
  ['no signature', () => undefined],
  [
    'a signature made with another key',
    () => signature('buyer', { key: 'x'.repeat(32) }),
  ],
  ['an expired signature', () => signature('buyer', { minutesAgo: 2 })],
  ["another user's signature", () => signature('organizer')],
];

const lookup = (ids: string[], selection = 'id email') => {
  const representations = ids
    .map((id) => `{ __typename: "User", id: "${id}" }`)
    .join(', ');
  return `{ _entities(representations: [${representations}]) { ... on User { ${selection} } } }`;
};
const CURRENT_USER = '{ currentUser { id email } }';

describe('signature check on GraphQL lookups of users', () => {
  let app: INestApplication;
  let url: string;

  beforeAll(async () => {
    vi.stubEnv('X_USER_ID_SIGNING_KEY', KEY);
    const moduleRef = await Test.createTestingModule({
      imports: [
        ConfigModule.forRoot({ isGlobal: true, ignoreEnvFile: true }),
        StubLoggerModule,
        AuthGraphQLModule,
      ],
    })
      .overrideModule(UsersModule)
      .useModule(StubUsersModule)
      .overrideModule(AuthModule)
      .useModule(StubAuthModule)
      .compile();
    app = moduleRef.createNestApplication({ logger: false });
    // As main.ts does, so errors have the shape callers see.
    app.useGlobalFilters(
      new GlobalExceptionFilter(logger as unknown as Logger),
    );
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

  it.each(REFUSED_SIGNATURES)(
    'refuses %s as the currentUser query does',
    async (_case, sign) => {
      const guarded = await ask(CURRENT_USER, 'buyer', sign());
      const result = await ask(lookup(['buyer']), 'buyer', sign());

      expect(guarded.errors?.[0]?.message).toBe(
        'Invalid user identity signature',
      );
      expect(kind(result)).toEqual(kind(guarded));
      expect(result.data).toEqual({ _entities: [null] });
      expect(usersRepository.findById).not.toHaveBeenCalled();
    },
  );

  it('returns the caller their email and hides everyone else’s', async () => {
    const result = await ask(
      lookup(['buyer', 'organizer', 'missing']),
      'buyer',
      signature('buyer'),
    );

    expect(result).toEqual({
      data: {
        _entities: [
          { id: 'buyer', email: 'buyer@example.com' },
          { id: 'organizer', email: null },
          null,
        ],
      },
    });
  });

  it('accepts a signature from the previous minute', async () => {
    const result = await ask(
      lookup(['buyer']),
      'buyer',
      signature('buyer', { minutesAgo: 1 }),
    );

    expect(result.errors).toBeUndefined();
  });

  it('resolves a caller with no user id without any email', async () => {
    expect(await ask(lookup(['buyer']))).toEqual({
      data: { _entities: [{ id: 'buyer', email: null }] },
    });
  });

  describe('an unexpected error', () => {
    const sqlError = new Error(
      'Failed query: select "id", "email" from "users" where "users"."id" = $1\nparams: broken',
    );
    const fail = () => Promise.reject(sqlError);

    it('is reported as the currentUser query reports it, and logged', async () => {
      usersRepository.findById.mockImplementationOnce(fail);
      const guarded = await ask(CURRENT_USER, 'buyer', signature('buyer'));
      usersRepository.findById.mockImplementationOnce(fail);
      const result = await ask(lookup(['buyer']), 'buyer', signature('buyer'));

      expect(guarded.errors?.[0]?.message).toBe('An unexpected error occurred');
      expect(kind(result)).toEqual(kind(guarded));
      expect(JSON.stringify(result)).not.toMatch(/Failed query|select|params/);
      expect(logger.error).toHaveBeenCalledTimes(2);
      expect(logger.error.mock.calls[1]).toEqual(logger.error.mock.calls[0]);
      expect(logger.error.mock.calls[1]?.[0]).toEqual({ err: sqlError });
    });

    it('in one reference leaves the others in the request alone', async () => {
      usersRepository.findById.mockImplementation((id) =>
        id === 'broken' ? fail() : findById(id),
      );

      const result = await ask(
        lookup(['broken', 'buyer']),
        'buyer',
        signature('buyer'),
      );
      usersRepository.findById.mockImplementation(findById);

      expect(result.data).toEqual({
        _entities: [null, { id: 'buyer', email: 'buyer@example.com' }],
      });
      expect(result.errors).toHaveLength(1);
      expect(result.errors?.[0]?.message).toBe('An unexpected error occurred');
    });
  });
});
