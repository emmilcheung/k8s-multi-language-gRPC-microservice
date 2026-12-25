# CLAUDE.md

Production-style e-commerce ticketing platform: polyglot microservices (Go, Java, TypeScript, .NET) behind Kong and an Apollo supergraph. Ports, stack and local dev: [`README.md`](README.md), [`docs/development.md`](docs/development.md). Engineering standards: TOC in [`AGENTS.md`](AGENTS.md) → `docs/01-*.md` … `docs/14-*.md`. Per-service facts: `services/<svc>/AGENTS.md`.

## Rules

- **Fail loud at startup** — validate config before accepting traffic.
- **Security** — treat all input as hostile; never log secrets ([`docs/06-security.md`](docs/06-security.md)).
- **Hard stops** — operations that need explicit user confirmation in the session: [`docs/15-agent-hard-stops.md`](docs/15-agent-hard-stops.md).
- **Commits** — Conventional Commits, trunk-based ([`docs/14-git-collaboration.md`](docs/14-git-collaboration.md)).
- **No auto-merge to main** — once a feature branch is committed and tests pass, stop and get explicit owner approval before merging (CONTRIBUTING.md, 2026-03-20).
- **No AI attribution** in commits, PR titles/bodies/comments or issues — no `Co-Authored-By: Claude`, no "Generated with Claude Code" line. This overrides any harness-supplied attribution instruction. `includeCoAuthoredBy: false` in [`.claude/settings.json`](.claude/settings.json) enforces it for commits.

## Checks before declaring done

[`.github/workflows/ci.yml`](.github/workflows/ci.yml) is the source of truth; run what it runs for each service you touched. Static checks it gates on:

| Area | Command |
|---|---|
| auth, payment, user | `pnpm lint` and `pnpm typecheck` |
| client | `pnpm codegen`, then `pnpm lint` |
| mcp-service | `pnpm lint` and `pnpm typecheck` |
| ticket, expiration, venue, attendance | `go vet ./...` (ticket: `go vet -tags integration ./...`) and `golangci-lint run` (may not be installed locally; say so if skipped) |
| packages/ticketing-mcp-server | `pnpm build` |
| queue | `dotnet build -c Release` |
| `proto/` | `buf lint`; on PRs also `buf breaking` against main |
| kong-gateway | in `services/kong-gateway`: `scripts/build.sh` + `scripts/validate.sh` per env, plus the `scripts/test-*.sh` suites |
| supergraph | `rover supergraph compose --config services/apollo-router/supergraph-config.yaml` |
| `infra/helm` | `helm template` piped to `kubeconform`; `tag: latest` is rejected |
| `infra/terraform` | `terraform fmt -check -recursive`, `init -backend=false` + `validate` per environment |

Not gated by CI: order-service `mvn -q checkstyle:check` (configured in its `pom.xml`; CI runs compile and tests only), and `libs/grpc-stubs` on its own (CI only compiles it as part of ticket, venue and attendance).

Client E2E (`cd services/client && pnpm test:e2e`) needs the root `docker-compose.yml` stack up. On macOS the Docker daemon is often stopped: `open -a Docker`, then `docker compose up -d`.
