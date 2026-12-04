package api

import (
	"context"
	"errors"
	"net/http"
	"sajni/internal/postercolor"
	"time"

	"github.com/rs/zerolog/log"

	"sajni/internal/backup"
)

// RegisterScheduledNotificationHandler mounts the one Cloud Scheduler target
// for date-driven user notifications. Exact task reminders still use Cloud
// Tasks; this sweep covers local-calendar work and is safe to retry.
func RegisterScheduledNotificationHandler(mux *http.ServeMux, deps Deps) {
	mux.HandleFunc("POST /internal/notifications/run", scheduledNotificationHandler(deps))
}

func scheduledNotificationHandler(deps Deps) http.HandlerFunc {
	expected := deps.Reminders.CronSecret
	return func(w http.ResponseWriter, r *http.Request) {
		if expected == "" || r.Header.Get("X-Reminder-Cron") != expected {
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		result, err := ProcessScheduledNotifications(r.Context(), deps)
		if err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		writeJSON(w, http.StatusOK, result)
	}
}

// ProcessScheduledNotifications intentionally runs every processor even when
// one fails. Their database stamps/unique keys are independent, so a biller
// error must not prevent a movie email or a task digest for another user.
func ProcessScheduledNotifications(ctx context.Context, deps Deps) (map[string]int, error) {
	result := map[string]int{}
	var jobErrors []error

	reminded, graduated, err := ProcessMediaReleaseCron(ctx, deps)
	result["movie_reminders"] = reminded
	result["movies_graduated"] = graduated
	if err != nil {
		jobErrors = append(jobErrors, err)
	}

	weekly, monthly, err := ProcessDigestCron(ctx, deps)
	result["weekly_digests"] = weekly
	result["monthly_digests"] = monthly
	if err != nil {
		jobErrors = append(jobErrors, err)
	}

	autoPaid, billerAlerts, err := ProcessBillerCron(ctx, deps)
	result["billers_auto_paid"] = autoPaid
	result["biller_alerts"] = billerAlerts
	if err != nil {
		jobErrors = append(jobErrors, err)
	}

	investments, err := ProcessInvestmentDebits(ctx, deps)
	result["investment_debits"] = investments
	if err != nil {
		jobErrors = append(jobErrors, err)
	}

	repeated, err := ProcessRepeatingTasks(ctx, deps)
	result["tasks_repeated"] = repeated
	if err != nil {
		jobErrors = append(jobErrors, err)
	}

	// Posters still without a colour (new, changed, or the first run).
	colorCtx, cancelColor := context.WithTimeout(ctx, 45*time.Second)
	colored, err := postercolor.Fill(colorCtx, deps.DB.DB, 60)
	cancelColor()
	result["posters_colored"] = colored
	if err != nil {
		jobErrors = append(jobErrors, err)
	}

	purged, err := purgeCaptureText(ctx, deps.DB)
	result["capture_texts_cleared"] = int(purged)
	if err != nil {
		jobErrors = append(jobErrors, err)
	}

	aiPurged, err := purgeAICalls(ctx, deps.DB)
	result["ai_calls_dropped"] = int(aiPurged)
	if err != nil {
		jobErrors = append(jobErrors, err)
	}

	lends, err := ProcessLendReminders(ctx, deps)
	result["lend_reminders"] = lends
	if err != nil {
		jobErrors = append(jobErrors, err)
	}

	if _, err := deps.DB.ExecContext(ctx, `DELETE FROM ai_spend WHERE day < CURRENT_DATE - 90`); err != nil {
		jobErrors = append(jobErrors, err)
	}
	// Connected apps' activity record (mcp_calls) is kept a year.
	if _, err := deps.DB.ExecContext(ctx, `DELETE FROM mcp_calls WHERE at < NOW() - INTERVAL '1 year'`); err != nil {
		jobErrors = append(jobErrors, err)
	}

	if id, err := backup.Due(ctx, deps.DB, time.Now()); err != nil {
		jobErrors = append(jobErrors, err)
	} else if id > 0 && deps.Storage != nil {
		res, err := backup.Run(ctx, deps.DB, deps.Storage, id, time.Now())
		result["backup_rows"] = int(res.Rows)
		if err != nil {
			log.Error().Err(err).Int64("ms", res.Took.Milliseconds()).Msg("database backup failed")
			jobErrors = append(jobErrors, err)
		} else {
			log.Info().Str("prefix", res.Prefix).Int("tables", res.Tables).Int64("rows", res.Rows).Int("bytes", res.Bytes).Int64("ms", res.Took.Milliseconds()).Msg("database backup")
		}
	}

	return result, errors.Join(jobErrors...)
}
