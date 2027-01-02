package api

import (
	"context"
	"fmt"
	"net/http"
	"strconv"
	"time"

	"sajni/internal/db"
	"sajni/internal/push"
)

// listCardBills: each credit card's bills, worked out from its rows
// (db.ListCardBills). ?account_id= for one card.
func listCardBills(deps Deps) http.HandlerFunc {
	d := deps.DB
	return func(w http.ResponseWriter, r *http.Request) {
		uid := userID(r.Context())
		var acct int64
		if v := queryParam(r, "account_id"); v != "" {
			n, err := strconv.ParseInt(v, 10, 64)
			if err != nil {
				errJSON(w, 400, "invalid account_id")
				return
			}
			acct = n
		}
		loc := userLocation(d, uid)
		out, err := db.ListCardBills(r.Context(), d, uid, acct, cardBillNow(), loc)
		if err != nil {
			internalError(w, r, "list card bills", err)
			return
		}
		writeJSON(w, 200, out)
	}
}

// cardBillNow is the clock card bills and their reminders read (tests set it).
var cardBillNow = time.Now

// cardBillAlertDays: a card bill's heads-up comes this many days before it's due.
const cardBillAlertDays = 3

// processCardBills reminds about each card's latest bill like a recurring
// item: a heads-up from 9 am, cardBillAlertDays before it's due, and one
// nudge at 8 pm on the due day (or later) while it's unpaid. Each once per
// bill (fin_card_bill_alerts).
func processCardBills(ctx context.Context, deps Deps) (int, error) {
	d := deps.DB
	rows, err := d.QueryContext(ctx, `SELECT DISTINCT a.user_id, COALESCE(u.timezone,'') FROM fin_accounts a JOIN users u ON u.id = a.user_id
		WHERE a.type = 'credit_card' AND a.archived = FALSE AND a.statement_day IS NOT NULL AND u.deleted_at IS NULL`)
	if err != nil {
		return 0, err
	}
	type user struct{ id, tz string }
	var users []user
	for rows.Next() {
		var u user
		if err := rows.Scan(&u.id, &u.tz); err != nil {
			rows.Close()
			return 0, err
		}
		users = append(users, u)
	}
	rows.Close()
	sent := 0
	for _, u := range users {
		loc := timezoneLocation(u.tz)
		now := cardBillNow().In(loc)
		cards, err := db.ListCardBills(ctx, d, u.id, 0, now, loc)
		if err != nil {
			return sent, err
		}
		today := now.Format("2006-01-02")
		for _, c := range cards {
			if len(c.Bills) == 0 || now.Hour() < 9 {
				continue
			}
			b := c.Bills[0]
			if b.State != "due" && b.State != "late" {
				continue
			}
			due, _ := time.ParseInLocation("2006-01-02", b.DueDate, loc)
			gap := int(due.Sub(time.Date(now.Year(), now.Month(), now.Day(), 0, 0, 0, 0, loc)).Hours() / 24)
			kind, title := "", ""
			switch {
			case today >= b.DueDate && (today > b.DueDate || now.Hour() >= 20):
				kind, title = "missed", c.Account+" bill is due today"
				if today > b.DueDate {
					title = c.Account + " bill is overdue"
				}
			case gap >= 0 && gap <= cardBillAlertDays:
				kind, title = "upcoming", c.Account+" bill due "+map[bool]string{true: "tomorrow", false: fmt.Sprintf("in %d days", gap)}[gap == 1]
				if gap == 0 {
					title = c.Account + " bill due today"
				}
			default:
				continue
			}
			res, err := d.ExecContext(ctx, `INSERT INTO fin_card_bill_alerts (user_id, account_id, kind, due_date) VALUES ($1,$2,$3,$4) ON CONFLICT DO NOTHING`,
				u.id, c.AccountID, kind, b.DueDate)
			if err != nil {
				return sent, err
			}
			if n, _ := res.RowsAffected(); n != 1 {
				continue
			}
			body := fmt.Sprintf("₹%s due %s", formatINR(b.Left), due.Format("2 Jan"))
			if b.Paid > 0 {
				body = fmt.Sprintf("₹%s left of ₹%s, due %s", formatINR(b.Left), formatINR(b.Amount), due.Format("2 Jan"))
			}
			notifyPush(ctx, deps, u.id, push.Notification{Type: push.TypeBillDue, Title: title, Body: body, Route: "/finance/billers"})
			sent++
		}
	}
	return sent, nil
}
