package finstats

import (
	"context"
	"math"
	"sort"
	"time"

	"sajni/internal/db"
)

// Flow is the month from the salary down: Salary − Recurring = ToSpend,
// ToSpend − Everyday = Left. Salary is income linked to an income Recurring
// item; the rest of the income (interest, cashback, gifts) is OtherIncome and
// never raises Left. Without such an item, Salary is all income.
//
// A month still running counts what the Recurring items say is still to come:
// SalaryToCome is part of Salary and RecurringToCome part of Recurring, so
// ToSpend is right from the 1st. Items whose last payment was for someone
// else (the electricity bill that becomes a lend) are expected to cost ₹0.
// Transfers (an RD, shares) aren't spending, so they never lower Left.
type Flow struct {
	// FromSalary: Salary comes from an income item; false = all income.
	FromSalary      bool    `json:"from_salary"`
	Salary          float64 `json:"salary"`
	SalaryToCome    float64 `json:"salary_to_come"`
	Recurring       float64 `json:"recurring"`
	RecurringToCome float64 `json:"recurring_to_come"`
	ToSpend         float64 `json:"to_spend"`
	Everyday        float64 `json:"everyday"`
	Left            float64 `json:"left"`
	OtherIncome     float64 `json:"other_income"`
}

func (f *Flow) settle() {
	f.Salary, f.SalaryToCome = round(f.Salary), round(f.SalaryToCome)
	f.Recurring, f.RecurringToCome = round(f.Recurring), round(f.RecurringToCome)
	f.Everyday, f.OtherIncome = round(f.Everyday), round(f.OtherIncome)
	f.ToSpend = round(f.Salary - f.Recurring)
	f.Left = round(f.ToSpend - f.Everyday)
}

// expect adds what the month's Recurring items say is still to come.
func (f *Flow) expect(salary, recurring float64) {
	if !f.FromSalary {
		// Income not linked to its item yet may be the salary itself.
		salary = math.Max(0, salary-f.Salary)
	}
	f.Salary += salary
	f.SalaryToCome = salary
	f.Recurring += recurring
	f.RecurringToCome = recurring
	f.settle()
}

// Average is the mean of up to three finished months recorded in full,
// ending with the month shown.
type Average struct {
	Basis       string  `json:"basis"` // "Oct–Dec average"
	Salary      float64 `json:"salary"`
	Recurring   float64 `json:"recurring"`
	ToSpend     float64 `json:"to_spend"`
	Everyday    float64 `json:"everyday"`
	Left        float64 `json:"left"`
	OtherIncome float64 `json:"other_income"`
}

// MadeUp is what the month's everyday spending adds up to: the biggest
// payments, each less its refunds, then everything smaller by category. Top
// and Rest add up to Everyday.
type MadeUp struct {
	Top            []Txn      `json:"top"`
	TopTotal       float64    `json:"top_total"`
	Rest           float64    `json:"rest"`
	RestCount      int        `json:"rest_count"`
	RestCategories []RestPart `json:"rest_categories"`
}

type RestPart struct {
	ID    *int64  `json:"id"`
	Name  string  `json:"name"`
	Color string  `json:"color"`
	Spent float64 `json:"spent"`
	Count int     `json:"count"`
}

const maxTop = 12

// madeUp splits the month's everyday rows. reasons are the unusual ones'
// (standouts), by transaction id.
func madeUp(this []Row, reasons map[int64]string, catKey func(Row) string, toTxn func(Row) Txn) MadeUp {
	out := MadeUp{Top: []Txn{}, RestCategories: []RestPart{}}
	net := map[int64]float64{} // an expense's amount less the refunds linked to it
	for _, r := range this {
		if r.Type == "expense" && r.Recurring == nil {
			net[r.ID] = r.Amount
		}
	}
	for _, r := range this {
		if r.Type == "refund" && r.RefundOf != nil {
			if _, ok := net[*r.RefundOf]; ok {
				net[*r.RefundOf] -= r.Amount
			}
		}
	}
	var big []Row
	for _, r := range this {
		if v, ok := net[r.ID]; ok && v >= 0.005 {
			big = append(big, r)
		}
	}
	sort.SliceStable(big, func(i, j int) bool { return net[big[i].ID] > net[big[j].ID] })
	if len(big) > maxTop {
		big = big[:maxTop]
	}
	inTop := map[int64]bool{}
	for _, r := range big {
		inTop[r.ID] = true
		t := toTxn(r)
		t.Amount = round(net[r.ID])
		t.Refunded = round(r.Amount - net[r.ID])
		t.Reason = reasons[r.ID]
		out.Top = append(out.Top, t)
		out.TopTotal += net[r.ID]
	}
	parts := map[string]*RestPart{}
	for _, r := range this {
		if r.Recurring != nil || inTop[r.ID] || (r.Type == "refund" && r.RefundOf != nil && inTop[*r.RefundOf]) {
			continue
		}
		k := catKey(r)
		p := parts[k]
		if p == nil {
			p = &RestPart{ID: r.CategoryID, Name: r.Category, Color: r.Color}
			parts[k] = p
		}
		p.Spent += r.Spend()
		out.Rest += r.Spend()
		if r.Type != "refund" {
			p.Count++
			out.RestCount++
		}
	}
	for _, p := range parts {
		p.Spent = round(p.Spent)
		if p.Spent != 0 {
			out.RestCategories = append(out.RestCategories, *p)
		}
	}
	sort.Slice(out.RestCategories, func(i, j int) bool {
		a, b := out.RestCategories[i], out.RestCategories[j]
		if a.Spent != b.Spent {
			return a.Spent > b.Spent
		}
		return a.Name < b.Name
	})
	out.TopTotal, out.Rest = round(out.TopTotal), round(out.Rest)
	return out
}

// average is the mean of the newest finished, fully recorded months of the
// trend (up to baseMonths); nil under two.
func average(trend []Month, cur, first time.Time) *Average {
	var ms []time.Time
	var a Average
	for i := len(trend) - 1; i >= 0 && len(ms) < baseMonths; i-- {
		m, err := time.ParseInLocation("2006-01", trend[i].Month, cur.Location())
		if err != nil || !m.Before(cur) || !full(m, first) {
			continue
		}
		ms = append(ms, m)
		a.Salary += trend[i].Salary
		a.Recurring += trend[i].Recurring
		a.Everyday += trend[i].Everyday
		a.OtherIncome += trend[i].OtherIncome
	}
	if len(ms) < 2 {
		return nil
	}
	n := float64(len(ms))
	a.Basis = basis(ms)
	a.ToSpend, a.Left = round((a.Salary-a.Recurring)/n), round((a.Salary-a.Recurring-a.Everyday)/n)
	a.Salary, a.Recurring, a.Everyday, a.OtherIncome = round(a.Salary/n), round(a.Recurring/n), round(a.Everyday/n), round(a.OtherIncome/n)
	return &a
}

// applyExpected brings what is still to come this month into the flow and
// the month's row in the trend.
func (rep *Report) applyExpected(salary, recurring float64) {
	rep.Flow.expect(salary, recurring)
	if n := len(rep.Trend); n > 0 && rep.Trend[n-1].Month == rep.Month {
		t := &rep.Trend[n-1]
		t.Salary, t.ToSpend, t.Left, t.OtherIncome = rep.Flow.Salary, rep.Flow.ToSpend, rep.Flow.Left, rep.Flow.OtherIncome
	}
}

// recurringToCome is what the month's unpaid cycles should still cost the
// user; own is each item's share that is theirs (1 when unknown).
func recurringToCome(items []RecurringCycle, own map[int64]float64) float64 {
	total := 0.0
	for _, c := range items {
		left := 0.0
		switch c.State {
		case "to_come", "not_recorded":
			left = c.Amount
		case "part_paid":
			left = math.Max(0, c.Amount-*c.Paid)
		}
		share, ok := own[c.ID]
		if !ok {
			share = 1
		}
		total += left * share
	}
	return total
}

// loadExpected reads what the Recurring items say is still to come in month:
// unpaid income, and each item's own share of its last payment (0 when it
// was all paid for someone else).
func loadExpected(ctx context.Context, d *db.DB, uid string, month time.Time) (salary float64, own map[int64]float64, err error) {
	from, to := month.Format("2006-01-02"), month.AddDate(0, 1, 0).Format("2006-01-02")
	if err = d.QueryRowContext(ctx, `SELECT COALESCE(SUM(b.amount), 0) FROM fin_billers b
		WHERE b.user_id = $1 AND b.income AND NOT b.archived AND b.next_due_date >= $2::date AND b.next_due_date < $3::date
		  AND NOT EXISTS (SELECT 1 FROM fin_biller_payments q WHERE q.biller_id = b.id AND q.due_date = b.next_due_date)`,
		uid, from, to).Scan(&salary); err != nil {
		return 0, nil, err
	}
	rows, err := d.QueryContext(ctx, `WITH last AS (
			SELECT DISTINCT ON (p.biller_id) p.biller_id, p.id FROM fin_biller_payments p
			JOIN fin_biller_payment_txns x ON x.payment_id = p.id
			WHERE p.user_id = $1 ORDER BY p.biller_id, p.due_date DESC),
		paid AS (
			SELECT DISTINCT l.biller_id, t.id, t.type, t.amount FROM last l
			JOIN fin_biller_payment_txns x ON x.payment_id = l.id
			JOIN fin_transactions t ON t.user_id = $1 AND (t.id = x.txn_id OR t.split_of = x.txn_id)
			WHERE t.type IN ('expense', 'lend'))
		SELECT biller_id, COALESCE(SUM(amount) FILTER (WHERE type = 'expense'), 0) / SUM(amount)
		FROM paid GROUP BY biller_id HAVING SUM(amount) > 0`, uid)
	if err != nil {
		return 0, nil, err
	}
	defer rows.Close()
	own = map[int64]float64{}
	for rows.Next() {
		var id int64
		var share float64
		if err := rows.Scan(&id, &share); err != nil {
			return 0, nil, err
		}
		own[id] = share
	}
	return salary, own, rows.Err()
}
