# Deploying sajni-api

Backend ships to **Google Cloud Run** (region `asia-south1`, Mumbai)
on `sga/release/v*` git tags. Cloud Run is the cheapest path here:
scale-to-zero means you pay $0 when nobody's using the app, and the
free tier (2M requests/month + 360k vCPU-sec + 180k GB-sec) covers
hobby usage entirely.

> **A note on the region.** You said `asia-south1-c` — that's a
> *zone*, used only for Compute Engine VMs. Cloud Run, Artifact
> Registry, and GCS all use *regions*. The right value here is
> `asia-south1` (the Mumbai region). The workflow uses that.

```
push to main           ─►  CI: gofmt · vet · build · test
push tag sga/release/v*─►  CI gate → docker build → Artifact Registry
                            ─►  Cloud Run deploy + /readyz smoke test
```

The frontend is a separate repo (`ohmysajni/sajni-web`) — it deploys
to Vercel and calls this service through same-origin `/api/*` rewrites
to the Cloud Run default URL.

---

## Cost math (worst case for a hobby app)

| Component                 | Tier / config                           | Approx cost  |
| ------------------------- | --------------------------------------- | ------------ |
| Cloud Run                 | min=0, max=2, cpu=1, mem=512Mi          | **$0** under free tier |
| Artifact Registry         | <500MB images, lifecycle keeps 5 latest | <$0.10/mo |
| Secret Manager            | 4 secrets, ≤6 free                      | $0          |
| GCS (`ohmysajni-sajni-blobs`) | Standard, single region, <1GB           | <$0.05/mo |
| Cloud Tasks               | First 1M ops/month free                 | $0          |
| **Postgres**              | **Use Supabase / Neon free tier**       | $0          |
|                           | (Cloud SQL min ≈ ₹830/mo — avoid)      |              |
| Egress to Vercel          | First 1GB/mo free                       | $0          |

Net: ~₹0/month while you're under the free tier. Set up a budget
alert in Billing for ~₹100/mo so any drift pings you.

---

## One-time setup

```sh
PROJECT_ID=ohmysajni
REGION=asia-south1
GH_REPO=ohmysajni/sajni-api

gcloud config set project "$PROJECT_ID"

gcloud services enable \
  run.googleapis.com \
  artifactregistry.googleapis.com \
  secretmanager.googleapis.com \
  iamcredentials.googleapis.com \
  cloudtasks.googleapis.com \
  cloudscheduler.googleapis.com \
  storage.googleapis.com

# Container registry. Add a cleanup policy to cap storage.
gcloud artifacts repositories create sajni \
  --location="$REGION" --repository-format=docker

cat > /tmp/keep-recent.json <<'EOF'
[{
  "name": "keep-5-most-recent",
  "action": {"type": "Keep"},
  "mostRecentVersions": {"keepCount": 5}
}, {
  "name": "delete-older-than-30d",
  "action": {"type": "Delete"},
  "condition": {"olderThan": "2592000s"}
}]
EOF
gcloud artifacts repositories set-cleanup-policies sajni \
  --location="$REGION" --policy=/tmp/keep-recent.json

# GCS for note/journal blobs (Cloud Run filesystem is ephemeral).
gcloud storage buckets create "gs://ohmysajni-sajni-blobs" \
  --location="$REGION" --uniform-bucket-level-access

# Cloud Tasks queue for exact reminder delivery. The app enqueues reminders
# here and Cloud Tasks calls POST /internal/reminders/fire at the right time.
gcloud tasks queues create sajni-reminders --location="$REGION"
```

### Secrets

> **Why Secret Manager and not GitHub Actions secrets?** GitHub
> Actions secrets are only available *during* the workflow run — the
> built container never sees them. Cloud Run reads its runtime env
> from either plain values in the service spec (`env_vars:`) or from
> GCP Secret Manager references (`secrets:`). The workflow stitches
> the two together at deploy time. Anything sensitive (API keys, DB
> URL, JWT key, OAuth client secrets, the OAuth client *ids* by
> convention) lives in Secret Manager. Anything non-sensitive (URLs,
> bucket names, model names) lives in `env_vars:` and is sourced from
> GitHub repo Variables.

All runtime config — including URL-ish things that aren't strictly
sensitive — lives in Secret Manager so there's a single source of
truth. The secret name on the left becomes the `secrets:` reference
in `.github/workflows/deploy.yml`, which Cloud Run mounts as the
matching env var at boot.

```sh
echo -n "postgres://USER:PASS@HOST:5432/sajni?sslmode=require" \
  | gcloud secrets create sajni-database-url --data-file=-

openssl rand -hex 32 \
  | gcloud secrets create sajni-jwt-secret --data-file=-

# Runtime integrations referenced by the deploy workflow.
echo -n "your-tmdb-key"   | gcloud secrets create sajni-tmdb-key   --data-file=-
echo -n "your-gemini-key" | gcloud secrets create sajni-gemini-key --data-file=-

# Auth: OAuth client credentials + Resend API key (added with the
# auth rework). Names use the same SCREAMING_SNAKE_CASE that the env
# var has — easier to grep, no `sajni-` prefix needed.
echo -n "GOOGLE_CLIENT_ID"      | gcloud secrets create GOOGLE_OAUTH_CLIENT_ID     --data-file=-
echo -n "GOOGLE_CLIENT_SECRET"  | gcloud secrets create GOOGLE_OAUTH_CLIENT_SECRET --data-file=-
echo -n "GITHUB_CLIENT_ID"      | gcloud secrets create GITHUB_OAUTH_CLIENT_ID     --data-file=-
echo -n "GITHUB_CLIENT_SECRET"  | gcloud secrets create GITHUB_OAUTH_CLIENT_SECRET --data-file=-
echo -n "re_xxxxx_resendkey"    | gcloud secrets create RESEND_API_KEY             --data-file=-

# Runtime values currently stored in Secret Manager. They are not all
# sensitive, but keeping the existing names avoids a coordinated migration.
echo -n "https://www.ohmysajni.com"    | gcloud secrets create APP_URL        --data-file=-
echo -n "https://www.ohmysajni.com"    | gcloud secrets create CORS_ORIGIN    --data-file=-
echo -n "https://sajni-api-REGION-HASH.a.run.app" | gcloud secrets create API_BASE_URL --data-file=-
echo -n "Sajni <hello@ohmysajni.com>"  | gcloud secrets create EMAIL_FROM     --data-file=-
echo -n "info"                         | gcloud secrets create LOG_LEVEL      --data-file=-
openssl rand -hex 32                   | gcloud secrets create REMINDER_CRON_SECRET --data-file=-
```

For OAuth providers, register the same-origin callback URLs that hit
Vercel first:

```text
https://www.ohmysajni.com/api/auth/google/callback
https://www.ohmysajni.com/api/auth/github/callback
```

Keep the Cloud Run callback URLs registered only as fallback/debug
URLs. The same-origin callback matters: the refresh cookie must be set
on the frontend host so `/api/auth/refresh` still has it after browser
reload.

Use the canonical frontend host here. Current DNS redirects
`ohmysajni.com` to `www.ohmysajni.com`, so `www.ohmysajni.com` is the
host that should appear in `APP_URL` and OAuth callback URLs.

Rotate later with `gcloud secrets versions add NAME --data-file=-`.
The deploy uses `:latest` so a fresh revision picks up rotations.

To rotate a key without rebuilding the image:

```sh
echo -n "NEW_VALUE" | gcloud secrets versions add sajni-google-oauth-client-id --data-file=-
# Roll the service so it picks up the new version. No image rebuild.
gcloud run services update sajni-api --region asia-south1
```

### Service account + Workload Identity Federation

```sh
SA=sajni-deployer
gcloud iam service-accounts create "$SA" \
  --display-name="sajni-api deployer (GitHub Actions)"
SA_EMAIL="${SA}@${PROJECT_ID}.iam.gserviceaccount.com"

for role in \
  roles/run.admin \
  roles/iam.serviceAccountUser \
  roles/artifactregistry.writer \
  roles/secretmanager.secretAccessor \
  roles/storage.objectAdmin
do
  gcloud projects add-iam-policy-binding "$PROJECT_ID" \
    --member="serviceAccount:${SA_EMAIL}" --role="$role"
done

gcloud iam workload-identity-pools create github \
  --location=global --display-name="GitHub Actions"

gcloud iam workload-identity-pools providers create-oidc github-provider \
  --location=global --workload-identity-pool=github \
  --display-name="GitHub Actions Provider" \
  --attribute-mapping="google.subject=assertion.sub,attribute.repository=assertion.repository" \
  --issuer-uri="https://token.actions.githubusercontent.com" \
  --attribute-condition="assertion.repository == '${GH_REPO}'"

PROJECT_NUMBER=$(gcloud projects describe "$PROJECT_ID" --format='value(projectNumber)')

gcloud iam service-accounts add-iam-policy-binding "$SA_EMAIL" \
  --role=roles/iam.workloadIdentityUser \
  --member="principalSet://iam.googleapis.com/projects/${PROJECT_NUMBER}/locations/global/workloadIdentityPools/github/attribute.repository/${GH_REPO}"

# Note this — it's the GCP_WIF_PROVIDER value below.
echo "projects/${PROJECT_NUMBER}/locations/global/workloadIdentityPools/github/providers/github-provider"

# Let the Cloud Run runtime identity enqueue reminder tasks. The workflow does
# not set a custom runtime service account, so Cloud Run uses the Compute
# Engine default service account.
RUNTIME_SA="${PROJECT_NUMBER}-compute@developer.gserviceaccount.com"
gcloud projects add-iam-policy-binding "$PROJECT_ID" \
  --member="serviceAccount:${RUNTIME_SA}" \
  --role=roles/cloudtasks.enqueuer
```

### GitHub configuration

In **Settings → Secrets and variables → Actions** of `snehilshah/sajni-api`,
add these as **Variables** (not Secrets — they're identifiers, not credentials):

GitHub repo Variables hold the values the *workflow itself* needs to
deploy — they're never seen by the running container, and they aren't
sensitive (project ids, region names, the WIF provider path). Runtime
config lives in Secret Manager (above).

The same non-sensitive values are tracked in `github-variables.env`; run
`make sync-vars` after changing that file.

| Variable              | Value                                                                                            |
| --------------------- | ------------------------------------------------------------------------------------------------ |
| `GCP_PROJECT_ID`      | `ohmysajni`                                                                                      |
| `GCP_REGION`          | `asia-south1`                                                                                    |
| `GCP_SERVICE_ACCOUNT` | `sajni-deployer@ohmysajni.iam.gserviceaccount.com`                                               |
| `GCP_WIF_PROVIDER`    | the line you `echo`d at the end of the IAM block                                                 |
| `GCS_BUCKET`          | e.g. `ohmysajni-sajni-blobs`                                                                     |
| `CLOUD_TASKS_QUEUE`   | `sajni-reminders`                                                                                 |

---

## Scheduler jobs

| Job | Schedule | Target |
| --- | --- | --- |
| `sajni-digest` | `*/15 * * * *` UTC | `/internal/notifications/run` (see below) |
| `sajni-reminders` | `*/5 * * * *` UTC | `/internal/reminders/run`, a safety sweep behind Cloud Tasks |

Both send `X-Reminder-Cron: $REMINDER_CRON_SECRET`; that is the only
webhook secret. Insights have no job: they regenerate when the user
presses Run in Analytics → Insights.

Reminders are delivered by Cloud Tasks, so the reminder sweep only catches
missed deliveries. Slow it to once a day, and delete it after a month of
clean logs:

```sh
gcloud scheduler jobs update http sajni-reminders \
  --location="$REGION" \
  --schedule="0 3 * * *" \
  --time-zone="Asia/Kolkata"
```

## Scheduled notifications

Date-driven notifications share one idempotent sweep:

- movie release email at **10:00 in the owner's timezone**, one day before;
- weekly task digest at local 10:00 on Friday;
- monthly task digest at local 10:00 on the last day of the month;
- biller and investment processing against each owner's local calendar;
- repeating tasks moving to their next date once their day, week or month has ended.

Cloud Scheduler calls `/internal/notifications/run` every 15 minutes. The
quarter-hour cadence is required for IANA zones with `:30` or `:45` UTC
offsets. Exact task reminders still use Cloud Tasks.

Update the existing `sajni-digest` job once when deploying this change:

```sh
gcloud scheduler jobs update http sajni-digest \
  --location="$REGION" \
  --schedule="*/15 * * * *" \
  --time-zone="UTC" \
  --uri="$API_BASE_URL/internal/notifications/run" \
  --http-method=POST \
  --update-headers="X-Reminder-Cron=$(gcloud secrets versions access latest --secret=REMINDER_CRON_SECRET)"
```

Idempotency comes from the existing task/biller/investment stamps and the
per-media `release_reminded_for` date. Safe retries do not duplicate mail,
payments, or alerts.

---

## Releasing

```sh
# Make sure CI is green on main, then:
git tag sga/release/v0.1.0
git push origin sga/release/v0.1.0
```

The workflow:

1. Re-runs gofmt-check + vet + build + test.
2. Builds the Dockerfile here, pushes to
   `…/sajni-api:v0.1.0` and `…/sajni-api:latest` in Artifact Registry.
3. Deploys to Cloud Run with the cheapest sane flags.
4. Hits `/readyz` on the new revision; fails the workflow if it
   doesn't come up in ~25s.

### Rollback

```sh
# Re-deploy a previous image tag in <30s.
gcloud run deploy sajni-api --region asia-south1 \
  --image=asia-south1-docker.pkg.dev/ohmysajni/sajni-api/sajni-api:v0.0.9
```

Or instantly route 100% of traffic to a previous revision:

```sh
gcloud run services update-traffic sajni-api --region asia-south1 \
  --to-revisions=PREVIOUS_REV=100
```

---

## AI usage logs

Every Gemini call logs its tokens and an estimated cost at its model's list
price (`priceOf` in `internal/ai/usage.go`; keep it in step with Google's
pricing page) and writes one row to the **usage ledger**, table `ai_calls`
(`internal/ai/ledger.go`, kept a year; the quarter-hour sweep drops older
rows). A row has kind, model, thinking level, `turn_id` + `round` for chat,
tokens, `cost_usd`, `parts` (input tokens by prompt part: system, tools, now,
history, turn, message; characters scaled to Gemini's count), tools declared
and called, `results` (tokens each tool returned), finish, Decisions
`confidence`, ok/error, ms. Never the prompt.

| Line | One per | Fields |
| --- | --- | --- |
| `ai turn` | question asked in chat or the palette | `mode`, `outcome` (done, round_limit, error), `rounds`, `tools`, tokens, `cost_usd`, `ms` |
| `ai round` | model call inside a question | `round`, `calls` (tools it asked for), tokens, `cache_pct`, `ms` |
| `ai tool` | tool run | `tool`, `ok`, `ms`, `result_tokens_est` (what it adds to the next round) |
| `ai call` | one-off call (categorize, parse_text, theme, …) | `kind`, tokens, `cost_usd`, `ms` |

Tokens are `in_tokens` (cached included), `cached_tokens`, `out_tokens`, `thinking_tokens`.

```sh
# Questions over the last day, newest first.
gcloud logging read 'resource.labels.service_name="sajni-api" AND jsonPayload.message="ai turn"' \
  --freshness=1d --format='table(timestamp, jsonPayload.mode, jsonPayload.rounds, jsonPayload.tools, jsonPayload.in_tokens, jsonPayload.cache_pct, jsonPayload.cost_usd)'
```

### Spending limits

Every model call asks `ai.Service.Gate` first and reports its cost to
`ai.Service.OnUsage` (`api/ailimit.go`), so chat, palette, capture, themes,
insight narration and Projects enrichment share one budget per user:

- per trailing hour (in memory): at most 240 calls (failed ones count), and
  $0.50 of chat and palette questions (capture parsing is exempt, so a long
  chat can't stall bank capture);
- per UTC day (`ai_spend`, survives restarts): `AI_DAILY_BUDGET_USD` (default
  $2) per user, and `AI_GLOBAL_DAILY_BUDGET_USD` (default $6) for everyone
  together, since sign-up is open.

Past a limit, AI endpoints answer 429 with when to retry; a chat shows the
same sentence. Background work (Projects enrichment) carries its user with
`ai.WithUser`.

```sh
# Last 30 days by kind and model: calls, tokens, cost.
echo "SELECT kind, model, count(*), sum(in_tokens) AS input, sum(cached_tokens) AS cached, sum(out_tokens+thinking_tokens) AS output, round(sum(cost_usd)::numeric,4) AS usd FROM ai_calls WHERE at > now()-interval '30 days' GROUP BY 1,2 ORDER BY usd DESC;" | finance/work/q
# Where chat input goes, by prompt part.
echo "SELECT key AS part, sum(value::int) AS tokens FROM ai_calls, jsonb_each_text(parts) WHERE kind IN ('chat','palette') AND at > now()-interval '30 days' GROUP BY 1 ORDER BY 2 DESC;" | finance/work/q
# Today's spend per user.
echo "SELECT user_id, cost_micros/1e6 AS usd, calls FROM ai_spend WHERE day = CURRENT_DATE ORDER BY 2 DESC;" | finance/work/q
```

## Connected apps (MCP)

ChatGPT, Gemini and Claude connect to `https://www.ohmysajni.com/mcp`.
Vercel rewrites `/mcp` and `/.well-known/oauth-*` (and `openid-configuration`)
to this service (`sajni-web/vercel.json`), so the issuer and resource stay on
`APP_URL`. Nothing else to configure: no new secrets. The Cloud Run URL
in those rewrites must change if the service URL does. Auth flow: `AUTH.md` §10.

| Line | When | Fields |
| --- | --- | --- |
| `mcp call` | an outside app ran a tool | `client` (app name), `tool`, `ok`, `ms`, `result_bytes` |
| `mcp client registered` / `mcp app approved` / `mcp app disconnected` | sign-in steps | `client`, `scope` |

These calls run on the other app's model, so they cost no Gemini tokens.

```sh
gcloud logging read 'resource.labels.service_name="sajni-api" AND jsonPayload.message="mcp call"' \
  --freshness=1d --format='table(timestamp, jsonPayload.client, jsonPayload.tool, jsonPayload.ok, jsonPayload.ms)'
```

**Activity record** (table `mcp_calls`, a year, kept after the app is
removed): every tool call with the app's name, the tool, `outcome`
(`ok | error | refused | repeated`), time and size, and for a change what it
changed (`kind`, `item`, `title`, `route`). No arguments or results.

```sh
echo "SELECT at, app, tool, outcome, title FROM mcp_calls WHERE user_id='<uid>' AND writes ORDER BY at DESC LIMIT 30;" | finance/work/q
echo "SELECT app, tool, count(*), sum(result_bytes) AS bytes FROM mcp_calls WHERE at > now()-interval '30 days' GROUP BY 1,2 ORDER BY 3 DESC;" | finance/work/q
```

**Protocol:** 2026-07-28 (no handshake: `server/discover`, the version and
client capabilities in each request's `_meta`, `MCP-Protocol-Version`,
`Mcp-Method` and `Mcp-Name` headers checked against the body, `resultType`
on every result) side by side with the `initialize` versions 2025-11-25 back
to 2024-11-05. A refused 2026-07-28 request logs `mcp request refused` with
the reason.

---

## Local dev

```sh
make setup      # first run: prepare .env and generate the local JWT secret
make dev        # later runs: validate config and start the API
make check      # what CI runs (gofmt-check + vet + build + test)
make docker-run # build the Cloud Run image and run with .env
```

`make setup` is safe to rerun: it does not overwrite existing values and fixes
`.env` permissions to `600`. Optional integrations such as TMDB, Gemini,
Cloud Tasks, and Firebase may stay blank in local development.

### Prod `.env` (ops only)

`.env` may instead hold the prod values pulled from Secret Manager, for
one-off prod work such as migrations, never for testing. Rebuild it with
`gcloud secrets versions access latest --secret=NAME` for each secret
listed above, with `APP_ENV=local` and `COOKIE_INSECURE=1`. Leave
`REMINDER_CRON_SECRET` and the Cloud Tasks vars blank: config validation
requires them together, and a local run must never enqueue prod reminders.

All AI features in web and Android use the shared backend model, by default
`gemini-4-hydrogen` (`config.DefaultGeminiModel`; since 2026-11-22). Env
`AI_MODEL` overrides it for every call, and `AI_MODEL_FOR` per kind of call
(`chat=…,palette=…,parse_text=…,parse_image=…,categorize=…,quick=…,theme=…,classify=…,project_enrich=…,project_synthesis=…`),
e.g. `AI_MODEL_FOR=parse_text=gemini-3.8-flash` to move capture back without a
code change. Categorise asks the **Gemini Decisions API** first
(`gemini-decision-1`, `internal/ai/decisions.go`, REST with the same key,
about $0.10 per million input tokens and no output), falling back to the model.
Thinking effort is set on every call, never the model's default (Hydrogen
defaults to `high`): `low` for palette actions, themes, classification, and
transaction text/image parsing, and `medium` for chat, project enrichment, and
synthesis. `internal/ai/` uses named thinking levels
and default sampling parameters. Output caps of 4096 (`low`) and 8192
(`medium`) include reasoning tokens, not just the visible reply.
Insights narration (Gemini rewording Analytics → Insights findings) is parked
since 2026-11-22: findings show as detected. `AI_INSIGHTS_NARRATION=on` brings
it back.
See [Google’s Gemini 3.8 migration guide](https://ai.google.dev/gemini-api/docs/latest-model)
and [GenerateContent thinking guide](https://ai.google.dev/gemini-api/docs/generate-content/thinking).

Set `DATABASE_URL` to an empty database owned by your local Postgres role.
For a Homebrew installation initialized under your OS account:

```sh
createdb -h localhost -U "$USER" sajni_dev
```

Then use `postgres://YOUR_LOCAL_ROLE@localhost:5432/sajni_dev?sslmode=disable`
in `.env`. Docker's default `postgres` role applies only to the Docker example
in `.env.example`. The API creates the current schema on first start. Completed
historical upgrades and the destructive reset flag have been retired. Preserve
old databases separately; they must have the current schema before reuse.

---

## Why blobs go to GCS, not the filesystem

`STORAGE_BACKEND=local` writes journal/note/upload bodies under
`./data/blobs/`. That's fine on your laptop but **wrong** on Cloud Run:

1. Cloud Run's filesystem is in-memory and **per-instance**. Two
   instances see two unrelated copies; a new revision wipes both.
2. Cold-starting a container loses any local state.

The deploy workflow sets `STORAGE_BACKEND=gcs` + `GCS_BUCKET`, and the
deploy SA has `roles/storage.objectAdmin`, so reads/writes Just Work.
Migrate any local dev blobs once before going to prod:

```sh
gcloud storage cp -r data/blobs/* gs://ohmysajni-sajni-blobs/blobs/
```

## Backups

- **Database:** the quarter-hour sweep makes a weekly copy (first sweep in
  the 21:00 UTC hour once the last copy is a week old; `internal/backup`,
  table `db_backups`): `gs://$GCS_BUCKET/backups/db/<stamp>/<table>.csv.gz`
  plus `RESTORE.md` with row counts and the restore steps. A run is capped at
  45 s and logs `ms`; past ~20 s, move it to a Cloud Run job. A bucket
  lifecycle rule deletes copies after 63 days. Check the last one:
  `echo "SELECT * FROM db_backups ORDER BY id DESC LIMIT 3;" | finance/work/q`.
  For an on-demand copy to disk: `go run ./cmd/dbdump` (same format).
  **Restore:** start the API once against a new, empty database (creates the
  schema), then `go run ./cmd/dbrestore -from <folder> -db '<new URL>'`. It
  loads by column name in foreign-key order and resets sequences in one
  transaction; it never reads `.env`. `internal/backup` tests the round trip.
- **Blobs (journal, notes, uploads):** object versioning is on (2026-11-16),
  so an overwrite or delete keeps every old version for 90 days (journal
  autosave makes many; a cap of 1,000 per object only stops a runaway), plus
  the 7-day soft delete. Restore one:

```sh
gcloud storage ls --all-versions gs://$GCS_BUCKET/user_<uid>/journal/2026-11-16.md
gcloud storage cp gs://$GCS_BUCKET/user_<uid>/journal/2026-11-16.md#<generation> \
  gs://$GCS_BUCKET/user_<uid>/journal/2026-11-16.md
```

The lifecycle rules (set once, `gcloud storage buckets update --lifecycle-file`):
noncurrent versions with 1,000 newer → delete; noncurrent for 90 days → delete;
`backups/db/` older than 63 days → delete.

---

## Useful one-offs

```sh
# What's running right now?
gcloud run services describe sajni-api --region asia-south1 \
  --format='value(status.latestReadyRevisionName, status.url)'

# Tail logs.
gcloud run services logs read sajni-api --region asia-south1 --limit=50

# Bump a runtime knob without rebuilding.
gcloud run services update sajni-api --region asia-south1 --memory=1Gi

# Add/override an env var (next deploy re-overrides).
gcloud run services update sajni-api --region asia-south1 \
  --update-env-vars=NEW_FLAG=value
```
