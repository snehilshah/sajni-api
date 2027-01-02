package finstats

import (
	"context"
	"sort"
	"time"

	"sajni/internal/db"
)

// RecurringCycle is one cycle of a Recurring item (not income) due in the
// month: paid (with the payment), to come, or not recorded once its due date
// has passed. Last is the cycle before's payment, so a changed amount shows
// ("was ₹3,930").
type RecurringCycle struct {
	ID     int64    `json:"id"`
	Name   string   `json:"name"`
	Kind   string   `json:"kind"`   // subscription (fixed) | bill (varies)
	Amount float64  `json:"amount"` // the item's amount or estimate
	Color  string   `json:"color"`  // its category's colour
	Due    string   `json:"due"`    // YYYY-MM-DD
	State  string   `json:"state"`  // paid | part_paid (paid in parts, not marked done; Paid = so far) | to_come | not_recorded
	PaidOn *string  `json:"paid_on"`
	Paid   *float64 `json:"paid"`
	Last   *float64 `json:"last"`
}

// Build is the whole month report: Compute plus the month's recurring cycles
// and, while the month runs, what they say is still to come.
func Build(ctx context.Context, d *db.DB, uid string, month, now time.Time) (Report, error) {
	rows, first, err := Load(ctx, d, uid, month)
	if err != nil {
		return Report{}, err
	}
	rep := Compute(rows, month, now, first)
	if rep.RecurringItems, err = LoadRecurring(ctx, d, uid, month, now); err != nil || !rep.Current {
		return rep, err
	}
	salary, own, err := loadExpected(ctx, d, uid, month)
	if err != nil {
		return rep, err
	}
	rep.applyExpected(salary, recurringToCome(rep.RecurringItems, own))
	return rep, nil
}

// LoadRecurring lists the cycles due in month: every recorded payment whose
// cycle falls in it (Claude paid on 31 Oct for 1 Nov counts in November),
// and an item's next due date in it that isn't paid yet. Oldest due first.
func LoadRecurring(ctx context.Context, d *db.DB, uid string, month, now time.Time) ([]RecurringCycle, error) {
	from, to := month.Format("2006-01-02"), month.AddDate(0, 1, 0).Format("2006-01-02")
	rows, err := d.QueryContext(ctx, `
		SELECT b.id, b.name, b.kind, b.amount, COALESCE(c.color, b.color), p.due_date::text, p.paid_date::text, p.amount,
			(SELECT q.amount FROM fin_biller_payments q WHERE q.biller_id = b.id AND q.due_date < p.due_date ORDER BY q.due_date DESC LIMIT 1), p.done
		FROM fin_billers b
		JOIN fin_biller_payments p ON p.biller_id = b.id
		LEFT JOIN fin_categories c ON c.id = b.category_id
		WHERE b.user_id = $1 AND NOT b.income AND p.due_date >= $2::date AND p.due_date < $3::date
		UNION ALL
		SELECT b.id, b.name, b.kind, b.amount, COALESCE(c.color, b.color), b.next_due_date::text, NULL, NULL,
			(SELECT q.amount FROM fin_biller_payments q WHERE q.biller_id = b.id AND q.due_date < b.next_due_date ORDER BY q.due_date DESC LIMIT 1), TRUE
		FROM fin_billers b
		LEFT JOIN fin_categories c ON c.id = b.category_id
		WHERE b.user_id = $1 AND NOT b.income AND NOT b.archived AND b.next_due_date >= $2::date AND b.next_due_date < $3::date
		  AND NOT EXISTS (SELECT 1 FROM fin_biller_payments q WHERE q.biller_id = b.id AND q.due_date = b.next_due_date)`,
		uid, from, to)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	today := now.Format("2006-01-02")
	out := []RecurringCycle{}
	for rows.Next() {
		var c RecurringCycle
		var done bool
		if err := rows.Scan(&c.ID, &c.Name, &c.Kind, &c.Amount, &c.Color, &c.Due, &c.PaidOn, &c.Paid, &c.Last, &done); err != nil {
			return nil, err
		}
		switch {
		case c.Paid != nil && !done:
			c.State = "part_paid"
		case c.Paid != nil:
			c.State = "paid"
		case c.Due < today:
			c.State = "not_recorded"
		default:
			c.State = "to_come"
		}
		out = append(out, c)
	}
	sort.SliceStable(out, func(i, j int) bool {
		if out[i].Due != out[j].Due {
			return out[i].Due < out[j].Due
		}
		return out[i].Name < out[j].Name
	})
	return out, rows.Err()
}
