import { createHmac } from "crypto";
import { Global, INestApplication, Module } from "@nestjs/common";
import { ConfigModule } from "@nestjs/config";
import { Test } from "@nestjs/testing";
import DataLoader from "dataloader";
import { Logger } from "nestjs-pino";
import {
  afterAll,
  beforeAll,
  beforeEach,
  describe,
  expect,
  it,
  vi,
} from "vitest";
import { GlobalExceptionFilter } from "../common/filters/global-exception.filter";
import { DRIZZLE_DB } from "../database/database.module";
import { AccountsModule } from "../modules/accounts/accounts.module";
import { AccountsService } from "../modules/accounts/accounts.service";
import { PermissionsService } from "../modules/accounts/permissions.service";
import { VenueClaimsService } from "../modules/accounts/venue-claims.service";
import { UserSettingsRepository } from "../modules/user-settings/user-settings.repository";
import { UserGraphQLModule } from "./graphql.module";

const KEY = "test-signing-key-at-least-32-characters";

const repository = {
  getOrCreateProfile: vi.fn((userId: string) =>
    Promise.resolve({ displayName: `${userId} name` }),
  ),
  getOrCreatePreferences: vi.fn(() => Promise.resolve({ orderUpdates: true })),
  getOrCreateBillingAddress: vi.fn((userId: string) =>
    Promise.resolve({ line1: `${userId} street` }),
  ),
  upsertProfile: vi.fn(() => Promise.resolve({ displayName: "new" })),
};

/** Stands in for the database; everything GraphQL is the real module. */
@Global()
@Module({
  providers: [{ provide: DRIZZLE_DB, useValue: {} }],
  exports: [DRIZZLE_DB],
})
class StubDatabaseModule {}

@Module({
  providers: [
    { provide: AccountsService, useValue: {} },
    { provide: PermissionsService, useValue: {} },
    { provide: VenueClaimsService, useValue: {} },
  ],
  exports: [AccountsService, PermissionsService, VenueClaimsService],
})
class StubAccountsModule {}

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
  return createHmac("sha256", key)
    .update(`${userId}|${minute}`)
    .digest("base64");
}

const REFUSED_SIGNATURES: [string, () => string | undefined][] = [
  ["no signature", () => undefined],
  [
    "a signature made with another key",
    () => signature("buyer", { key: "x".repeat(32) }),
  ],
  ["an expired signature", () => signature("buyer", { minutesAgo: 2 })],
  ["another user's signature", () => signature("organizer")],
];

const SELECTION = `id
  profile { displayName billingAddress { line1 } }
  preferences { orderUpdates }
  billingAddress { line1 }`;

const lookup = (ids: (string | null)[]) => {
  const representations = ids
    .map((id) =>
      id === null
        ? `{ __typename: "User" }`
        : `{ __typename: "User", id: "${id}" }`,
    )
    .join(", ");
  return `{ _entities(representations: [${representations}]) { ... on User { ${SELECTION} } } }`;
};
const UPDATE_PROFILE =
  'mutation { updateProfile(input: { displayName: "new" }) { displayName } }';

const own = {
  id: "buyer",
  profile: {
    displayName: "buyer name",
    billingAddress: { line1: "buyer street" },
  },
  preferences: { orderUpdates: true },
  billingAddress: { line1: "buyer street" },
};
const hidden = (id: string) => ({
  id,
  profile: null,
  preferences: null,
  billingAddress: null,
});

describe("signature check on GraphQL lookups of users", () => {
  let app: INestApplication;
  let url: string;

  beforeAll(async () => {
    vi.stubEnv("X_USER_ID_SIGNING_KEY", KEY);
    const moduleRef = await Test.createTestingModule({
      imports: [
        ConfigModule.forRoot({ isGlobal: true, ignoreEnvFile: true }),
        StubLoggerModule,
        StubDatabaseModule,
        UserGraphQLModule,
      ],
    })
      .overrideModule(AccountsModule)
      .useModule(StubAccountsModule)
      .overrideProvider(UserSettingsRepository)
      .useValue(repository)
      .compile();
    app = moduleRef.createNestApplication({ logger: false });
    // As configureApp does, so errors have the shape callers see.
    app.useGlobalFilters(
      new GlobalExceptionFilter(logger as unknown as Logger),
    );
    await app.listen(0, "127.0.0.1");
    url = `${await app.getUrl()}/graphql`;
  });

  afterAll(async () => {
    await app.close();
    vi.unstubAllEnvs();
  });

  beforeEach(() => vi.clearAllMocks());

  async function ask(query: string, userId?: string, sig?: string) {
    const response = await fetch(url, {
      method: "POST",
      headers: {
        "content-type": "application/json",
        ...(userId ? { "x-user-id": userId } : {}),
        ...(sig ? { "x-user-id-sig": sig } : {}),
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

  const repositoryCalls = () =>
    Object.values(repository).reduce((n, fn) => n + fn.mock.calls.length, 0);

  it.each(REFUSED_SIGNATURES)(
    "refuses %s as the updateProfile mutation does",
    async (_case, sign) => {
      const guarded = await ask(UPDATE_PROFILE, "buyer", sign());
      const result = await ask(lookup(["buyer"]), "buyer", sign());

      expect(guarded.errors?.[0]?.message).toBe(
        "Invalid user identity signature",
      );
      expect(kind(result)).toEqual(kind(guarded));
      expect(result.data).toEqual({ _entities: [null] });
      expect(repositoryCalls()).toBe(0);
    },
  );

  it("returns the caller their data and hides everyone else's", async () => {
    const result = await ask(
      lookup(["buyer", "organizer"]),
      "buyer",
      signature("buyer"),
    );

    expect(result).toEqual({
      data: { _entities: [own, hidden("organizer")] },
    });
  });

  it("accepts a signature from the previous minute", async () => {
    const result = await ask(
      lookup(["buyer"]),
      "buyer",
      signature("buyer", { minutesAgo: 1 }),
    );

    expect(result).toEqual({ data: { _entities: [own] } });
  });

  it("resolves a caller with no user id without any private field", async () => {
    expect(await ask(lookup(["buyer"]))).toEqual({
      data: { _entities: [hidden("buyer")] },
    });
    expect(repositoryCalls()).toBe(0);
  });

  it("loads several references in one batch", async () => {
    type Internals = {
      _batchLoadFn: (keys: string[]) => Promise<unknown[]>;
    };
    const batches: string[][] = [];
    const wrapped = new WeakSet<object>();
    // eslint-disable-next-line @typescript-eslint/unbound-method
    const load = DataLoader.prototype.load as (
      key: unknown,
    ) => Promise<unknown>;
    const spy = vi
      .spyOn(DataLoader.prototype, "load")
      .mockImplementation(function (this: Internals, key: unknown) {
        if (!wrapped.has(this)) {
          const batchLoad = this._batchLoadFn;
          this._batchLoadFn = (keys) => {
            batches.push([...keys]);
            return batchLoad(keys);
          };
          wrapped.add(this);
        }
        return load.call(this, key);
      });

    await ask(lookup(["buyer", "organizer"]), "buyer", signature("buyer"));
    spy.mockRestore();

    expect(batches.map((keys) => keys.sort())).toEqual([
      ["buyer", "organizer"],
    ]);
  });

  describe("an unexpected error", () => {
    const sqlError = new Error(
      'Failed query: select * from "user_profiles" where "user_id" = $1\nparams: buyer',
    );
    const fail = () => Promise.reject(sqlError);

    it.each([
      ["profile", "getOrCreateProfile"],
      ["preferences", "getOrCreatePreferences"],
      ["billingAddress", "getOrCreateBillingAddress"],
    ] as const)(
      "in %s is reported as the updateProfile mutation reports it, and logged",
      async (field, method) => {
        repository.upsertProfile.mockImplementationOnce(fail);
        const guarded = await ask(UPDATE_PROFILE, "buyer", signature("buyer"));
        repository[method].mockImplementationOnce(fail);
        const result = await ask(
          `{ _entities(representations: [{ __typename: "User", id: "buyer" }]) { ... on User { ${field} { __typename } } } }`,
          "buyer",
          signature("buyer"),
        );

        expect(guarded.errors?.[0]?.message).toBe(
          "An unexpected error occurred",
        );
        expect(kind(result)).toEqual(kind(guarded));
        expect(result.data).toEqual({ _entities: [{ [field]: null }] });
        expect(JSON.stringify(result)).not.toMatch(/Failed query|params/);
        expect(logger.error).toHaveBeenCalledTimes(2);
        expect(logger.error.mock.calls[1]).toEqual(logger.error.mock.calls[0]);
        expect(logger.error.mock.calls[1]?.[0]).toEqual({ err: sqlError });
      },
    );

    it("in the profile's billing address does not carry query text", async () => {
      repository.getOrCreateBillingAddress.mockImplementationOnce(fail);
      const result = await ask(
        '{ _entities(representations: [{ __typename: "User", id: "buyer" }]) { ... on User { profile { billingAddress { line1 } } } } }',
        "buyer",
        signature("buyer"),
      );

      expect(result.data).toEqual({
        _entities: [{ profile: { billingAddress: null } }],
      });
      expect(result.errors?.map((e) => e.message)).toEqual([
        "An unexpected error occurred",
      ]);
    });

    it("in one reference leaves the others in the request alone", async () => {
      // A reference with no id cannot be loaded.
      const result = await ask(
        lookup([null, "buyer"]),
        "buyer",
        signature("buyer"),
      );

      expect(result.data).toEqual({ _entities: [null, own] });
      expect(result.errors?.map((e) => e.message)).toEqual([
        "An unexpected error occurred",
      ]);
    });
  });
});
