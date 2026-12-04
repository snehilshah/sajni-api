# Sajni API

Go backend for every Sajni client (web, Android, the AI assistant, MCP). Read `AUTH.md` and `DEPLOY.md` for auth, deploys, AI usage logs, MCP and backups.

- `make check` is what CI runs: gofmt clean, `go vet`, build, `go test -p 1 ./...`. The DB tests skip without `SAJNI_TEST_DATABASE_URL`; in the cloud it is set, so run `service postgresql start` first. `-p 1` matters: the DB tests share one database.
- The test database needs an en-US collation (CI's postgres:17 image has it). Under plain C collation, `TestCaptureMemory` fails on the order of `seen_via`.
- Schema changes go inline in `internal/db/db.go` and migrate on start. No breaking changes to the JSON contract: Android DTOs mirror it.
- Main areas: `internal/api` (HTTP handlers; `finance.go`, `captures.go`), `internal/ai` (Gemini chat and tools in `tools.go`, tool groups in `groups.go`, `decisions.go`, `ledger.go`, `usage.go`), `internal/mcp`, `internal/finstats` (finance analytics math), `internal/db`.
- The laptop `.env` holds prod values for ops. Never use it for tests or local runs; use the local stack below.

## Sajni workspace (shared by all three repos)

Sajni is the owner's personal life app: finance, tasks and planner, habits, notes and memos, journal, media, projects ("thinking"), analytics, and an AI assistant that is also exposed to other apps over MCP. One user, live in production at www.ohmysajni.com. Every change ships to the owner's real data, so no breaking changes and no data loss.

| Repo            | Stack                                                       | Deploys                                                                  |
| --------------- | ----------------------------------------------------------- | ------------------------------------------------------------------------ |
| `sajni-api`     | Go, Postgres (schema inline in `internal/db/db.go`), Gemini | Cloud Run, on tag `sga/release/vX.Y.Z`                                   |
| `sajni-web`     | React + TypeScript + Vite, pnpm                             | Vercel, on tag `srf/release/vX.Y.Z`                                      |
| `sajni-android` | Kotlin, Compose, Material 3 Expressive                      | signed APK on a GitHub Release, on tag `ska/release/vX.Y.Z` (sideloaded) |

The repos are checked out side by side. On the owner's laptop their parent folder also holds the workspace docs that `AGENTS.md` files call "root": `AGENTS.md` (product rules), `DESIGN.md` (UI system), `HANDOFF.md`, `plans/` (roadmap, `ai-cost-hydrogen.md`, `ai-mcp-recall.md`), `mocks/` and `finance/` (finance reviews). Those are not in these three repos. In a cloud session they exist only if the workspace repo is attached (the setup script links them into the parent folder). If they are missing, say so; don't guess what they say.

### Owner's standing rules

- **Parity:** a user-facing action ships in API + web + Android + an AI tool, and the in-app guide (`sajni-web/src/pages/docs/*Doc.tsx`) is updated.
- **UI:** mock first and wait for the owner's approval before building new UI. Bug fixes to shipped UI don't need a mock.
- **Secrets:** never print or commit secret values. A laptop `sajni-api/.env` holds prod values for ops only, never for tests.
- **Prod data:** read-only unless the owner says go; scope queries to the owner's user id; back up before any write.
- **Paid AI calls** (Gemini) only with the owner's approval, and only with the test key.
- **Clean code:** no one-time migration or patch code to remove later, no temp harnesses committed, no legacy bridges. Keep it straightforward.
- **Releases:** run the repo's exact CI gates first, bump from the latest tag, push the tag, and don't wait on CI or the deploy. Finish the turn and say what shipped.
- **Commits:** no `Co-Authored-By` lines.
- **Explaining:** plain words with a real example, no jargon.

### Working from Claude Code on the web

- Cloud environment "Sajni": Go 1.27 (auto toolchain), Node 26 + pnpm 12.21, JDK 25, Android SDK in `/opt/android-sdk`, local Postgres 16 with `sajni_test` and `sajni_dev` (user and password `sajni_test`). `SAJNI_TEST_DATABASE_URL` is set. Start Postgres with `service postgresql start` before DB tests or the local stack.
- Work on the session branch and open a PR. Pushing a release tag deploys to production, so do it only when the owner asks.
- Not available in the cloud: the phone (no adb), the laptop `.env`, prod Postgres, Cloud Logging and Secret Manager. Say what needs the laptop instead of working around it.
- Local stack for screenshots, with a fake signed-in user and no real data:
  ```sh
  service postgresql start
  cd sajni-api && APP_ENV=local DATABASE_URL='postgres://sajni_test:sajni_test@localhost:5432/sajni_dev?sslmode=disable' \
    JWT_SECRET=$(openssl rand -hex 32) COOKIE_INSECURE=1 DEV_AUTH_BYPASS=1 AUTH_DEV_CODE_LOG=1 \
    STORAGE_BACKEND=local STORAGE_LOCAL_DIR=/tmp/sajni-blobs APP_URL=http://localhost:5173 go run ./cmd
  cd sajni-web && pnpm run dev   # :5173, proxies /api to :8080
  ```
  Then drive Chromium with Playwright (`require('playwright')`, preinstalled). AI features stay off without `GEMINI_API_KEY`.

### Where the work stands (2026-11-29)

- **AI cost (Gemini 4 Hydrogen):** shipped in API v0.109.x: Hydrogen by default (`AI_MODEL`, `AI_MODEL_FOR`), the Gemini Decisions API for categories, the `ai_calls` usage ledger, Insights narration parked. Capture category order: owner's merchant rules, then Decisions (auto captures need confidence 0.5 and not Others, else Unknown), then the parse's own pick. Next: read the ledger after real use (queries in `sajni-api/DEPLOY.md`, AI usage logs), then `plans/ai-cost-hydrogen.md` §4: fewer rounds per question, smaller tool results and history, a trimmed core tool list, Decisions for tool-group routing and an SMS "money moved?" pre-filter.
- **AI and MCP plan** (`plans/ai-mcp-recall.md` §5): parity test, full-text search, one write path plus AI note tools, journal guard, MCP toolsets per grant (mock first), agent evals with the test key, task-list speed, web safety net, Dependabot. Open from another session: the AI `list_tasks` archived filter, blocked-by picker speed.
- **Finance:** analytics math lives in `sajni-api/internal/finstats` ("usual" = up to 3 earlier full months, cut to the same day; history starts at the first real income or spend). Rows with no category go to the built-in Unknown category. Still ahead in the finance review (`finance/review-2026-11-15.md`): Billers, and the analytics redesign that splits Fixed from Everyday spending (mock first).
- **Small items:** a restore drill on a recent backup, turning down `board_drop` telemetry, log alerts.
