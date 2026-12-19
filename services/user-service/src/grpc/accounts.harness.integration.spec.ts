import { afterAll, beforeAll, describe, expect, it } from "vitest";
import { INestApplication } from "@nestjs/common";
import { Test } from "@nestjs/testing";
import { Pool } from "pg";
import {
  PostgreSqlContainer,
  type StartedPostgreSqlContainer,
} from "@testcontainers/postgresql";
import * as fs from "fs";
import * as net from "net";
import * as path from "path";
import type { AppModule as UserServiceAppModule } from "../app.module";
import type { attachGrpcServer as AttachGrpcServer } from "./grpc.setup";
import type { AccountsService as AccountsServiceType } from "../modules/accounts/accounts.service";
import type { Roles as RolesType } from "../modules/accounts/roles";

// A disposable, real accounts gRPC server for other services' integration
// tests (attendance-service's check-in test is the first). It does nothing
// unless ACCOUNTS_HARNESS_DIR is set, so `pnpm test:integration` skips it.
//
// Protocol, all through files in ACCOUNTS_HARNESS_DIR:
//   plan.json   (in)  accounts to seed: [{key, owner, members:[{userId, role, eventIds?}]}]
//   ready.json  (out) {address, accounts: {key: accountId}} once the server is up
//   stop        (in)  create this file to shut the server and its database down
const dir = process.env.ACCOUNTS_HARNESS_DIR;

interface PlanAccount {
  key: string;
  owner: string;
  members: { userId: string; role: string; eventIds?: string[] }[];
}

function freePort(): Promise<number> {
  return new Promise((resolve, reject) => {
    const server = net.createServer();
    server.listen(0, () => {
      const { port } = server.address() as net.AddressInfo;
      server.close(() => resolve(port));
    });
    server.on("error", reject);
  });
}

describe.skipIf(!dir)("accounts gRPC harness", () => {
  let pgContainer: StartedPostgreSqlContainer;
  let pool: Pool;
  let app: INestApplication;

  beforeAll(async () => {
    pgContainer = await new PostgreSqlContainer("postgres:16-alpine")
      .withDatabase("users_harness")
      .withUsername("users_user")
      .withPassword("users_pass")
      .start();
    const databaseUrl = pgContainer.getConnectionUri();
    const grpcPort = await freePort();
    process.env.DATABASE_URL = databaseUrl;
    process.env.DB_POOL_MAX = "10";
    process.env.NODE_ENV = "test";
    process.env.GRPC_PORT = String(grpcPort);

    pool = new Pool({ connectionString: databaseUrl });
    const migrationsDir = path.join(__dirname, "../../migrations");
    for (const file of fs.readdirSync(migrationsDir).sort()) {
      await pool.query(
        fs.readFileSync(path.join(migrationsDir, file), "utf-8"),
      );
    }

    const { AppModule } = (await import("../app.module.js")) as {
      AppModule: typeof UserServiceAppModule;
    };
    const { attachGrpcServer } = (await import("./grpc.setup.js")) as {
      attachGrpcServer: typeof AttachGrpcServer;
    };
    const { AccountsService } =
      (await import("../modules/accounts/accounts.service.js")) as {
        AccountsService: typeof AccountsServiceType;
      };
    const { Roles } = (await import("../modules/accounts/roles.js")) as {
      Roles: typeof RolesType;
    };

    const moduleRef = await Test.createTestingModule({
      imports: [AppModule],
    }).compile();
    app = moduleRef.createNestApplication();
    attachGrpcServer(app);
    await app.init();
    await app.startAllMicroservices();
    const accounts = moduleRef.get(AccountsService, { strict: false });

    const plan = JSON.parse(
      fs.readFileSync(path.join(dir!, "plan.json"), "utf-8"),
    ) as PlanAccount[];
    const ids: Record<string, string> = {};
    for (const a of plan) {
      const account = await accounts.createAccount({
        name: `harness ${a.key}`,
        createdBy: a.owner,
      });
      ids[a.key] = account.id;
      for (const m of a.members) {
        await accounts.addMember(
          account.id,
          a.owner,
          m.userId,
          Roles[m.role as keyof typeof Roles],
        );
        if (m.eventIds?.length) {
          await accounts.setEventScopes(
            account.id,
            a.owner,
            m.userId,
            m.eventIds,
          );
        }
      }
    }

    fs.writeFileSync(
      path.join(dir!, "ready.json"),
      JSON.stringify({ address: `127.0.0.1:${grpcPort}`, accounts: ids }),
    );
  }, 120_000);

  afterAll(async () => {
    await app?.close();
    await pool?.end();
    await pgContainer?.stop();
  });

  it(
    "serves until the stop file appears",
    async () => {
      const stop = path.join(dir!, "stop");
      const deadline = Date.now() + 14 * 60_000;
      while (!fs.existsSync(stop) && Date.now() < deadline) {
        await new Promise((r) => setTimeout(r, 200));
      }
      expect(fs.existsSync(stop)).toBe(true);
    },
    15 * 60_000,
  );
});
