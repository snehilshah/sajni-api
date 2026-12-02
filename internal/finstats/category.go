package finstats

import (
	"context"
	"math"
	"sort"
	"strings"
	"time"

	"sajni/internal/db"
)

// CategoryReport opens one category of a month (Finance → Analytics, a
// category's panel; AI finance_category): what it cost, against usual, its
// last six months, the places that moved it and every payment, from the same
// rows as the month report, so its figures add up to the category's row.
type CategoryReport struct {
	Month      string   `json:"month"`
	Day        int      `json:"day"`
	Current    bool     `json:"current"`
	Early      bool     `json:"early"`
	ID         int64    `json:"id"`
	Name       string   `json:"name"`
	Color      string   `json:"color"`
	Spent      float64  `json:"spent"`
	Count      int      `json:"count"`
	Typical    *float64 `json:"typical"` // median payment this month; nil under 3
	Usual      *float64 `json:"usual"`   // Plain, to the same day, as the month report
	UsualBasis string   `json:"usual_basis"`
	Change     *float64 `json:"change"`
	// Months: the category's spending in the six months ending this one,
	// from the first month recorded.
	Months []CategoryMonth `json:"months"`
	// Places: titles in it this month or in the usual months, biggest change
	// first (biggest spend first without usual). Change is Plain to the same
	// day minus usual, like the category's.
	Places []CategoryPlace `json:"places"`
	// Payments: this month's, newest first; a refund's amount is negative.
	Payments []Txn `json:"payments"`
	// ForOthers: what was paid for others in this category this month (lends
	// and split shares): not in Spent.
	ForOthers      float64 `json:"for_others"`
	ForOthersCount int     `json:"for_others_count"`
}

type CategoryMonth struct {
	Month string  `json:"month"`
	Spent float64 `json:"spent"`
}

type CategoryPlace struct {
	Name   string   `json:"name"`
	Count  int      `json:"count"`
	Spent  float64  `json:"spent"`
	Usual  *float64 `json:"usual"`
	Change *float64 `json:"change"`
}

const categoryMonths = 6

// BuildCategory loads and computes one category's report; sql.ErrNoRows when
// the user has no such spending category.
func BuildCategory(ctx context.Context, d *db.DB, uid string, catID int64, month, now time.Time) (CategoryReport, error) {
	var name, color string
	if err := d.QueryRowContext(ctx, `SELECT name, color FROM fin_categories WHERE id = $1 AND user_id = $2 AND kind = 'expense'`,
		catID, uid).Scan(&name, &color); err != nil {
		return CategoryReport{}, err
	}
	rows, first, err := Load(ctx, d, uid, month)
	if err != nil {
		return CategoryReport{}, err
	}
	rep := ComputeCategory(rows, month, now, first, catID)
	rep.Name, rep.Color = name, color
	loc := month.Location()
	err = d.QueryRowContext(ctx, `SELECT COALESCE(SUM(amount), 0), COUNT(*) FROM fin_transactions
		WHERE user_id = $1 AND type = 'lend' AND category_id = $2
		  AND (txn_at AT TIME ZONE $5)::date >= $3::date AND (txn_at AT TIME ZONE $5)::date < $4::date`,
		uid, catID, month.Format("2006-01-02"), month.AddDate(0, 1, 0).Format("2006-01-02"), loc.String()).Scan(&rep.ForOthers, &rep.ForOthersCount)
	rep.ForOthers = round(rep.ForOthers)
	return rep, err
}

// ComputeCategory works out one category's report from Load's rows.
func ComputeCategory(rows []Row, month, now, first time.Time, catID int64) CategoryReport {
	m := Compute(rows, month, now, first)
	rep := CategoryReport{Month: m.Month, Day: m.Day, Current: m.Current, Early: m.Early, ID: catID, UsualBasis: m.UsualBasis,
		Months: []CategoryMonth{}, Places: []CategoryPlace{}, Payments: []Txn{}}
	for _, c := range m.Categories {
		if c.ID != nil && *c.ID == catID {
			rep.Name, rep.Color, rep.Spent, rep.Count, rep.Usual, rep.Change = c.Name, c.Color, c.Spent, c.Count, c.Usual, c.Change
		}
	}
	base := usualMonths(month, first, monthsWithData(rows))
	inBase := map[string]bool{}
	for _, b := range base {
		inBase[monthKey(b)] = true
	}
	whole := m.Day == m.DaysInMonth
	thisKey := m.Month

	byMonth := map[string]float64{}
	type agg struct {
		p               CategoryPlace
		plain, usual    float64
		seenNow, recNow bool
	}
	places := map[string]*agg{}
	var order []string
	place := func(title string) *agg {
		k := MerchantKey(title)
		a := places[k]
		if a == nil {
			a = &agg{}
			places[k] = a
			order = append(order, k)
		}
		if a.p.Name == "" || a.seenNow {
			a.p.Name = title
		}
		return a
	}
	var sizes []float64
	for _, r := range rows {
		if r.Type == "income" || r.CategoryID == nil || *r.CategoryID != catID {
			continue
		}
		k := monthKey(r.Day)
		s := r.Spend()
		byMonth[k] += s
		switch {
		case k == thisKey:
			a := place(r.Title)
			a.seenNow = true
			a.p.Name = r.Title // this month's spelling wins
			a.p.Spent += s
			if r.Type != "refund" {
				a.p.Count++
			}
			if r.Plain && r.Day.Day() <= m.Day {
				a.plain += s
			}
			if r.Type == "expense" {
				sizes = append(sizes, r.Amount)
			}
			t := Txn{ID: r.ID, Title: r.Title, Amount: round(s), Date: r.Day.Format("2006-01-02"), Category: r.Category, Color: r.Color, Recurring: r.Recurring != nil}
			if !r.Plain {
				t.Slate = r.Slate
			}
			rep.Payments = append(rep.Payments, t)
		case inBase[k] && r.Plain && (whole || r.Day.Day() <= m.Day):
			place(r.Title).usual += s / float64(len(base))
		}
	}
	for _, k := range order {
		a := places[k]
		p := a.p
		p.Name = strings.TrimSpace(p.Name)
		p.Spent = round(p.Spent)
		if len(base) > 0 {
			p.Usual = ptr(a.usual)
			p.Change = ptr(a.plain - a.usual)
			if math.Abs(*p.Change) < 0.005 && p.Spent == 0 {
				continue
			}
		} else if p.Spent == 0 {
			continue
		}
		rep.Places = append(rep.Places, p)
	}
	sort.SliceStable(rep.Places, func(i, j int) bool {
		a, b := rep.Places[i], rep.Places[j]
		if a.Change != nil && b.Change != nil && math.Abs(*a.Change) != math.Abs(*b.Change) {
			return math.Abs(*a.Change) > math.Abs(*b.Change)
		}
		return a.Spent > b.Spent
	})
	// Newest first.
	for i, j := 0, len(rep.Payments)-1; i < j; i, j = i+1, j-1 {
		rep.Payments[i], rep.Payments[j] = rep.Payments[j], rep.Payments[i]
	}
	if len(sizes) >= 3 {
		rep.Typical = ptr(median(sizes))
	}
	for i := categoryMonths - 1; i >= 0; i-- {
		mm := month.AddDate(0, -i, 0)
		if !started(mm, first) {
			continue
		}
		rep.Months = append(rep.Months, CategoryMonth{Month: monthKey(mm), Spent: round(byMonth[monthKey(mm)])})
	}
	return rep
}
