package db

import (
	"context"
	"database/sql"
	"fmt"
	"net"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/stdlib"
	"github.com/rs/zerolog/log"
)

// DB wraps the sql.DB connection to Postgres.
type DB struct {
	*sql.DB
}

// New opens Postgres and creates the current schema in an empty database.
// Existing databases must already use the current schema; historical data
// upgrades and destructive resets are deliberately not run at startup.
func New(dsn string) (*DB, error) {
	if dsn == "" {
		return nil, fmt.Errorf("empty DATABASE_URL")
	}

	cfg, err := pgx.ParseConfig(dsn)
	if err != nil {
		return nil, fmt.Errorf("parse db url: %w", err)
	}
	cfg.Tracer = tracer{}
	limitConn(cfg)
	conn := stdlib.OpenDB(*cfg)
	limitPool(conn)

	start := time.Now()
	if err := conn.Ping(); err != nil {
		conn.Close()
		return nil, fmt.Errorf("ping db: %w", err)
	}
	pinged := time.Since(start)

	d := &DB{DB: conn}
	if err := d.ensureSchema(); err != nil {
		conn.Close()
		return nil, fmt.Errorf("initialize schema: %w", err)
	}
	log.Info().
		Int64("ping_ms", pinged.Milliseconds()).
		Int64("schema_ms", (time.Since(start) - pinged).Milliseconds()).
		Msg("db ready")
	return d, nil
}

// Limits so a bad database connection fails a request instead of hanging it.
//
// A connection can die silently (Cloud Run pauses the CPU between requests,
// a NAT drops an idle flow). Without limits a query on it waits for the
// kernel's TCP retry timeout, about 15 minutes. With them:
//   - unacknowledged data for 20 s closes the connection (TCP_USER_TIMEOUT),
//     and keepalives find a dead idle one;
//   - no statement runs past 30 s, no transaction sits idle past 60 s;
//   - idle connections are replaced after 5 minutes, all after 30.
const (
	stmtTimeout   = "30s"
	idleTxTimeout = "60s"
	tcpUserMs     = 20_000
	keepAlive     = 15 * time.Second
	dialTimeout   = 10 * time.Second
	maxOpen       = 20
	maxIdle       = 4
	idleLife      = 5 * time.Minute
	maxLife       = 30 * time.Minute
)

func limitConn(cfg *pgx.ConnConfig) {
	if cfg.RuntimeParams == nil {
		cfg.RuntimeParams = map[string]string{}
	}
	cfg.RuntimeParams["statement_timeout"] = stmtTimeout
	cfg.RuntimeParams["idle_in_transaction_session_timeout"] = idleTxTimeout
	if cfg.ConnectTimeout == 0 {
		cfg.ConnectTimeout = dialTimeout
	}
	d := &net.Dialer{
		KeepAliveConfig: net.KeepAliveConfig{Enable: true, Idle: keepAlive, Interval: keepAlive, Count: 3},
		Control:         tcpUserTimeout,
	}
	cfg.DialFunc = func(ctx context.Context, network, addr string) (net.Conn, error) {
		return d.DialContext(ctx, network, addr)
	}
}

func limitPool(conn *sql.DB) {
	conn.SetMaxOpenConns(maxOpen)
	conn.SetMaxIdleConns(maxIdle)
	conn.SetConnMaxIdleTime(idleLife)
	conn.SetConnMaxLifetime(maxLife)
}

func (d *DB) ensureSchema() error {
	schema := `
	CREATE EXTENSION IF NOT EXISTS citext;

	-- ─── Auth ─────────────────────────────────────────────────────────
	-- users.id is a UUIDv7 (time-sortable) minted in Go, never DEFAULT.
	-- email is CITEXT so case differences (Alice@x vs alice@x) collide.
	-- name + email are mandatory; password_hash is gone (auth is now
	-- OAuth + email-TOTP).
	CREATE TABLE IF NOT EXISTS users (
		id             UUID         PRIMARY KEY,
		email          CITEXT       NOT NULL UNIQUE,
		name           TEXT         NOT NULL DEFAULT '',
		avatar_revision BIGINT       NOT NULL DEFAULT 0,
		-- IANA timezone captured from the browser once, used to render
		-- reminder emails in the user's local clock. NULL until captured.
		timezone       TEXT,
		-- Delivery channel for reminders/digests/auto-pay notices:
		-- 'email' | 'push' | 'both'. push-only still falls back to email
		-- when no push delivery lands, so nudges never silently vanish.
		notify_channel TEXT         NOT NULL DEFAULT 'both',
		created_at     TIMESTAMPTZ  NOT NULL DEFAULT NOW(),
		deleted_at     TIMESTAMPTZ
	);
	CREATE INDEX IF NOT EXISTS idx_users_deleted_at ON users(deleted_at) WHERE deleted_at IS NOT NULL;

	-- One row per (provider, provider_subject) — Google sub, GitHub user
	-- id, or the email itself for the 'email' provider. Multiple
	-- identities can point at the same user — that's the account-linking
	-- story: log in via any of the three with the same verified email
	-- and you land on the same row.
	CREATE TABLE IF NOT EXISTS auth_identities (
		id               UUID         PRIMARY KEY,
		user_id          UUID         NOT NULL REFERENCES users(id) ON DELETE CASCADE,
		provider         TEXT         NOT NULL,
		provider_subject TEXT         NOT NULL,
		email            CITEXT       NOT NULL,
		created_at       TIMESTAMPTZ  NOT NULL DEFAULT NOW(),
		last_used_at     TIMESTAMPTZ,
		UNIQUE(provider, provider_subject)
	);
	CREATE INDEX IF NOT EXISTS idx_auth_identities_user ON auth_identities(user_id);

	-- Single-use codes for email-TOTP login AND for the "verify before
	-- linking" challenge when an OAuth provider asserts an unverified
	-- email collision. code_hash is SHA-256 of the 6-digit code.
	CREATE TABLE IF NOT EXISTS email_codes (
		id            UUID         PRIMARY KEY,
		email         CITEXT       NOT NULL,
		code_hash     BYTEA        NOT NULL,
		purpose       TEXT         NOT NULL DEFAULT 'login',
		link_user_id  UUID         REFERENCES users(id) ON DELETE CASCADE,
		link_provider TEXT,
		link_subject  TEXT,
		link_name     TEXT,
		attempts      INTEGER      NOT NULL DEFAULT 0,
		expires_at    TIMESTAMPTZ  NOT NULL,
		consumed_at   TIMESTAMPTZ,
		created_at    TIMESTAMPTZ  NOT NULL DEFAULT NOW()
	);
	CREATE INDEX IF NOT EXISTS idx_email_codes_email_active ON email_codes(email, expires_at) WHERE consumed_at IS NULL;

	-- Refresh tokens are now looked up by SHA-256 hash (BYTEA, UNIQUE)
	-- — one indexed lookup per refresh, no bcrypt sweep. Hot path went
	-- from O(N) bcrypt to O(1) index seek.
	CREATE TABLE IF NOT EXISTS refresh_tokens (
		id          UUID         PRIMARY KEY,
		user_id     UUID         NOT NULL REFERENCES users(id) ON DELETE CASCADE,
		token_hash  BYTEA        NOT NULL UNIQUE,
		expires_at  TIMESTAMPTZ  NOT NULL,
		created_at  TIMESTAMPTZ  NOT NULL DEFAULT NOW()
	);
	CREATE INDEX IF NOT EXISTS idx_refresh_tokens_user ON refresh_tokens(user_id);

	-- Native OAuth finishes in a browser whose cookie store is isolated from
	-- Android's HTTP client. A short-lived, single-use exchange code lets the
	-- app finish the session inside OkHttp and receive its own refresh cookie.
	CREATE TABLE IF NOT EXISTS oauth_exchange_codes (
		id          UUID         PRIMARY KEY,
		user_id     UUID         NOT NULL REFERENCES users(id) ON DELETE CASCADE,
		code_hash   BYTEA        NOT NULL UNIQUE,
		expires_at  TIMESTAMPTZ  NOT NULL,
		created_at  TIMESTAMPTZ  NOT NULL DEFAULT NOW()
	);
	CREATE INDEX IF NOT EXISTS idx_oauth_exchange_codes_expiry ON oauth_exchange_codes(expires_at);

	-- ─── Connected apps: outside assistants (ChatGPT, Gemini) using the
	-- MCP server at /mcp through OAuth (internal/mcp). ─────────────────
	-- A client registered itself (DCR, id "dcr_…") or is a client metadata
	-- document URL (CIMD, id = the URL, re-read daily). DCR clients nobody
	-- approved are pruned after a day.
	CREATE TABLE IF NOT EXISTS mcp_clients (
		id            TEXT         PRIMARY KEY,
		name          TEXT         NOT NULL DEFAULT '',
		redirect_uris JSONB        NOT NULL DEFAULT '[]',
		secret_hash   BYTEA,                    -- NULL: public client, PKCE only
		fetched_at    TIMESTAMPTZ,              -- CIMD: when the document was read
		created_at    TIMESTAMPTZ  NOT NULL DEFAULT NOW()
	);
	-- One per user and client they approved; scope is 'read' or 'read write'.
	CREATE TABLE IF NOT EXISTS mcp_grants (
		id           UUID         PRIMARY KEY,
		user_id      UUID         NOT NULL REFERENCES users(id) ON DELETE CASCADE,
		client_id    TEXT         NOT NULL REFERENCES mcp_clients(id) ON DELETE CASCADE,
		scope        TEXT         NOT NULL,
		-- The tool groups the app may use (internal/mcp/toolsets.go);
		-- NULL = every group (apps connected before groups existed).
		toolsets     TEXT[],
		created_at   TIMESTAMPTZ  NOT NULL DEFAULT NOW(),
		last_used_at TIMESTAMPTZ,
		UNIQUE (user_id, client_id)
	);
	-- One-off for prod (Dec 2026); delete once shipped.
	ALTER TABLE mcp_grants ADD COLUMN IF NOT EXISTS toolsets TEXT[];
	-- Authorization codes (10 min, single use), access tokens (1 h) and
	-- refresh tokens (90 days, replaced on each use), stored as SHA-256.
	-- Deleting the grant signs the app out at once.
	CREATE TABLE IF NOT EXISTS mcp_tokens (
		token_hash     BYTEA        PRIMARY KEY,
		grant_id       UUID         NOT NULL REFERENCES mcp_grants(id) ON DELETE CASCADE,
		kind           TEXT         NOT NULL,   -- code | access | refresh
		redirect_uri   TEXT         NOT NULL DEFAULT '',  -- codes only
		code_challenge TEXT         NOT NULL DEFAULT '',  -- codes only (PKCE S256)
		expires_at     TIMESTAMPTZ  NOT NULL
	);
	CREATE INDEX IF NOT EXISTS idx_mcp_tokens_grant ON mcp_tokens(grant_id);
	CREATE INDEX IF NOT EXISTS idx_mcp_tokens_expiry ON mcp_tokens(expires_at);
	-- What each connected app did: one row per tool call, kept a year
	-- (the quarter-hour sweep), so Settings can show it and a change can be traced
	-- to the app that made it. grant_id goes NULL when the app is removed;
	-- app keeps the name it had. outcome: ok | error | refused (a read-only
	-- connection asked to change something) | repeated (a resend answered
	-- from the first call). kind, item, title and route are what a write
	-- changed (its meta); arguments and results aren't stored.
	CREATE TABLE IF NOT EXISTS mcp_calls (
		id           BIGSERIAL    PRIMARY KEY,
		user_id      UUID         NOT NULL REFERENCES users(id) ON DELETE CASCADE,
		grant_id     UUID         REFERENCES mcp_grants(id) ON DELETE SET NULL,
		client_id    TEXT         NOT NULL,
		app          TEXT         NOT NULL,
		at           TIMESTAMPTZ  NOT NULL DEFAULT NOW(),
		tool         TEXT         NOT NULL,
		writes       BOOLEAN      NOT NULL,
		outcome      TEXT         NOT NULL,
		error        TEXT,
		ms           INT          NOT NULL DEFAULT 0,
		result_bytes INT          NOT NULL DEFAULT 0,
		kind         TEXT,
		item         TEXT,
		title        TEXT,
		route        TEXT
	);
	CREATE INDEX IF NOT EXISTS idx_mcp_calls_user ON mcp_calls(user_id, at DESC);
	CREATE INDEX IF NOT EXISTS idx_mcp_calls_grant ON mcp_calls(grant_id, at DESC);
	CREATE INDEX IF NOT EXISTS idx_mcp_calls_at ON mcp_calls(at);

	-- ─── Content (BIGSERIAL row PK; user_id is UUID) ──────────────────
	CREATE TABLE IF NOT EXISTS memos (
		id         BIGSERIAL   PRIMARY KEY,
		user_id    UUID        NOT NULL REFERENCES users(id) ON DELETE CASCADE,
		content    TEXT        NOT NULL DEFAULT '',
		pinned     BOOLEAN     NOT NULL DEFAULT FALSE,
		created_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
		updated_at TIMESTAMPTZ NOT NULL DEFAULT NOW()
	);
	CREATE INDEX IF NOT EXISTS idx_memos_user ON memos(user_id);

	CREATE TABLE IF NOT EXISTS task_lists (
		id         BIGSERIAL   PRIMARY KEY,
		user_id    UUID        NOT NULL REFERENCES users(id) ON DELETE CASCADE,
		name       TEXT        NOT NULL DEFAULT '',
		color      TEXT        NOT NULL DEFAULT '#2D5A4F',
		icon       TEXT        NOT NULL DEFAULT 'list',
		sort_order INTEGER     NOT NULL DEFAULT 0,
		created_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
		updated_at TIMESTAMPTZ NOT NULL DEFAULT NOW()
	);
	CREATE INDEX IF NOT EXISTS idx_task_lists_user ON task_lists(user_id);

	-- ─── Plans (Journal) ──────────────────────────────────────────────
	-- A named moment that repeats on chosen weekdays ("Office start",
	-- Mon–Fri 09:00 in the user's timezone) to plan what that day is about.
	-- A plan's tasks are ordinary tasks with plan_id, dated to an
	-- occurrence. weekdays: 0=Sunday … 6=Saturday. next_alert_at = the next
	-- start alert (NULL with notify off); the fire claims it with
	-- alert_claimed_until, sends once, then advances it (internal/plan).
	CREATE TABLE IF NOT EXISTS plans (
		id                  BIGSERIAL   PRIMARY KEY,
		user_id             UUID        NOT NULL REFERENCES users(id) ON DELETE CASCADE,
		name                TEXT        NOT NULL,
		color               TEXT        NOT NULL DEFAULT '',
		weekdays            JSONB       NOT NULL DEFAULT '[1,2,3,4,5]'::jsonb,
		start_time          TEXT        NOT NULL DEFAULT '09:00',
		notify              BOOLEAN     NOT NULL DEFAULT TRUE,
		next_alert_at       TIMESTAMPTZ,
		alert_claimed_until TIMESTAMPTZ,
		created_at          TIMESTAMPTZ NOT NULL DEFAULT NOW(),
		updated_at          TIMESTAMPTZ NOT NULL DEFAULT NOW()
	);
	CREATE INDEX IF NOT EXISTS idx_plans_user ON plans(user_id);
	CREATE INDEX IF NOT EXISTS idx_plans_alert ON plans(next_alert_at) WHERE next_alert_at IS NOT NULL;

	-- Reminders ride on tasks rather than a separate model: scheduled_at is
	-- the event instant, remind gates the nudge, reminded_at is the
	-- sent-sentinel (NULL = unsent; clearing on edit re-arms). week_of
	-- (Monday-anchored, IST) marks a "week task"; month_of (1st-anchored)
	-- a "month goal" — the three scopes (day/week/month) stay mutually
	-- exclusive. notify_emails = extra email-only reminder recipients
	-- (JSONB array, API caps + validates). digested_at stamps the last
	-- weekly/monthly digest nudge for week/month tasks. plan_id puts the task
	-- in that plan's occurrence on due_date. recurrence = the repeat rule
	-- ({} = one-off; internal/taskrepeat moves it to its next date).
	CREATE TABLE IF NOT EXISTS tasks (
		id               BIGSERIAL   PRIMARY KEY,
		user_id          UUID        NOT NULL REFERENCES users(id) ON DELETE CASCADE,
		title            TEXT        NOT NULL DEFAULT '',
		description      TEXT        NOT NULL DEFAULT '',
		status           TEXT        NOT NULL DEFAULT 'todo',
		priority         TEXT        NOT NULL DEFAULT 'medium', -- low | medium | high | max
		color            TEXT,
		due_date         DATE,
		week_of          DATE,
		month_of         DATE,
		scheduled_at     TIMESTAMPTZ,
		remind           BOOLEAN     NOT NULL DEFAULT FALSE,
		reminded_at      TIMESTAMPTZ,
		reminder_claimed_until TIMESTAMPTZ,
		digested_at      TIMESTAMPTZ,
		notify_emails    JSONB       NOT NULL DEFAULT '[]'::jsonb,
		duration_minutes INTEGER     NOT NULL DEFAULT 30,
		list_id          BIGINT      REFERENCES task_lists(id) ON DELETE SET NULL,
		parent_task_id   BIGINT      REFERENCES tasks(id) ON DELETE CASCADE,
		blocked_by_task_id BIGINT    REFERENCES tasks(id) ON DELETE SET NULL,
		plan_id          BIGINT      REFERENCES plans(id) ON DELETE SET NULL,
		recurrence       JSONB       NOT NULL DEFAULT '{}'::jsonb,
		steps            JSONB       NOT NULL DEFAULT '[]'::jsonb,
		important        BOOLEAN     NOT NULL DEFAULT FALSE,
		sort_order       INTEGER     NOT NULL DEFAULT 0,
		-- Where the owner placed it in its Board lane (smaller is higher).
		-- NULL until first placed: then it sorts as -updated_at in ms, so new
		-- and edited tasks still come first. Moving it never bumps updated_at.
		board_rank       DOUBLE PRECISION,
		-- When it was marked done (NULL unless status = 'done'); set only by
		-- trg_tasks_done_at. Done tasks leave Done for the Archive 7 days on.
		done_at          TIMESTAMPTZ,
		created_at       TIMESTAMPTZ NOT NULL DEFAULT NOW(),
		updated_at       TIMESTAMPTZ NOT NULL DEFAULT NOW()
	);
	-- Every writer (REST, AI, MCP, the repeat sweep, goal roll-ups) gets
	-- done_at from here: stamped when a task becomes done, cleared when it
	-- stops being done. An insert may bring its own (a restore).
	CREATE OR REPLACE FUNCTION tasks_done_at() RETURNS trigger AS $fn$
	BEGIN
		IF NEW.status <> 'done' THEN
			NEW.done_at := NULL;
		ELSIF TG_OP = 'INSERT' THEN
			NEW.done_at := COALESCE(NEW.done_at, NOW());
		ELSIF OLD.status IS DISTINCT FROM 'done' THEN
			NEW.done_at := NOW();
		ELSE
			NEW.done_at := COALESCE(NEW.done_at, OLD.done_at, NOW());
		END IF;
		RETURN NEW;
	END $fn$ LANGUAGE plpgsql;
	CREATE OR REPLACE TRIGGER trg_tasks_done_at BEFORE INSERT OR UPDATE OF status, done_at ON tasks
		FOR EACH ROW EXECUTE FUNCTION tasks_done_at();
	CREATE INDEX IF NOT EXISTS idx_tasks_user ON tasks(user_id);
	CREATE INDEX IF NOT EXISTS idx_tasks_list ON tasks(list_id);
	CREATE INDEX IF NOT EXISTS idx_tasks_parent ON tasks(parent_task_id);
	CREATE INDEX IF NOT EXISTS idx_tasks_blocked_by ON tasks(blocked_by_task_id) WHERE blocked_by_task_id IS NOT NULL;
	-- Hot path for the reminder cron: only the un-sent, remind-on rows.
	CREATE INDEX IF NOT EXISTS idx_tasks_remind ON tasks(scheduled_at)
		WHERE remind = TRUE AND reminded_at IS NULL;
	CREATE INDEX IF NOT EXISTS idx_tasks_week_of ON tasks(user_id, week_of) WHERE week_of IS NOT NULL;
	CREATE INDEX IF NOT EXISTS idx_tasks_month_of ON tasks(user_id, month_of) WHERE month_of IS NOT NULL;
	CREATE INDEX IF NOT EXISTS idx_tasks_user_due_date ON tasks(user_id, due_date) WHERE due_date IS NOT NULL;
	CREATE INDEX IF NOT EXISTS idx_tasks_plan ON tasks(plan_id, due_date) WHERE plan_id IS NOT NULL;
	CREATE INDEX IF NOT EXISTS idx_tasks_repeat ON tasks(id) WHERE recurrence <> '{}'::jsonb;
	-- Done and the Archive (newest done first).
	CREATE INDEX IF NOT EXISTS idx_tasks_done_at ON tasks(user_id, done_at DESC, id DESC) WHERE status = 'done';

	-- Standalone reminders deliberately do not ride on tasks. A reminder is a
	-- lightweight message + schedule; occurrence rows carry delivery state so
	-- snoozing one firing never shifts the recurring series.
	CREATE TABLE IF NOT EXISTS reminders (
		id         BIGSERIAL   PRIMARY KEY,
		user_id    UUID        NOT NULL REFERENCES users(id) ON DELETE CASCADE,
		message    TEXT        NOT NULL,
		notes      TEXT        NOT NULL DEFAULT '',
		timezone   TEXT        NOT NULL DEFAULT 'Asia/Kolkata',
		starts_at  TIMESTAMPTZ NOT NULL,
		recurrence JSONB       NOT NULL DEFAULT '{}'::jsonb,
		active     BOOLEAN     NOT NULL DEFAULT TRUE,
		created_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
		updated_at TIMESTAMPTZ NOT NULL DEFAULT NOW()
	);
	CREATE INDEX IF NOT EXISTS idx_reminders_user ON reminders(user_id, active, updated_at DESC);

	CREATE TABLE IF NOT EXISTS reminder_occurrences (
		id            BIGSERIAL   PRIMARY KEY,
		reminder_id   BIGINT      NOT NULL REFERENCES reminders(id) ON DELETE CASCADE,
		user_id       UUID        NOT NULL REFERENCES users(id) ON DELETE CASCADE,
		sequence      INTEGER     NOT NULL DEFAULT 1,
		scheduled_at  TIMESTAMPTZ NOT NULL,
		fire_at       TIMESTAMPTZ NOT NULL,
		status        TEXT        NOT NULL DEFAULT 'pending',
		delivered_at  TIMESTAMPTZ,
		skipped_at    TIMESTAMPTZ,
		claimed_until TIMESTAMPTZ,
		created_at    TIMESTAMPTZ NOT NULL DEFAULT NOW()
	);
	CREATE INDEX IF NOT EXISTS idx_reminder_occurrences_reminder
		ON reminder_occurrences(reminder_id, scheduled_at DESC);
	CREATE INDEX IF NOT EXISTS idx_reminder_occurrences_due
		ON reminder_occurrences(fire_at) WHERE status = 'pending';
	CREATE UNIQUE INDEX IF NOT EXISTS uniq_reminder_pending_occurrence
		ON reminder_occurrences(reminder_id) WHERE status = 'pending';

	CREATE TABLE IF NOT EXISTS habits (
		id         BIGSERIAL   PRIMARY KEY,
		user_id    UUID        NOT NULL REFERENCES users(id) ON DELETE CASCADE,
		name       TEXT        NOT NULL DEFAULT '',
		frequency  TEXT        NOT NULL DEFAULT 'daily',
		color      TEXT        NOT NULL DEFAULT '#2D5A4F',
		created_at TIMESTAMPTZ NOT NULL DEFAULT NOW()
	);
	CREATE INDEX IF NOT EXISTS idx_habits_user ON habits(user_id);

	CREATE TABLE IF NOT EXISTS habit_logs (
		id          BIGSERIAL PRIMARY KEY,
		user_id     UUID      NOT NULL REFERENCES users(id) ON DELETE CASCADE,
		habit_id    BIGINT    NOT NULL REFERENCES habits(id) ON DELETE CASCADE,
		logged_date DATE      NOT NULL,
		UNIQUE(user_id, habit_id, logged_date)
	);
	CREATE INDEX IF NOT EXISTS idx_habit_logs_user ON habit_logs(user_id);

	CREATE TABLE IF NOT EXISTS events (
		id          BIGSERIAL   PRIMARY KEY,
		user_id     UUID        NOT NULL REFERENCES users(id) ON DELETE CASCADE,
		name        TEXT        NOT NULL,
		description TEXT        NOT NULL DEFAULT '',
		color       TEXT        NOT NULL DEFAULT '#2D5A4F',
		icon        TEXT        NOT NULL DEFAULT 'calendar',
		archived    BOOLEAN     NOT NULL DEFAULT FALSE,
		created_at  TIMESTAMPTZ NOT NULL DEFAULT NOW(),
		updated_at  TIMESTAMPTZ NOT NULL DEFAULT NOW()
	);
	CREATE INDEX IF NOT EXISTS idx_events_user_archived ON events(user_id, archived, updated_at DESC);

	CREATE TABLE IF NOT EXISTS event_variables (
		id         BIGSERIAL PRIMARY KEY,
		user_id    UUID      NOT NULL REFERENCES users(id) ON DELETE CASCADE,
		event_id   BIGINT    NOT NULL REFERENCES events(id) ON DELETE CASCADE,
		name       TEXT      NOT NULL,
		unit       TEXT      NOT NULL DEFAULT '',
		sort_order INTEGER   NOT NULL DEFAULT 0,
		created_at TIMESTAMPTZ NOT NULL DEFAULT NOW()
	);
	CREATE INDEX IF NOT EXISTS idx_event_variables_event ON event_variables(user_id, event_id, sort_order);

	CREATE TABLE IF NOT EXISTS event_entries (
		id          BIGSERIAL   PRIMARY KEY,
		user_id     UUID        NOT NULL REFERENCES users(id) ON DELETE CASCADE,
		event_id    BIGINT      NOT NULL REFERENCES events(id) ON DELETE CASCADE,
		occurred_at TIMESTAMPTZ NOT NULL,
		note        TEXT        NOT NULL DEFAULT '',
		created_at  TIMESTAMPTZ NOT NULL DEFAULT NOW(),
		updated_at  TIMESTAMPTZ NOT NULL DEFAULT NOW()
	);
	CREATE INDEX IF NOT EXISTS idx_event_entries_timeline ON event_entries(user_id, event_id, occurred_at DESC, id DESC);
	CREATE INDEX IF NOT EXISTS idx_event_entries_day ON event_entries(user_id, occurred_at);

	CREATE TABLE IF NOT EXISTS event_entry_values (
		entry_id   BIGINT           NOT NULL REFERENCES event_entries(id) ON DELETE CASCADE,
		variable_id BIGINT          NOT NULL REFERENCES event_variables(id) ON DELETE CASCADE,
		value      DOUBLE PRECISION NOT NULL,
		PRIMARY KEY(entry_id, variable_id)
	);
	CREATE INDEX IF NOT EXISTS idx_event_entry_values_variable ON event_entry_values(variable_id, entry_id);

	CREATE TABLE IF NOT EXISTS media (
		id               BIGSERIAL   PRIMARY KEY,
		user_id          UUID        NOT NULL REFERENCES users(id) ON DELETE CASCADE,
		title            TEXT        NOT NULL DEFAULT '',
		type             TEXT        NOT NULL DEFAULT 'movie',
		status           TEXT        NOT NULL DEFAULT 'pending',
		rating           INTEGER,
		notes            TEXT        NOT NULL DEFAULT '',
		platform         TEXT        NOT NULL DEFAULT '',
		poster_url       TEXT        NOT NULL DEFAULT '',
		year             INTEGER,
		release_date     DATE,
		genre            TEXT        NOT NULL DEFAULT '',
		external_id      TEXT        NOT NULL DEFAULT '',
		episodes_watched INTEGER     NOT NULL DEFAULT 0,
		episodes_total   INTEGER     NOT NULL DEFAULT 0,
		seasons_watched  INTEGER     NOT NULL DEFAULT 0,
		seasons_total    INTEGER     NOT NULL DEFAULT 0,
		season_episodes  JSONB       NOT NULL DEFAULT '[]'::jsonb,
		collection_id    TEXT        NOT NULL DEFAULT '',
		collection_name  TEXT        NOT NULL DEFAULT '',
		-- Release reminders are tracked per saved row, so only the user who
		-- added a movie can be notified. Storing the release date we reminded
		-- for naturally re-arms the reminder if that date later changes.
		release_reminded_for DATE,
		release_reminder_claimed_until TIMESTAMPTZ,
		-- Successful TMDB freshness check. Clients may request a refresh on
		-- every startup; this server-owned stamp keeps it to once per week.
		metadata_checked_at TIMESTAMPTZ,
		-- The poster's main colour ("#rrggbb", '' when it has none), which the
		-- apps tint the title with; poster_color_of is the poster URL it was
		-- taken from, so a new poster is coloured again (internal/postercolor).
		poster_color     TEXT        NOT NULL DEFAULT '',
		poster_color_of  TEXT        NOT NULL DEFAULT '',
		created_at       TIMESTAMPTZ NOT NULL DEFAULT NOW(),
		updated_at       TIMESTAMPTZ NOT NULL DEFAULT NOW()
	);
	-- 2026-11: poster colours (prod's media table predates them; drop once shipped).
	ALTER TABLE media ADD COLUMN IF NOT EXISTS poster_color TEXT NOT NULL DEFAULT '';
	ALTER TABLE media ADD COLUMN IF NOT EXISTS poster_color_of TEXT NOT NULL DEFAULT '';
	CREATE INDEX IF NOT EXISTS idx_media_user ON media(user_id);
	CREATE INDEX IF NOT EXISTS idx_media_collection ON media(user_id, collection_id) WHERE collection_id <> '';
	CREATE INDEX IF NOT EXISTS idx_media_upcoming_release_all ON media(user_id, release_date)
		WHERE type IN ('movie', 'show') AND status = 'upcoming' AND release_date IS NOT NULL;
	CREATE INDEX IF NOT EXISTS idx_media_completed_show_refresh ON media(user_id, metadata_checked_at)
		WHERE type = 'show' AND status = 'complete' AND external_id LIKE 'tmdb:tv:%';

	CREATE TABLE IF NOT EXISTS media_events (
		id         BIGSERIAL   PRIMARY KEY,
		user_id    UUID        NOT NULL REFERENCES users(id) ON DELETE CASCADE,
		media_id   BIGINT      NOT NULL REFERENCES media(id) ON DELETE CASCADE,
		kind       TEXT        NOT NULL,
		meta       JSONB       NOT NULL DEFAULT '{}'::jsonb,
		created_at TIMESTAMPTZ NOT NULL DEFAULT NOW()
	);
	CREATE INDEX IF NOT EXISTS idx_media_events_media ON media_events(media_id, created_at DESC);
	CREATE INDEX IF NOT EXISTS idx_media_events_user_completed ON media_events(user_id, created_at DESC)
		WHERE kind = 'completed';

	-- Saved links (read-later + keep-forever). kind: 'video' | 'site',
	-- derived from the URL host at create time. Metadata (title/site/icons)
	-- is fetched server-side on save; blanks are fine.
	CREATE TABLE IF NOT EXISTS bookmarks (
		id          BIGSERIAL   PRIMARY KEY,
		user_id     UUID        NOT NULL REFERENCES users(id) ON DELETE CASCADE,
		url         TEXT        NOT NULL,
		kind        TEXT        NOT NULL DEFAULT 'site',
		title       TEXT        NOT NULL DEFAULT '',
		site_name   TEXT        NOT NULL DEFAULT '',
		favicon_url TEXT        NOT NULL DEFAULT '',
		image_url   TEXT        NOT NULL DEFAULT '',
		note        TEXT        NOT NULL DEFAULT '',
		unread      BOOLEAN     NOT NULL DEFAULT TRUE,
		archived    BOOLEAN     NOT NULL DEFAULT FALSE,
		created_at  TIMESTAMPTZ NOT NULL DEFAULT NOW(),
		updated_at  TIMESTAMPTZ NOT NULL DEFAULT NOW()
	);
	CREATE INDEX IF NOT EXISTS idx_bookmarks_user ON bookmarks(user_id, created_at DESC);

	CREATE TABLE IF NOT EXISTS journal_entries (
		id             BIGSERIAL   PRIMARY KEY,
		user_id        UUID        NOT NULL REFERENCES users(id) ON DELETE CASCADE,
		date           DATE        NOT NULL,
		blob_key       TEXT        NOT NULL DEFAULT '',
		location_label TEXT        NOT NULL DEFAULT '',
		location_lat   NUMERIC(9,6),
		location_lon   NUMERIC(9,6),
		attachments    JSONB       NOT NULL DEFAULT '[]'::jsonb,
		created_at     TIMESTAMPTZ NOT NULL DEFAULT NOW(),
		updated_at     TIMESTAMPTZ NOT NULL DEFAULT NOW(),
		UNIQUE(user_id, date)
	);

	-- Weekly journal entry. Same pattern as journal_entries but keyed by
	-- ISO week-year + week number (so 2024-W52 / 2025-W01 stay distinct).
	-- Content lives in object storage under journal/weekly/<key>.md.
	CREATE TABLE IF NOT EXISTS journal_weekly (
		id         BIGSERIAL   PRIMARY KEY,
		user_id    UUID        NOT NULL REFERENCES users(id) ON DELETE CASCADE,
		iso_year   INTEGER     NOT NULL,
		iso_week   INTEGER     NOT NULL,
		blob_key   TEXT        NOT NULL DEFAULT '',
		created_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
		updated_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
		UNIQUE(user_id, iso_year, iso_week)
	);
	CREATE INDEX IF NOT EXISTS idx_journal_weekly_user ON journal_weekly(user_id, iso_year DESC, iso_week DESC);

	-- Monthly journal entry. Same pattern as journal_weekly but keyed by
	-- calendar year + month (1-12). Content lives in object storage under
	-- journal/monthly/<key>.md. Powers the journal month view (parallel to
	-- the week view) where month goals (tasks.month_of) are added.
	CREATE TABLE IF NOT EXISTS journal_monthly (
		id         BIGSERIAL   PRIMARY KEY,
		user_id    UUID        NOT NULL REFERENCES users(id) ON DELETE CASCADE,
		cal_year   INTEGER     NOT NULL,
		cal_month  INTEGER     NOT NULL,
		blob_key   TEXT        NOT NULL DEFAULT '',
		created_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
		updated_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
		UNIQUE(user_id, cal_year, cal_month)
	);
	CREATE INDEX IF NOT EXISTS idx_journal_monthly_user ON journal_monthly(user_id, cal_year DESC, cal_month DESC);

	-- description: short user-authored summary shown on the Notes atlas
	-- cards. Lives in Postgres (not the GCS body blob) so the list endpoint
	-- renders it without N blob fetches.
	CREATE TABLE IF NOT EXISTS notes (
		id          BIGSERIAL   PRIMARY KEY,
		user_id     UUID        NOT NULL REFERENCES users(id) ON DELETE CASCADE,
		title       TEXT        NOT NULL DEFAULT '',
		description TEXT        NOT NULL DEFAULT '',
		blob_key    TEXT        NOT NULL DEFAULT '',
		folder      TEXT        NOT NULL DEFAULT '',
		pinned      BOOLEAN     NOT NULL DEFAULT FALSE,
		created_at  TIMESTAMPTZ NOT NULL DEFAULT NOW(),
		updated_at  TIMESTAMPTZ NOT NULL DEFAULT NOW()
	);
	CREATE INDEX IF NOT EXISTS idx_notes_user ON notes(user_id);

	CREATE TABLE IF NOT EXISTS note_folders (
		user_id    UUID        NOT NULL REFERENCES users(id) ON DELETE CASCADE,
		path       TEXT        NOT NULL,
		pinned     BOOLEAN     NOT NULL DEFAULT FALSE,
		created_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
		PRIMARY KEY (user_id, path)
	);

	CREATE TABLE IF NOT EXISTS task_due_history (
		id          BIGSERIAL   PRIMARY KEY,
		user_id     UUID        NOT NULL REFERENCES users(id) ON DELETE CASCADE,
		task_id     BIGINT      NOT NULL REFERENCES tasks(id) ON DELETE CASCADE,
		due_date    DATE        NOT NULL,
		outcome     TEXT        NOT NULL DEFAULT 'missed',
		recorded_at TIMESTAMPTZ NOT NULL DEFAULT NOW()
	);
	CREATE INDEX IF NOT EXISTS idx_task_due_history_user ON task_due_history(user_id);
	CREATE INDEX IF NOT EXISTS idx_task_due_history_date ON task_due_history(due_date);
	CREATE INDEX IF NOT EXISTS idx_task_due_history_task ON task_due_history(task_id);

	CREATE TABLE IF NOT EXISTS tags (
		id          BIGSERIAL PRIMARY KEY,
		user_id     UUID      NOT NULL REFERENCES users(id) ON DELETE CASCADE,
		entity_type TEXT      NOT NULL,
		entity_id   BIGINT    NOT NULL,
		tag         TEXT      NOT NULL
	);
	CREATE INDEX IF NOT EXISTS idx_tags_user ON tags(user_id);
	CREATE INDEX IF NOT EXISTS idx_tags_tag ON tags(user_id, tag);
	CREATE INDEX IF NOT EXISTS idx_tags_entity ON tags(user_id, entity_type, entity_id);

	CREATE TABLE IF NOT EXISTS backlinks (
		id          BIGSERIAL PRIMARY KEY,
		user_id     UUID      NOT NULL REFERENCES users(id) ON DELETE CASCADE,
		source_type TEXT      NOT NULL,
		source_id   BIGINT    NOT NULL,
		target_ref  TEXT      NOT NULL DEFAULT ''
	);
	CREATE INDEX IF NOT EXISTS idx_backlinks_user ON backlinks(user_id);
	CREATE INDEX IF NOT EXISTS idx_backlinks_ref ON backlinks(user_id, target_ref);
	CREATE INDEX IF NOT EXISTS idx_backlinks_source ON backlinks(user_id, source_type, source_id);

	-- ─── Finance ─────────────────────────────────────────────────────
	-- salary_amount/salary_day: a 'salary' account stores the expected
	-- monthly inflow + landing day for one-tap "Credit salary".
	-- match_hints: comma-separated identifiers (last-4 / bank name) seen in
	-- this account's bank/UPI SMS so ingest can auto-pick the account.
	CREATE TABLE IF NOT EXISTS fin_accounts (
		id              BIGSERIAL   PRIMARY KEY,
		user_id         UUID        NOT NULL REFERENCES users(id) ON DELETE CASCADE,
		name            TEXT        NOT NULL DEFAULT '',
		type            TEXT        NOT NULL DEFAULT 'savings',
		institution     TEXT        NOT NULL DEFAULT '',
		currency        TEXT        NOT NULL DEFAULT 'INR',
		opening_balance NUMERIC(14,2) NOT NULL DEFAULT 0,
		credit_limit    NUMERIC(14,2),
		statement_day   INTEGER,
		due_day         INTEGER,
		cashback_type   TEXT        NOT NULL DEFAULT 'none',
		cashback_value  NUMERIC(8,2) NOT NULL DEFAULT 0,
		salary_amount   NUMERIC(14,2) NOT NULL DEFAULT 0,
		salary_day      INT,
		match_hints     TEXT        NOT NULL DEFAULT '',
		color           TEXT        NOT NULL DEFAULT '#2D5A4F',
		archived        BOOLEAN     NOT NULL DEFAULT FALSE,
		created_at      TIMESTAMPTZ NOT NULL DEFAULT NOW(),
		updated_at      TIMESTAMPTZ NOT NULL DEFAULT NOW()
	);
	CREATE UNIQUE INDEX IF NOT EXISTS uniq_fin_accounts_user_id ON fin_accounts(user_id,id);
	CREATE INDEX IF NOT EXISTS idx_fin_accounts_user ON fin_accounts(user_id);

	CREATE TABLE IF NOT EXISTS fin_categories (
		id         BIGSERIAL PRIMARY KEY,
		user_id    UUID      NOT NULL REFERENCES users(id) ON DELETE CASCADE,
		name       TEXT      NOT NULL DEFAULT '',
		kind       TEXT      NOT NULL DEFAULT 'expense',
		color      TEXT      NOT NULL DEFAULT '#6B7280',
		icon       TEXT      NOT NULL DEFAULT '',
		fallback   BOOLEAN   NOT NULL DEFAULT FALSE,  -- the kind's "Unknown": what a row with no better category gets; can't be deleted or renamed
		created_at TIMESTAMPTZ NOT NULL DEFAULT NOW()
	);
	CREATE UNIQUE INDEX IF NOT EXISTS uniq_fin_categories_user_id ON fin_categories(user_id,id);
	CREATE UNIQUE INDEX IF NOT EXISTS uq_fin_categories_fallback ON fin_categories(user_id, kind) WHERE fallback;

	-- The user's "Unknown" category of a kind, made on first use (an existing
	-- category already named Unknown becomes it).
	CREATE OR REPLACE FUNCTION fin_category_fallback(u UUID, k TEXT) RETURNS BIGINT AS $fn$
	DECLARE cid BIGINT;
	BEGIN
		SELECT id INTO cid FROM fin_categories WHERE user_id = u AND kind = k AND fallback;
		IF cid IS NOT NULL THEN RETURN cid; END IF;
		UPDATE fin_categories SET fallback = TRUE
			WHERE id = (SELECT id FROM fin_categories WHERE user_id = u AND kind = k AND LOWER(BTRIM(name)) = 'unknown' ORDER BY id LIMIT 1)
			RETURNING id INTO cid;
		IF cid IS NOT NULL THEN RETURN cid; END IF;
		INSERT INTO fin_categories (user_id, name, kind, color, icon, fallback)
			VALUES (u, 'Unknown', k, '#9CA3AF', 'help-circle', TRUE)
			ON CONFLICT DO NOTHING RETURNING id INTO cid;
		IF cid IS NULL THEN
			SELECT id INTO cid FROM fin_categories WHERE user_id = u AND kind = k AND fallback;
		END IF;
		RETURN cid;
	END $fn$ LANGUAGE plpgsql;
	CREATE INDEX IF NOT EXISTS idx_fin_categories_user ON fin_categories(user_id);

	-- ─── Slates: is this normal life, or not? ─────────────────────────
	-- Every transaction carries exactly one slate. Plain is the system
	-- slate: seeded per user, undeletable, and the default for everything
	-- including cron-posted txns (biller pay, auto-renew, investment
	-- auto-debit) — those no longer need a special case, they just don't
	-- set a slate. Every other slate is an outlier the user named.
	-- Budgets ignore slates they do not explicitly name; that exclusion is
	-- what keeps the baseline clean. See SLATES.md.
	CREATE TABLE IF NOT EXISTS fin_slates (
		id         BIGSERIAL   PRIMARY KEY,
		user_id    UUID        NOT NULL REFERENCES users(id) ON DELETE CASCADE,
		name       TEXT        NOT NULL DEFAULT '',
		color      TEXT        NOT NULL DEFAULT '#2D5A4F',
		is_plain   BOOLEAN     NOT NULL DEFAULT FALSE,
		archived   BOOLEAN     NOT NULL DEFAULT FALSE,
		created_at TIMESTAMPTZ NOT NULL DEFAULT NOW()
	);
	CREATE INDEX IF NOT EXISTS idx_fin_slates_user ON fin_slates(user_id);
	CREATE UNIQUE INDEX IF NOT EXISTS uniq_fin_slates_plain
		ON fin_slates(user_id) WHERE is_plain;
	CREATE UNIQUE INDEX IF NOT EXISTS uniq_fin_slates_user_id ON fin_slates(user_id, id);

	-- type: expense | income | transfer_out | transfer_in | lend |
	-- lend_repayment | refund | writeoff | borrow | borrow_repayment | owed |
	-- netoff.
	--   borrow           = money in that the user owes back (fin_owed debt);
	--                      raises the balance, never income.
	--   borrow_repayment = paying it back (fin_owed payment); lowers the
	--                      balance, never spending.
	--   owed             = a debt, either way, from before Sajni: no money
	--                      moves (a lend's source row or a fin_owed debt).
	--   netoff           = two debts closed against each other: a pair (via
	--                      transfer_pair), one a lend settlement, one a fin_owed
	--                      payment. Moves no money, never spending.
	--   refund   = money back on a purchase. A credit to the account that
	--              carries an expense category and nets off spending (never
	--              income). refund_of optionally points at the original charge.
	--   writeoff = the part of a lend the user forgave. Counts as spending on
	--              the day it was forgiven but moves no money (the lend already
	--              did), so balances and card statements ignore it.
	-- split_of: set on a lend row cut from a bill the user shared ("Split"),
	-- one per person. The bill keeps its id and holds the user's part (₹0 when
	-- the others share all of it); bill + split rows sum to the original
	-- charge, so balances and statements stay whole.
	CREATE TABLE IF NOT EXISTS fin_transactions (
		id              BIGSERIAL   PRIMARY KEY,
		user_id         UUID        NOT NULL REFERENCES users(id) ON DELETE CASCADE,
		account_id      BIGINT      NOT NULL REFERENCES fin_accounts(id) ON DELETE CASCADE,
		category_id     BIGINT      REFERENCES fin_categories(id) ON DELETE SET NULL,
		type            TEXT        NOT NULL DEFAULT 'expense',
		amount          NUMERIC(14,2) NOT NULL DEFAULT 0,
		description     TEXT        NOT NULL DEFAULT '',
		note            TEXT        NOT NULL DEFAULT '',
		txn_at          TIMESTAMPTZ NOT NULL,
		transfer_pair   BIGINT,
		linked_account  BIGINT      REFERENCES fin_accounts(id) ON DELETE SET NULL,
		slate_id        BIGINT      NOT NULL,
		split_of        BIGINT      REFERENCES fin_transactions(id),
		refund_of       BIGINT      REFERENCES fin_transactions(id) ON DELETE SET NULL,
		created_at      TIMESTAMPTZ NOT NULL DEFAULT NOW(),
		updated_at      TIMESTAMPTZ NOT NULL DEFAULT NOW(),
		CONSTRAINT fk_fin_txn_account_user FOREIGN KEY(user_id,account_id) REFERENCES fin_accounts(user_id,id) ON DELETE CASCADE,
		CONSTRAINT fk_fin_txn_linked_user FOREIGN KEY(user_id,linked_account) REFERENCES fin_accounts(user_id,id) ON DELETE SET NULL (linked_account),
		CONSTRAINT fk_fin_txn_category_user FOREIGN KEY(user_id,category_id) REFERENCES fin_categories(user_id,id) ON DELETE SET NULL (category_id),
		CONSTRAINT fk_fin_txn_slate_user FOREIGN KEY(user_id,slate_id) REFERENCES fin_slates(user_id,id) ON DELETE RESTRICT
	);
	CREATE INDEX IF NOT EXISTS idx_fin_transactions_user ON fin_transactions(user_id);
	CREATE INDEX IF NOT EXISTS idx_fin_transactions_account ON fin_transactions(account_id);
	CREATE INDEX IF NOT EXISTS idx_fin_transactions_at ON fin_transactions(user_id, txn_at);
	CREATE INDEX IF NOT EXISTS idx_fin_transactions_slate ON fin_transactions(user_id, slate_id);
	-- A bill has one split row per person it's shared with.
	CREATE INDEX IF NOT EXISTS idx_fin_transactions_split_of ON fin_transactions(split_of) WHERE split_of IS NOT NULL;

	-- A lend is a receivable, not spending. source_transaction_id is the
	-- account outflow; repayments each own an account inflow. Keeping those
	-- ledger rows explicit makes bank and card balances reconcile while the
	-- outstanding principal remains a separate asset in net worth.
	CREATE TABLE IF NOT EXISTS fin_lends (
		id                    BIGSERIAL     PRIMARY KEY,
		user_id               UUID          NOT NULL REFERENCES users(id) ON DELETE CASCADE,
		source_account_id     BIGINT        NOT NULL REFERENCES fin_accounts(id) ON DELETE RESTRICT,
		source_transaction_id BIGINT        NOT NULL UNIQUE REFERENCES fin_transactions(id) ON DELETE RESTRICT,
		borrower              TEXT          NOT NULL,
		principal             NUMERIC(14,2) NOT NULL CHECK (principal > 0),
		description           TEXT          NOT NULL DEFAULT '',
		note                  TEXT          NOT NULL DEFAULT '',
		lent_at               TIMESTAMPTZ   NOT NULL,
		due_date              DATE,
		remind                BOOLEAN       NOT NULL DEFAULT FALSE,
		last_reminded_due_date DATE,
		-- 'lend' = money lent (the lend created its transaction);
		-- 'paid_for' = an existing expense marked as paid for someone.
		origin                TEXT          NOT NULL DEFAULT 'lend',
		created_at            TIMESTAMPTZ   NOT NULL DEFAULT NOW(),
		updated_at            TIMESTAMPTZ   NOT NULL DEFAULT NOW()
	);
	CREATE INDEX IF NOT EXISTS idx_fin_lends_user ON fin_lends(user_id, lent_at DESC);
	CREATE INDEX IF NOT EXISTS idx_fin_lends_due ON fin_lends(user_id, due_date) WHERE remind AND due_date IS NOT NULL;

	-- Derived from pinned settlements by db.RebalanceLends (never written
	-- directly): how much of a lend its pinned payments cover.
	CREATE TABLE IF NOT EXISTS fin_lend_repayments (
		id                     BIGSERIAL     PRIMARY KEY,
		user_id                UUID          NOT NULL REFERENCES users(id) ON DELETE CASCADE,
		lend_id                BIGINT        NOT NULL REFERENCES fin_lends(id) ON DELETE CASCADE,
		destination_account_id BIGINT        NOT NULL REFERENCES fin_accounts(id) ON DELETE RESTRICT,
		-- Not unique: one settlement credit can be spread across several lends.
		transaction_id         BIGINT        NOT NULL REFERENCES fin_transactions(id) ON DELETE RESTRICT,
		amount                 NUMERIC(14,2) NOT NULL CHECK (amount > 0),
		repaid_at              TIMESTAMPTZ   NOT NULL,
		note                   TEXT          NOT NULL DEFAULT '',
		created_at             TIMESTAMPTZ   NOT NULL DEFAULT NOW()
	);
	CREATE INDEX IF NOT EXISTS idx_fin_lend_repayments_lend ON fin_lend_repayments(lend_id, repaid_at);
	CREATE INDEX IF NOT EXISTS idx_fin_lend_repayments_txn ON fin_lend_repayments(transaction_id);

	-- A credit (or a forgive's writeoff) the user marked as a person paying
	-- them back. Every one reduces the person's total. lend_id pins it to one
	-- of their lends, which it pays off first; NULL means "toward the overall
	-- total" and no single lend shows it. A deleted lend drops its pins.
	CREATE TABLE IF NOT EXISTS fin_lend_settlements (
		id             BIGSERIAL   PRIMARY KEY,
		user_id        UUID        NOT NULL REFERENCES users(id) ON DELETE CASCADE,
		borrower       TEXT        NOT NULL,
		transaction_id BIGINT      NOT NULL UNIQUE REFERENCES fin_transactions(id) ON DELETE RESTRICT,
		lend_id        BIGINT      REFERENCES fin_lends(id) ON DELETE SET NULL,
		created_at     TIMESTAMPTZ NOT NULL DEFAULT NOW()
	);
	CREATE INDEX IF NOT EXISTS idx_fin_lend_settlements_borrower ON fin_lend_settlements(user_id, LOWER(BTRIM(borrower)));

	-- One-time prod patch (2026-10 pinned settlements). Delete once shipped.
	-- Repayments recorded straight against a lend become settlements pinned
	-- to it; settlements spread oldest-first become "overall" (their derived
	-- rows go). Blank titles get one, since a title is now required.
	ALTER TABLE fin_lend_settlements ADD COLUMN IF NOT EXISTS lend_id BIGINT REFERENCES fin_lends(id) ON DELETE SET NULL;
	INSERT INTO fin_lend_settlements (user_id, borrower, transaction_id, lend_id)
		SELECT r.user_id, l.borrower, r.transaction_id, r.lend_id FROM fin_lend_repayments r
		JOIN fin_lends l ON l.id = r.lend_id
		WHERE NOT EXISTS (SELECT 1 FROM fin_lend_settlements s WHERE s.transaction_id = r.transaction_id)
		ON CONFLICT (transaction_id) DO NOTHING;
	DELETE FROM fin_lend_repayments r USING fin_lend_settlements s
		WHERE s.transaction_id = r.transaction_id AND s.lend_id IS NULL;
	UPDATE fin_transactions t SET description = COALESCE(
		(SELECT 'Lent to ' || l.borrower FROM fin_lends l WHERE l.source_transaction_id = t.id),
		(SELECT 'From ' || s.borrower FROM fin_lend_settlements s WHERE s.transaction_id = t.id),
		(SELECT c.name FROM fin_categories c WHERE c.id = t.category_id),
		CASE t.type WHEN 'income' THEN 'Income' WHEN 'refund' THEN 'Refund'
			WHEN 'transfer_in' THEN 'Transfer' WHEN 'transfer_out' THEN 'Transfer' ELSE 'Expense' END)
		WHERE BTRIM(t.description) = '';
	UPDATE fin_lends l SET description = t.description FROM fin_transactions t
		WHERE t.id = l.source_transaction_id AND BTRIM(l.description) = '';

	-- Where each lend stands. repaid = what its pinned payments cover;
	-- outstanding = what's left of it, never more than the person's total
	-- (lends minus every payment, pinned or not), so once that total is
	-- ₹0 every lend of theirs is done. Read lend and person balances from
	-- here, never by summing repayments.
	CREATE OR REPLACE VIEW fin_lend_state AS
	WITH owed AS (
		SELECT user_id, LOWER(BTRIM(borrower)) AS k, SUM(principal) AS owed FROM fin_lends GROUP BY 1, 2
	), paid AS (
		SELECT s.user_id, LOWER(BTRIM(s.borrower)) AS k, SUM(t.amount) AS paid
		FROM fin_lend_settlements s JOIN fin_transactions t ON t.id = s.transaction_id GROUP BY 1, 2
	), pinned AS (
		SELECT lend_id, SUM(amount) AS repaid FROM fin_lend_repayments GROUP BY 1
	)
	SELECT l.id AS lend_id, l.user_id, o.k AS person,
		COALESCE(p.repaid, 0) AS repaid,
		LEAST(GREATEST(l.principal - COALESCE(p.repaid, 0), 0), GREATEST(o.owed - COALESCE(pd.paid, 0), 0)) AS outstanding
	FROM fin_lends l
	JOIN owed o ON o.user_id = l.user_id AND o.k = LOWER(BTRIM(l.borrower))
	LEFT JOIN paid pd ON pd.user_id = l.user_id AND pd.k = o.k
	LEFT JOIN pinned p ON p.lend_id = l.id;

	-- Money the user owes someone: the mirror of a lend, kept simple. Each row
	-- tags one transaction with a person. kind 'debt' (a borrow, or an owed row
	-- when no money moved) raises what the user owes them; kind 'payment' (a
	-- borrow_repayment, or the netoff half) lowers it. Totals are per person
	-- (case-insensitive name, as with lends), never per debt.
	CREATE TABLE IF NOT EXISTS fin_owed (
		id             BIGSERIAL   PRIMARY KEY,
		user_id        UUID        NOT NULL REFERENCES users(id) ON DELETE CASCADE,
		person         TEXT        NOT NULL,
		transaction_id BIGINT      NOT NULL UNIQUE REFERENCES fin_transactions(id) ON DELETE CASCADE,
		kind           TEXT        NOT NULL CHECK (kind IN ('debt','payment')),
		due_date       DATE,       -- when the user means to pay a debt back
		created_at     TIMESTAMPTZ NOT NULL DEFAULT NOW()
	);
	CREATE INDEX IF NOT EXISTS idx_fin_owed_person ON fin_owed(user_id, LOWER(BTRIM(person)));

	CREATE TABLE IF NOT EXISTS fin_budgets (
		id          BIGSERIAL   PRIMARY KEY,
		user_id     UUID        NOT NULL REFERENCES users(id) ON DELETE CASCADE,
		name        TEXT        NOT NULL DEFAULT '',
		-- Discrete: a budget never resets, so July and August are separate
		-- rows and editing one cannot rewrite the other's history. The window
		-- is nullable — a slate-scoped budget is defined by its slate, not by
		-- dates. See SLATES.md.
		start_date  DATE,
		end_date    DATE,
		total_amount NUMERIC(14,2) NOT NULL DEFAULT 0,
		created_at  TIMESTAMPTZ NOT NULL DEFAULT NOW()
	);
	CREATE UNIQUE INDEX IF NOT EXISTS uniq_fin_budgets_user_id ON fin_budgets(user_id,id);
	CREATE INDEX IF NOT EXISTS idx_fin_budgets_user ON fin_budgets(user_id);

	CREATE TABLE IF NOT EXISTS fin_budget_items (
		id          BIGSERIAL PRIMARY KEY,
		budget_id   BIGINT    NOT NULL REFERENCES fin_budgets(id) ON DELETE CASCADE,
		user_id     UUID      NOT NULL REFERENCES users(id) ON DELETE CASCADE,
		category_id BIGINT    REFERENCES fin_categories(id) ON DELETE SET NULL,
		amount      NUMERIC(14,2) NOT NULL DEFAULT 0,
		CONSTRAINT fk_fin_budget_item_budget_user FOREIGN KEY(user_id,budget_id) REFERENCES fin_budgets(user_id,id) ON DELETE CASCADE,
		CONSTRAINT fk_fin_budget_item_category_user FOREIGN KEY(user_id,category_id) REFERENCES fin_categories(user_id,id) ON DELETE SET NULL (category_id)
	);
	CREATE INDEX IF NOT EXISTS idx_fin_budget_items_budget ON fin_budget_items(budget_id);

	CREATE TABLE IF NOT EXISTS fin_investments (
		id              BIGSERIAL   PRIMARY KEY,
		user_id         UUID        NOT NULL REFERENCES users(id) ON DELETE CASCADE,
		name            TEXT        NOT NULL DEFAULT '',
		type            TEXT        NOT NULL DEFAULT 'sip',
		account_id      BIGINT      REFERENCES fin_accounts(id) ON DELETE SET NULL,
		invested_amount NUMERIC(14,2) NOT NULL DEFAULT 0,
		current_value   NUMERIC(14,2) NOT NULL DEFAULT 0,
		monthly_amount  NUMERIC(14,2) NOT NULL DEFAULT 0,
		frequency       TEXT        NOT NULL DEFAULT 'monthly',
		start_date      DATE,
		maturity_date   DATE,
		expected_return NUMERIC(8,4) NOT NULL DEFAULT 0,
		-- auto_debit: cron posts the contribution txn from account_id each
		-- cycle (next_debit_date advances per frequency; see
		-- investments_cron.go and fin_investment_contributions).
		auto_debit      BOOLEAN     NOT NULL DEFAULT FALSE,
		next_debit_date DATE,
		anchor_day      INTEGER,
		notes           TEXT        NOT NULL DEFAULT '',
		last_updated    TIMESTAMPTZ NOT NULL DEFAULT NOW(),
		created_at      TIMESTAMPTZ NOT NULL DEFAULT NOW(),
		CONSTRAINT fk_fin_investment_account_user FOREIGN KEY(user_id,account_id) REFERENCES fin_accounts(user_id,id) ON DELETE SET NULL (account_id)
	);
	CREATE INDEX IF NOT EXISTS idx_fin_investments_user ON fin_investments(user_id);

	CREATE TABLE IF NOT EXISTS fin_virtual_savings (
		id             BIGSERIAL   PRIMARY KEY,
		user_id        UUID        NOT NULL REFERENCES users(id) ON DELETE CASCADE,
		account_id     BIGINT      NOT NULL REFERENCES fin_accounts(id) ON DELETE CASCADE,
		name           TEXT        NOT NULL DEFAULT '',
		target_amount  NUMERIC(14,2) NOT NULL DEFAULT 0,
		current_amount NUMERIC(14,2) NOT NULL DEFAULT 0,
		color          TEXT        NOT NULL DEFAULT '#2D5A4F',
		created_at     TIMESTAMPTZ NOT NULL DEFAULT NOW()
	);
	CREATE INDEX IF NOT EXISTS idx_fin_virtual_savings_user ON fin_virtual_savings(user_id);

	-- One reminder per card bill and kind ('upcoming', 'missed'), so the
	-- sweep tells about a bill once (ProcessCardBillCron).
	CREATE TABLE IF NOT EXISTS fin_card_bill_alerts (
		user_id    UUID        NOT NULL REFERENCES users(id) ON DELETE CASCADE,
		account_id BIGINT      NOT NULL REFERENCES fin_accounts(id) ON DELETE CASCADE,
		kind       TEXT        NOT NULL,
		due_date   DATE        NOT NULL,
		created_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
		PRIMARY KEY (account_id, kind, due_date)
	);

	CREATE TABLE IF NOT EXISTS fin_networth_snapshots (
		id            BIGSERIAL PRIMARY KEY,
		user_id       UUID      NOT NULL REFERENCES users(id) ON DELETE CASCADE,
		snapshot_date DATE      NOT NULL,
		assets        NUMERIC(14,2) NOT NULL DEFAULT 0,
		liabilities   NUMERIC(14,2) NOT NULL DEFAULT 0,
		net_worth     NUMERIC(14,2) NOT NULL DEFAULT 0,
		UNIQUE(user_id, snapshot_date)
	);
	CREATE INDEX IF NOT EXISTS idx_fin_networth_user ON fin_networth_snapshots(user_id);

	-- kind: 'subscription' (fixed amount, may auto_renew = cron posts the
	-- txn) or 'bill' (variable amount unknown upfront, e.g. electricity —
	-- amount is an optional estimate, user marks paid with the actual).
	-- remind_task: opt-in — when on (and not auto_renew) the biller cron
	-- spawns one bill-pay reminder task per due cycle.
	CREATE TABLE IF NOT EXISTS fin_billers (
		id              BIGSERIAL   PRIMARY KEY,
		user_id         UUID        NOT NULL REFERENCES users(id) ON DELETE CASCADE,
		name            TEXT        NOT NULL DEFAULT '',
		kind            TEXT        NOT NULL DEFAULT 'subscription',
		amount          NUMERIC(14,2) NOT NULL DEFAULT 0,
		frequency       TEXT        NOT NULL DEFAULT 'monthly',
		next_due_date   DATE        NOT NULL,
		anchor_day      INTEGER,
		account_id      BIGINT      REFERENCES fin_accounts(id) ON DELETE SET NULL,
		category_id     BIGINT      REFERENCES fin_categories(id) ON DELETE SET NULL,
		auto_renew      BOOLEAN     NOT NULL DEFAULT FALSE,
		remind_task     BOOLEAN     NOT NULL DEFAULT FALSE,
		alert_days      INTEGER     NOT NULL DEFAULT 3,
		color           TEXT        NOT NULL DEFAULT '#2D5A4F',
		notes           TEXT        NOT NULL DEFAULT '',
		archived        BOOLEAN     NOT NULL DEFAULT FALSE,
		income          BOOLEAN     NOT NULL DEFAULT FALSE,  -- money expected in (Salary), not a payment out
		bill_day        INTEGER,  -- a varying bill's day of the month its bill comes (null = none): Due from then (db.RecurringBillDate)
		in_parts        BOOLEAN     NOT NULL DEFAULT FALSE,  -- paid in parts: payments add up on the open bill until it's marked done (db.PayRecurring)
		last_run_at     TIMESTAMPTZ,
		created_at      TIMESTAMPTZ NOT NULL DEFAULT NOW(),
		updated_at      TIMESTAMPTZ NOT NULL DEFAULT NOW(),
		CONSTRAINT fk_fin_biller_account_user FOREIGN KEY(user_id,account_id) REFERENCES fin_accounts(user_id,id) ON DELETE SET NULL (account_id),
		CONSTRAINT fk_fin_biller_category_user FOREIGN KEY(user_id,category_id) REFERENCES fin_categories(user_id,id) ON DELETE SET NULL (category_id)
	);
	CREATE INDEX IF NOT EXISTS idx_fin_billers_user ON fin_billers(user_id);
	CREATE INDEX IF NOT EXISTS idx_fin_billers_due ON fin_billers(user_id, next_due_date) WHERE archived = FALSE;

	-- "Make it recurring?" suggestions the owner dismissed ("It doesn't
	-- repeat"); key = income:title:account (db.RecurringSuggestions).
	CREATE TABLE IF NOT EXISTS fin_recurring_dismissed (
		user_id    UUID        NOT NULL REFERENCES users(id) ON DELETE CASCADE,
		key        TEXT        NOT NULL,
		created_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
		PRIMARY KEY (user_id, key)
	);

	CREATE TABLE IF NOT EXISTS fin_biller_payments (
		id          BIGSERIAL   PRIMARY KEY,
		user_id     UUID        NOT NULL REFERENCES users(id) ON DELETE CASCADE,
		biller_id   BIGINT      NOT NULL REFERENCES fin_billers(id) ON DELETE CASCADE,
		due_date    DATE        NOT NULL,
		paid_date   DATE        NOT NULL,
		amount      NUMERIC(14,2) NOT NULL DEFAULT 0,
		auto        BOOLEAN     NOT NULL DEFAULT FALSE,
		done        BOOLEAN     NOT NULL DEFAULT TRUE,  -- false: a bill paid in parts, still open (amount = its parts so far)
		created_at  TIMESTAMPTZ NOT NULL DEFAULT NOW(),
		UNIQUE(biller_id, due_date)
	);
	CREATE INDEX IF NOT EXISTS idx_fin_biller_payments_user ON fin_biller_payments(user_id);

	CREATE TABLE IF NOT EXISTS fin_biller_alerts (
		id          BIGSERIAL   PRIMARY KEY,
		user_id     UUID        NOT NULL REFERENCES users(id) ON DELETE CASCADE,
		biller_id   BIGINT      NOT NULL REFERENCES fin_billers(id) ON DELETE CASCADE,
		kind        TEXT        NOT NULL,
		due_date    DATE        NOT NULL,
		seen        BOOLEAN     NOT NULL DEFAULT FALSE,
		created_at  TIMESTAMPTZ NOT NULL DEFAULT NOW(),
		UNIQUE(biller_id, kind, due_date)
	);
	CREATE INDEX IF NOT EXISTS idx_fin_biller_alerts_user ON fin_biller_alerts(user_id, seen);

	-- Links payments to their transactions — both the txn a payment
	-- created and any pre-existing txns the user attached instead.
	CREATE TABLE IF NOT EXISTS fin_biller_payment_txns (
		payment_id BIGINT NOT NULL REFERENCES fin_biller_payments(id) ON DELETE CASCADE,
		txn_id     BIGINT NOT NULL REFERENCES fin_transactions(id) ON DELETE CASCADE,
		PRIMARY KEY (payment_id, txn_id)
	);

	-- System paths (biller autopay, investment auto-debit, statement import,
	-- takeout restore) omit slate_id entirely. This fills it with the user's
	-- Plain slate, so "ambient money is normal life" is enforced in one place
	-- instead of being repeated — and forgotten — at every call site.
	CREATE OR REPLACE FUNCTION fin_txn_default_slate() RETURNS trigger AS $fn$
	BEGIN
		IF NEW.slate_id IS NULL THEN
			SELECT id INTO NEW.slate_id FROM fin_slates
				WHERE user_id = NEW.user_id AND is_plain;
		END IF;
		RETURN NEW;
	END $fn$ LANGUAGE plpgsql;
	CREATE OR REPLACE TRIGGER trg_fin_txn_default_slate BEFORE INSERT ON fin_transactions
		FOR EACH ROW EXECUTE FUNCTION fin_txn_default_slate();

	-- Every spend and income row has a category: with none (any writer, or
	-- its category deleted) it gets the kind's Unknown. Lends, paybacks and
	-- transfers don't need one. Skipped while the user is being deleted.
	CREATE OR REPLACE FUNCTION fin_txn_default_category() RETURNS trigger AS $fn$
	BEGIN
		IF NEW.category_id IS NULL AND NEW.type IN ('expense','writeoff','refund','income')
		   AND EXISTS (SELECT 1 FROM users WHERE id = NEW.user_id) THEN
			NEW.category_id := fin_category_fallback(NEW.user_id, CASE WHEN NEW.type = 'income' THEN 'income' ELSE 'expense' END);
		END IF;
		RETURN NEW;
	END $fn$ LANGUAGE plpgsql;
	CREATE OR REPLACE TRIGGER trg_fin_txn_default_category BEFORE INSERT OR UPDATE OF category_id, type ON fin_transactions
		FOR EACH ROW EXECUTE FUNCTION fin_txn_default_category();

	-- Which slates a budget counts. No rows = Plain only.
	CREATE TABLE IF NOT EXISTS fin_budget_slates (
		budget_id BIGINT NOT NULL REFERENCES fin_budgets(id) ON DELETE CASCADE,
		user_id   UUID   NOT NULL REFERENCES users(id) ON DELETE CASCADE,
		slate_id  BIGINT NOT NULL REFERENCES fin_slates(id) ON DELETE CASCADE,
		PRIMARY KEY (budget_id, slate_id),
		CONSTRAINT fk_fin_budget_slate_budget_user FOREIGN KEY(user_id,budget_id) REFERENCES fin_budgets(user_id,id) ON DELETE CASCADE,
		CONSTRAINT fk_fin_budget_slate_user FOREIGN KEY(user_id,slate_id) REFERENCES fin_slates(user_id,id) ON DELETE CASCADE
	);

	-- One row per auto-debited investment cycle; UNIQUE key is the
	-- idempotency gate (mirrors fin_biller_payments).
	CREATE TABLE IF NOT EXISTS fin_investment_contributions (
		id            BIGSERIAL   PRIMARY KEY,
		user_id       UUID        NOT NULL REFERENCES users(id) ON DELETE CASCADE,
		investment_id BIGINT      NOT NULL REFERENCES fin_investments(id) ON DELETE CASCADE,
		txn_id        BIGINT      REFERENCES fin_transactions(id) ON DELETE SET NULL,
		due_date      DATE        NOT NULL,
		amount        NUMERIC(14,2) NOT NULL DEFAULT 0,
		auto          BOOLEAN     NOT NULL DEFAULT TRUE,
		created_at    TIMESTAMPTZ NOT NULL DEFAULT NOW(),
		UNIQUE(investment_id, due_date)
	);
	CREATE INDEX IF NOT EXISTS idx_fin_inv_contrib_user ON fin_investment_contributions(user_id);

	-- investment_id: a Transfer into an investment (an RD instalment, a SIP).
	-- One transfer_out row on the paying account, no transfer_in leg, since
	-- an investment isn't an account; db.TransferToInvestment adds it to the
	-- invested amount. Added here, after fin_investments, for the FK; this
	-- also brings prod's table up to date.
	ALTER TABLE fin_transactions ADD COLUMN IF NOT EXISTS investment_id BIGINT REFERENCES fin_investments(id) ON DELETE SET NULL;
	CREATE INDEX IF NOT EXISTS idx_fin_transactions_investment ON fin_transactions(investment_id) WHERE investment_id IS NOT NULL;

	-- ─── Insights / Themes / AI ───────────────────────────────────────
	CREATE TABLE IF NOT EXISTS insights (
		id           BIGSERIAL   PRIMARY KEY,
		user_id      UUID        NOT NULL REFERENCES users(id) ON DELETE CASCADE,
		window_key   TEXT        NOT NULL,
		kind         TEXT        NOT NULL,
		title        TEXT        NOT NULL DEFAULT '',
		body         TEXT        NOT NULL DEFAULT '',
		score        NUMERIC(8,4) NOT NULL DEFAULT 0,
		evidence     JSONB       NOT NULL DEFAULT '{}'::jsonb,
		pinned       BOOLEAN     NOT NULL DEFAULT FALSE,
		dismissed_at TIMESTAMPTZ,
		generated_at TIMESTAMPTZ NOT NULL DEFAULT NOW()
	);
	CREATE INDEX IF NOT EXISTS idx_insights_user ON insights(user_id, generated_at DESC);

	CREATE TABLE IF NOT EXISTS insight_runs (
		id        BIGSERIAL   PRIMARY KEY,
		user_id   UUID        NOT NULL REFERENCES users(id) ON DELETE CASCADE,
		window_key TEXT       NOT NULL,
		status    TEXT        NOT NULL DEFAULT 'ok',
		notes     TEXT        NOT NULL DEFAULT '',
		run_at    TIMESTAMPTZ NOT NULL DEFAULT NOW()
	);
	CREATE INDEX IF NOT EXISTS idx_insight_runs_user ON insight_runs(user_id, window_key, run_at DESC);

	CREATE TABLE IF NOT EXISTS user_themes (
		id         BIGSERIAL   PRIMARY KEY,
		user_id    UUID        NOT NULL REFERENCES users(id) ON DELETE CASCADE,
		name       TEXT        NOT NULL DEFAULT '',
		source     TEXT        NOT NULL DEFAULT 'ai',
		seeds      JSONB       NOT NULL DEFAULT '{}'::jsonb,
		prompt     TEXT        NOT NULL DEFAULT '',
		mode_pref  TEXT        NOT NULL DEFAULT 'auto',
		is_active  BOOLEAN     NOT NULL DEFAULT FALSE,
		created_at TIMESTAMPTZ NOT NULL DEFAULT NOW()
	);
	CREATE INDEX IF NOT EXISTS idx_user_themes_user ON user_themes(user_id);
	CREATE UNIQUE INDEX IF NOT EXISTS uniq_user_active_theme
		ON user_themes(user_id) WHERE is_active = TRUE;

	CREATE TABLE IF NOT EXISTS ai_sessions (
		id         BIGSERIAL   PRIMARY KEY,
		user_id    UUID        NOT NULL REFERENCES users(id) ON DELETE CASCADE,
		title      TEXT        NOT NULL DEFAULT '',
		messages   JSONB       NOT NULL DEFAULT '[]'::jsonb,
		created_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
		updated_at TIMESTAMPTZ NOT NULL DEFAULT NOW()
	);
	CREATE INDEX IF NOT EXISTS idx_ai_sessions_user ON ai_sessions(user_id, updated_at DESC);

	CREATE TABLE IF NOT EXISTS thinking_projects (
		id             BIGSERIAL   PRIMARY KEY,
		user_id        UUID        NOT NULL REFERENCES users(id) ON DELETE CASCADE,
		title          TEXT        NOT NULL DEFAULT '',
		description    TEXT        NOT NULL DEFAULT '',
		thesis         TEXT        NOT NULL DEFAULT '',
		gap_questions  JSONB       NOT NULL DEFAULT '[]'::jsonb,
		synthesized_at TIMESTAMPTZ,
		context_updated_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
		created_at     TIMESTAMPTZ NOT NULL DEFAULT NOW(),
		updated_at     TIMESTAMPTZ NOT NULL DEFAULT NOW()
	);
	CREATE INDEX IF NOT EXISTS idx_thinking_projects_user ON thinking_projects(user_id, updated_at DESC);

	CREATE TABLE IF NOT EXISTS thinking_cards (
		id            BIGSERIAL   PRIMARY KEY,
		project_id    BIGINT      NOT NULL REFERENCES thinking_projects(id) ON DELETE CASCADE,
		user_id       UUID        NOT NULL REFERENCES users(id) ON DELETE CASCADE,
		kind          TEXT        NOT NULL DEFAULT 'note',
		content       TEXT        NOT NULL DEFAULT '',
		ai_enrichment JSONB       NOT NULL DEFAULT '{}'::jsonb,
		enriched_at   TIMESTAMPTZ,
		status        TEXT        NOT NULL DEFAULT 'open',
		closed_at     TIMESTAMPTZ,
		created_at    TIMESTAMPTZ NOT NULL DEFAULT NOW(),
		updated_at    TIMESTAMPTZ NOT NULL DEFAULT NOW()
	);
	CREATE INDEX IF NOT EXISTS idx_thinking_cards_project ON thinking_cards(project_id, created_at DESC);
	CREATE INDEX IF NOT EXISTS idx_thinking_cards_user ON thinking_cards(user_id);

	CREATE TABLE IF NOT EXISTS thinking_card_events (
		id         BIGSERIAL   PRIMARY KEY,
		card_id    BIGINT      NOT NULL REFERENCES thinking_cards(id) ON DELETE CASCADE,
		user_id    UUID        NOT NULL REFERENCES users(id) ON DELETE CASCADE,
		kind       TEXT        NOT NULL,
		body       TEXT        NOT NULL DEFAULT '',
		created_at TIMESTAMPTZ NOT NULL DEFAULT NOW()
	);
	CREATE INDEX IF NOT EXISTS idx_thinking_card_events_card ON thinking_card_events(card_id, id);

	-- ─── Task audit trail ─────────────────────────────────────────────
	-- One row per tracked mutation, surfaced as a GitHub-style timeline in
	-- the task detail drawer. kind ∈ created|status|title|list. Note/body
	-- edits are deliberately NOT tracked. Distinct from task_due_history,
	-- which records due-date misses with different semantics.
	CREATE TABLE IF NOT EXISTS task_events (
		id         BIGSERIAL   PRIMARY KEY,
		user_id    UUID        NOT NULL REFERENCES users(id) ON DELETE CASCADE,
		task_id    BIGINT      NOT NULL REFERENCES tasks(id) ON DELETE CASCADE,
		kind       TEXT        NOT NULL,
		from_val   TEXT        NOT NULL DEFAULT '',
		to_val     TEXT        NOT NULL DEFAULT '',
		created_at TIMESTAMPTZ NOT NULL DEFAULT NOW()
	);
	CREATE INDEX IF NOT EXISTS idx_task_events_task ON task_events(task_id, created_at);

	-- ─── Tasks: multiple reminders ────────────────────────────────────
	-- The legacy single reminder (tasks.remind + scheduled_at) only fires on
	-- the task's own time. task_reminders lets a task carry any number of
	-- reminder instants on any date. sent_at is the idempotency sentinel
	-- (NULL = unsent), mirroring tasks.reminded_at; Cloud Tasks and the safety
	-- sweep stamp it.
	CREATE TABLE IF NOT EXISTS task_reminders (
		id         BIGSERIAL   PRIMARY KEY,
		user_id    UUID        NOT NULL REFERENCES users(id) ON DELETE CASCADE,
		task_id    BIGINT      NOT NULL REFERENCES tasks(id) ON DELETE CASCADE,
		remind_at  TIMESTAMPTZ NOT NULL,
		sent_at    TIMESTAMPTZ,
		claimed_until TIMESTAMPTZ,
		created_at TIMESTAMPTZ NOT NULL DEFAULT NOW()
	);
	CREATE INDEX IF NOT EXISTS idx_task_reminders_task ON task_reminders(task_id);
	CREATE INDEX IF NOT EXISTS idx_task_reminders_due  ON task_reminders(remind_at) WHERE sent_at IS NULL;

	-- ─── Tasks: attached images ───────────────────────────────────────
	-- filename is the object under the user's uploads/ in storage, served
	-- by GET /api/uploads/{filename}. Deleting the task deletes the files.
	CREATE TABLE IF NOT EXISTS task_attachments (
		id           BIGSERIAL   PRIMARY KEY,
		user_id      UUID        NOT NULL REFERENCES users(id) ON DELETE CASCADE,
		task_id      BIGINT      NOT NULL REFERENCES tasks(id) ON DELETE CASCADE,
		filename     TEXT        NOT NULL,
		content_type TEXT        NOT NULL DEFAULT '',
		created_at   TIMESTAMPTZ NOT NULL DEFAULT NOW()
	);
	CREATE INDEX IF NOT EXISTS idx_task_attachments_task ON task_attachments(task_id, id);

	-- Every message the phone captured (bank SMS, an app's notification) and
	-- what Sajni did with it. It is the memory behind "one real payment, one
	-- row": the reference and which channel reported which transaction, kept
	-- past any time window. text is the raw message, cleared after 30 days
	-- (the parsed fields stay); rows go after a year.
	-- outcome: created | absorbed (another copy of txn_id) | confirmed (an
	-- instalment Sajni posted) | asked | review (no account) | ignored (not
	-- money moving) | failed.
	CREATE TABLE IF NOT EXISTS fin_captures (
		id           BIGSERIAL   PRIMARY KEY,
		user_id      UUID        NOT NULL REFERENCES users(id) ON DELETE CASCADE,
		source       TEXT        NOT NULL DEFAULT 'sms',   -- sms | notification
		channel      TEXT        NOT NULL DEFAULT '',      -- 'sms', an app's package, or a mail app's package/from/subject
		sender_label TEXT        NOT NULL DEFAULT '',      -- shown: "bank SMS", "GPay", "Gmail"
		text         TEXT,
		text_hash    TEXT        NOT NULL DEFAULT '',
		received_at  TIMESTAMPTZ NOT NULL DEFAULT NOW(),
		ref          TEXT        NOT NULL DEFAULT '',
		amount       NUMERIC(14,2) NOT NULL DEFAULT 0,
		type         TEXT        NOT NULL DEFAULT '',
		description  TEXT        NOT NULL DEFAULT '',
		account_id   BIGINT      REFERENCES fin_accounts(id) ON DELETE SET NULL,
		outcome      TEXT        NOT NULL DEFAULT '',
		reason       TEXT        NOT NULL DEFAULT '',
		txn_id       BIGINT      REFERENCES fin_transactions(id) ON DELETE SET NULL,
		suggestion   TEXT        NOT NULL DEFAULT '',      -- one-tap offered, e.g. "settle:Papa"
		suggestion_taken TIMESTAMPTZ,                      -- when the owner tapped it
		own_money    BOOLEAN     NOT NULL DEFAULT FALSE,   -- the message says it moved between the owner's own accounts
		receipt      BOOLEAN     NOT NULL DEFAULT FALSE,   -- a shop's own receipt (Google Play, Uber): never makes a row by itself
		account_hint TEXT        NOT NULL DEFAULT '',      -- the account as the message names it ("Zomato Money", "7287")
		created_at   TIMESTAMPTZ NOT NULL DEFAULT NOW()
	);
	CREATE INDEX IF NOT EXISTS idx_fin_captures_user ON fin_captures(user_id, created_at DESC);
	CREATE INDEX IF NOT EXISTS idx_fin_captures_ref ON fin_captures(user_id, ref) WHERE ref <> '';
	CREATE INDEX IF NOT EXISTS idx_fin_captures_hash ON fin_captures(user_id, text_hash);
	CREATE INDEX IF NOT EXISTS idx_fin_captures_txn ON fin_captures(txn_id) WHERE txn_id IS NOT NULL;

	-- ─── Finance: learned merchant → category ─────────────────────────
	-- Remember the category the user files a given merchant under, so the
	-- next shared SMS for that merchant pre-fills the category without an AI
	-- call. merchant is the lowercased transaction description; one row per
	-- (user, merchant). Category FK clears the row's target if the category
	-- is later deleted (the rule just stops applying).
	CREATE TABLE IF NOT EXISTS fin_merchant_categories (
		user_id     UUID        NOT NULL REFERENCES users(id) ON DELETE CASCADE,
		merchant    TEXT        NOT NULL,
		category_id BIGINT      NOT NULL REFERENCES fin_categories(id) ON DELETE CASCADE,
		updated_at  TIMESTAMPTZ NOT NULL DEFAULT NOW(),
		PRIMARY KEY (user_id, merchant)
	);

	-- ─── Finance: payee → a person in People ──────────────────────────
	-- The bank's name for someone the owner lends to ("Ronak Arvind Shah" is
	-- Papa). Learned when a captured credit is marked as paid back by them;
	-- a later credit from that name offers "Paid back: Papa" in one tap.
	CREATE TABLE IF NOT EXISTS fin_payee_people (
		user_id    UUID        NOT NULL REFERENCES users(id) ON DELETE CASCADE,
		payee      TEXT        NOT NULL,
		person     TEXT        NOT NULL,
		updated_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
		PRIMARY KEY (user_id, payee)
	);

	-- ─── Finance: payee → the owner's name for it ─────────────────────
	-- The owner names payees by place: Kotak says "Bhola Khan", the owner
	-- says "Sewri". Learned when the owner renames a captured row (payee =
	-- the name the capture read, lowercased). One payee can be several
	-- things by amount: Salman is "Office Smoke" at ₹22 and "Salman's shop"
	-- at ₹60, so each title keeps the amount it was last used at and a new
	-- capture takes the title whose amount is nearest. category_id comes
	-- along (NULL keeps the usual category guess). A title applies once the
	-- owner has given it on two different payments (uses ≥ 2), so a one-off
	-- title ("Dinner with Rahul") never renames the restaurant's next bill.
	CREATE TABLE IF NOT EXISTS fin_payee_names (
		user_id     UUID          NOT NULL REFERENCES users(id) ON DELETE CASCADE,
		payee       TEXT          NOT NULL,
		kind        TEXT          NOT NULL,  -- expense | income
		title       TEXT          NOT NULL,
		amount      NUMERIC(14,2) NOT NULL,
		category_id BIGINT        REFERENCES fin_categories(id) ON DELETE SET NULL,
		uses        INT           NOT NULL DEFAULT 1,  -- different payments it was given on
		last_txn_id BIGINT,
		updated_at  TIMESTAMPTZ   NOT NULL DEFAULT NOW(),
		PRIMARY KEY (user_id, payee, kind, title)
	);

	-- ─── Finance: payee → a transfer with one of the owner's accounts ──
	-- "SNEHIL RONAK SHAH" on a Kotak debit is the owner loading UPI Lite.
	-- Learned when the owner turns a captured row into a transfer
	-- (db.MakeTransfer); kind is the captured direction. A later capture
	-- from that payee is filed as the same transfer once it was made on two
	-- payments, or on one when the message said it was the owner's own money.
	CREATE TABLE IF NOT EXISTS fin_payee_transfers (
		user_id     UUID        NOT NULL REFERENCES users(id) ON DELETE CASCADE,
		payee       TEXT        NOT NULL,
		kind        TEXT        NOT NULL,  -- expense (money out) | income (money in)
		account_id  BIGINT      NOT NULL REFERENCES fin_accounts(id) ON DELETE CASCADE,
		own         BOOLEAN     NOT NULL DEFAULT FALSE,
		uses        INT         NOT NULL DEFAULT 1,
		last_txn_id BIGINT,
		updated_at  TIMESTAMPTZ NOT NULL DEFAULT NOW(),
		PRIMARY KEY (user_id, payee, kind)
	);

	-- ─── Finance: accounts the owner doesn't track ────────────────────
	-- "Don't track" on a capture's review prompt: messages naming this
	-- account (Zomato Money, a Pluxee card) are ignored instead of asked.
	-- hint is the account as messages name it, lowercased.
	CREATE TABLE IF NOT EXISTS fin_capture_ignores (
		user_id    UUID        NOT NULL REFERENCES users(id) ON DELETE CASCADE,
		hint       TEXT        NOT NULL,
		label      TEXT        NOT NULL DEFAULT '',
		created_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
		PRIMARY KEY (user_id, hint)
	);

	-- ─── Push devices (FCM) ───────────────────────────────────────────
	-- One row per registered native device token. Notifications go to BOTH
	-- channels: every live token gets push, email goes out regardless.
	-- Invalid tokens are pruned by the sender on FCM UNREGISTERED. token is
	-- the PK so a device that re-registers under a different user moves over.
	CREATE TABLE IF NOT EXISTS push_devices (
		token        TEXT        PRIMARY KEY,
		user_id      UUID        NOT NULL REFERENCES users(id) ON DELETE CASCADE,
		platform     TEXT        NOT NULL DEFAULT 'android',
		created_at   TIMESTAMPTZ NOT NULL DEFAULT NOW(),
		last_seen_at TIMESTAMPTZ NOT NULL DEFAULT NOW()
	);
	CREATE INDEX IF NOT EXISTS idx_push_devices_user ON push_devices(user_id);

	-- What each user's Gemini calls cost per UTC day, from the model's usage
	-- numbers; the AI limiter refuses calls past the daily budget
	-- (api/ailimit.go). Rows older than 90 days are pruned by the sweep.
	CREATE TABLE IF NOT EXISTS ai_spend (
		user_id     UUID    NOT NULL REFERENCES users(id) ON DELETE CASCADE,
		day         DATE    NOT NULL,
		cost_micros BIGINT  NOT NULL DEFAULT 0,
		calls       INTEGER NOT NULL DEFAULT 0,
		PRIMARY KEY (user_id, day)
	);

	-- The AI usage ledger: one row per model call (internal/ai/ledger.go),
	-- kept a year (the quarter-hour sweep drops older rows). Token counts
	-- and an estimate of where the input went; never the prompt itself.
	CREATE TABLE IF NOT EXISTS ai_calls (
		id              BIGSERIAL PRIMARY KEY,
		user_id         UUID REFERENCES users(id) ON DELETE CASCADE, -- NULL: no user known
		at              TIMESTAMPTZ NOT NULL,
		kind            TEXT NOT NULL,            -- chat, palette, parse_text, categorize, …
		model           TEXT NOT NULL,
		thinking        TEXT NOT NULL DEFAULT '', -- low / medium / high; '' when none
		turn_id         TEXT,                     -- a chat question's rounds share one
		round           INTEGER,
		in_tokens       INTEGER NOT NULL DEFAULT 0, -- cached ones included
		cached_tokens   INTEGER NOT NULL DEFAULT 0,
		out_tokens      INTEGER NOT NULL DEFAULT 0,
		thinking_tokens INTEGER NOT NULL DEFAULT 0,
		cost_usd        DOUBLE PRECISION NOT NULL DEFAULT 0, -- list price at the time
		parts           JSONB,  -- input tokens by part: system, tools, now, history, turn, message
		tools_declared  INTEGER NOT NULL DEFAULT 0,
		groups          TEXT[] NOT NULL DEFAULT '{}',
		calls           TEXT[] NOT NULL DEFAULT '{}', -- tools the model called
		results         JSONB,  -- tool → estimated tokens it returned
		finish          TEXT,
		confidence      DOUBLE PRECISION, -- Decisions API
		ok              BOOLEAN NOT NULL,
		error           TEXT,
		ms              INTEGER NOT NULL DEFAULT 0
	);
	CREATE INDEX IF NOT EXISTS idx_ai_calls_at ON ai_calls(at);
	CREATE INDEX IF NOT EXISTS idx_ai_calls_user ON ai_calls(user_id, at DESC);

	-- Weekly database backups to the blob bucket (internal/backup), one row
	-- per run; the scheduled sweep claims a run when the last one is a week old.
	CREATE TABLE IF NOT EXISTS db_backups (
		id          BIGSERIAL   PRIMARY KEY,
		started_at  TIMESTAMPTZ NOT NULL,
		finished_at TIMESTAMPTZ,
		prefix      TEXT        NOT NULL DEFAULT '',
		tables      INTEGER     NOT NULL DEFAULT 0,
		row_count   BIGINT      NOT NULL DEFAULT 0,
		bytes       BIGINT      NOT NULL DEFAULT 0,
		error       TEXT        NOT NULL DEFAULT ''
	);

	-- A change sent with an Idempotency-Key (the Android offline outbox) runs
	-- once: a retry replays the stored reply. status 0 = still running.
	-- Rows older than a month are pruned as new ones arrive (api/idempotency.go).
	CREATE TABLE IF NOT EXISTS idempotency_keys (
		user_id    UUID        NOT NULL REFERENCES users(id) ON DELETE CASCADE,
		key        TEXT        NOT NULL,
		status     INTEGER     NOT NULL DEFAULT 0,
		body       BYTEA       NOT NULL DEFAULT '',
		created_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
		PRIMARY KEY (user_id, key)
	);

	-- Category names are case-insensitive within each kind.
	CREATE UNIQUE INDEX IF NOT EXISTS uq_fin_categories_user_kind_name
	ON fin_categories (user_id, kind,
		(CASE WHEN LOWER(BTRIM(name)) IN ('other','others') THEN 'others' ELSE LOWER(BTRIM(name)) END));
	`
	if _, err := d.Exec(schema); err != nil {
		return err
	}
	return nil
}
