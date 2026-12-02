// Package finstats answers "where did this month's money go, and why is it
// so high?" for Finance → Analytics and the AI's finance_month and
// finance_category tools, so all of them read the same figures.
//
// Each month splits in two: recurring (payments linked to a Recurring item:
// Home Contrib, a subscription, a bill) and everyday (everything else). The
// day chart, "out of the ordinary" and places look at everyday, so a
// ₹22,000 rent day doesn't flatten the rest of the month.
//
// Spending is the app's one definition (db.SpendTypes / db.Spend): expenses
// and forgives add, refunds take away; a split bill counts only the user's
// part and lends are never spending. Totals count every slate, but
// comparisons with "usual" (the average of up to three earlier months, to
// the same day) and the unusual-expense check use Plain only, so a trip
// month doesn't make normal months look cheap.
package finstats

import (
	"context"
	"fmt"
	"math"
	"sort"
	"strings"
	"time"

	"sajni/internal/db"
)

// Row is one income or spending transaction in the user's timezone.
type Row struct {
	ID         int64
	Type       string // expense | writeoff | refund | income
	Amount     float64
	Title      string
	Day        time.Time // local midnight
	CategoryID *int64
	Category   string
	Color      string
	Plain      bool
	Slate      string
	// Recurring is the Recurring item (not income) this payment is linked
	// to; nil = everyday. Kind is subscription (fixed) or bill (varies);
	// Amount is the item's amount or estimate.
	Recurring       *int64
	RecurringName   string
	RecurringKind   string
	RecurringAmount float64
	// Paid in parts: the bill (fin_biller_payments id) this row is a part
	// of, and that bill's whole amount; such items compare bills, not rows.
	RecurringBill      int64
	RecurringInParts   bool
	RecurringBillTotal float64
}

// Spend is the row's signed spending (0 for income).
func (r Row) Spend() float64 {
	switch r.Type {
	case "expense", "writeoff":
		return r.Amount
	case "refund":
		return -r.Amount
	}
	return 0
}

type Point struct {
	Day   int      `json:"day"`
	This  *float64 `json:"this"` // nil after today
	Last  float64  `json:"last"`
	Usual *float64 `json:"usual"` // nil without earlier months
	// The same running totals without recurring payments.
	ThisEveryday *float64 `json:"this_everyday"`
	LastEveryday float64  `json:"last_everyday"`
}

// Day is one day of the month with its payments, biggest first (refunds
// negative), for the day chart and the calendar. Days after today are empty.
type Day struct {
	Day      int       `json:"day"`
	Spent    float64   `json:"spent"`
	Everyday float64   `json:"everyday"`
	Items    []DayItem `json:"items"`
}

type DayItem struct {
	ID         int64   `json:"id"`
	Title      string  `json:"title"`
	Amount     float64 `json:"amount"` // spending: refunds are negative
	CategoryID *int64  `json:"category_id"`
	Category   string  `json:"category"`
	Color      string  `json:"color"`
	Recurring  bool    `json:"recurring,omitempty"`
	Slate      string  `json:"slate,omitempty"`
}

// Place is everyday spending at one title this month, for "small but often".
type Place struct {
	Name     string  `json:"name"`
	Count    int     `json:"count"`
	Spent    float64 `json:"spent"`
	Avg      float64 `json:"avg"`
	Category string  `json:"category"`
	Color    string  `json:"color"`
}

type DaySpend struct {
	Day   int     `json:"day"`
	Spent float64 `json:"spent"`
}

type Category struct {
	ID    *int64   `json:"id"`
	Name  string   `json:"name"`
	Color string   `json:"color"`
	Spent float64  `json:"spent"`
	Count int      `json:"count"`
	Share float64  `json:"share"` // % of the month's spending
	Usual *float64 `json:"usual"` // Plain, to the same day
	// Change is Plain spending to date minus Usual: what drives "why it's high".
	Change *float64 `json:"change"`
}

type Merchant struct {
	Name  string  `json:"name"`
	Spent float64 `json:"spent"`
	Count int     `json:"count"`
	Avg   float64 `json:"avg"`
}

type Txn struct {
	ID       int64   `json:"id"`
	Title    string  `json:"title"`
	Amount   float64 `json:"amount"`
	Date     string  `json:"date"`
	Category string  `json:"category"`
	Color    string  `json:"color"`
	Slate    string  `json:"slate,omitempty"` // only when not Plain
	Reason   string  `json:"reason,omitempty"`
	// Recurring: the payment is linked to a Recurring item.
	Recurring bool `json:"recurring,omitempty"`
}

type Month struct {
	Month  string   `json:"month"` // YYYY-MM
	Income float64  `json:"income"`
	Spent  float64  `json:"spent"`
	Saved  float64  `json:"saved"`
	Rate   *float64 `json:"rate"` // saved / income, %; nil without income
	// Spent split: payments linked to a Recurring item, and the rest.
	Recurring float64 `json:"recurring"`
	Everyday  float64 `json:"everyday"`
}

type Report struct {
	Month       string  `json:"month"`
	DaysInMonth int     `json:"days_in_month"`
	Day         int     `json:"day"` // days counted: today, or the whole month once it's over
	Current     bool    `json:"current"`
	Spent       float64 `json:"spent"`
	SlateSpent  float64 `json:"slate_spent"` // part of Spent outside Plain
	Income      float64 `json:"income"`
	Saved       float64 `json:"saved"`
	// Rate is Saved / Income in %; nil without income.
	Rate     *float64 `json:"rate"`
	DailyAvg float64  `json:"daily_avg"`
	// BaseMonths is how many earlier months "usual" averages (0–3): only
	// months the user recorded in full, so a first part-month or a gap with
	// nothing recorded never counts as a month of ₹0.
	BaseMonths int `json:"base_months"`
	// UsualBasis says what "usual" is made of, for the label: "October",
	// "Sep–Oct average", "Aug–Oct average"; "" without earlier months.
	UsualBasis string `json:"usual_basis"`
	// Comparable is Plain spending to Day; Usual the same for earlier months.
	// A finished month (Day = DaysInMonth) compares whole months: earlier
	// months' days past this month's length still count.
	Comparable float64  `json:"comparable"`
	Usual      *float64 `json:"usual"`
	VsUsual    *float64 `json:"vs_usual"`
	LastMonth  float64  `json:"last_month"` // Plain, to the same day
	Projected  *float64 `json:"projected"`  // month end, current month only

	Cumulative []Point    `json:"cumulative"`
	Daily      []DaySpend `json:"daily"`
	Categories []Category `json:"categories"`
	Merchants  []Merchant `json:"merchants"`
	Largest    []Txn      `json:"largest"`
	Unusual    []Txn      `json:"unusual"`
	Trend      []Month    `json:"trend"`

	// Recurring and Everyday split Spent (every slate).
	Recurring float64 `json:"recurring"`
	Everyday  float64 `json:"everyday"`
	// Early: this month is before CompareFrom, when salary and the card
	// bills have come in; until then comparisons mislead and clients show
	// "too early to compare".
	Early       bool `json:"early"`
	CompareFrom int  `json:"compare_from"`
	// Everyday, Plain, to the same day: this month, usual (the same months
	// as Usual) and last month.
	EverydayComparable float64  `json:"everyday_comparable"`
	EverydayUsual      *float64 `json:"everyday_usual"`
	EverydayVsUsual    *float64 `json:"everyday_vs_usual"`
	EverydayLastMonth  float64  `json:"everyday_last_month"`
	Days               []Day    `json:"days"`
	// BigLine is "big for you": everyday payments this size or bigger made up
	// half the everyday spending of the 90 days before this month. Nil
	// without enough history.
	BigLine *float64 `json:"big_line"`
	// Standouts: everyday payments at or above BigLine, and recurring ones
	// well above their usual amount, biggest first, each with a reason.
	Standouts []Txn   `json:"standouts"`
	Places    []Place `json:"places"`
	// RecurringItems: this month's cycles of the Recurring items (Build fills
	// it; Compute alone leaves it empty).
	RecurringItems []RecurringCycle `json:"recurring_items"`
}

const (
	baseMonths   = 3
	trendMonths  = 12
	historyMonth = 6 // per-category history for the unusual check
	// CompareFrom: comparisons start on this day of a month, once salary and
	// the card bills are in (the owner's salary lands on the 5th).
	CompareFrom = 5
	// bigWindow is the history "big for you" is worked out from; with fewer
	// than bigMinRows payments in it, this month's own payments join in.
	bigWindow  = 90
	bigMinRows = 20
	maxStand   = 8
	maxPlaces  = 40
	// A recurring payment stands out at this much over its usual amount:
	// fixed items (subscription) and bills that vary.
	fixedOver = 1.25
	billOver  = 1.5
)

// ParseMonth reads "YYYY-MM" ("" = the month of now) in loc. A future month
// is an error.
func ParseMonth(s string, now time.Time) (time.Time, error) {
	cur := time.Date(now.Year(), now.Month(), 1, 0, 0, 0, 0, now.Location())
	if s == "" {
		return cur, nil
	}
	m, err := time.ParseInLocation("2006-01", s, now.Location())
	if err != nil {
		return time.Time{}, fmt.Errorf("month must be YYYY-MM")
	}
	if m.After(cur) {
		return time.Time{}, fmt.Errorf("that month hasn't happened yet")
	}
	return m, nil
}

// Load reads the rows Compute needs: the month and the trend window before it.
func Load(ctx context.Context, d *db.DB, uid string, month time.Time) ([]Row, time.Time, error) {
	loc := month.Location()
	from := month.AddDate(0, -(trendMonths - 1), 0)
	to := month.AddDate(0, 1, 0)
	// The database gives every spend and income row a category (Unknown
	// when nothing better fits); a blank one still reads as Unknown.
	rows, err := d.QueryContext(ctx, `SELECT t.id, t.type, t.amount, t.description,
			(t.txn_at AT TIME ZONE $4)::date::text, COALESCE(t.category_id, o.id), COALESCE(c.name, o.name, 'Unknown'),
			COALESCE(c.color, o.color, '#9CA3AF'), COALESCE(s.is_plain, TRUE), COALESCE(s.name, ''),
			rb.id, COALESCE(rb.name, ''), COALESCE(rb.kind, ''), COALESCE(rb.amount, 0),
			COALESCE(rb.bill, 0), COALESCE(rb.in_parts, FALSE), COALESCE(rb.total, 0)
		FROM fin_transactions t
		LEFT JOIN fin_categories c ON c.id = t.category_id
		LEFT JOIN LATERAL (SELECT id, name, color FROM fin_categories
			WHERE user_id = t.user_id AND fallback AND kind = CASE WHEN t.type = 'income' THEN 'income' ELSE 'expense' END) o ON t.category_id IS NULL
		LEFT JOIN fin_slates s ON s.id = t.slate_id
		LEFT JOIN LATERAL (SELECT b.id, b.name, b.kind, b.amount, p.id AS bill, b.in_parts, p.amount AS total FROM fin_biller_payment_txns x
			JOIN fin_biller_payments p ON p.id = x.payment_id
			JOIN fin_billers b ON b.id = p.biller_id
			WHERE x.txn_id = t.id AND NOT b.income ORDER BY p.due_date LIMIT 1) rb ON t.type <> 'income'
		WHERE t.user_id = $1 AND t.type IN ('income','expense','writeoff','refund')
		  AND (t.txn_at AT TIME ZONE $4)::date >= $2::date AND (t.txn_at AT TIME ZONE $4)::date < $3::date
		ORDER BY t.txn_at, t.id`, uid, from.Format("2006-01-02"), to.Format("2006-01-02"), loc.String())
	if err != nil {
		return nil, time.Time{}, err
	}
	defer rows.Close()
	var out []Row
	for rows.Next() {
		var r Row
		var day string
		if err := rows.Scan(&r.ID, &r.Type, &r.Amount, &r.Title, &day, &r.CategoryID, &r.Category, &r.Color, &r.Plain, &r.Slate,
			&r.Recurring, &r.RecurringName, &r.RecurringKind, &r.RecurringAmount,
			&r.RecurringBill, &r.RecurringInParts, &r.RecurringBillTotal); err != nil {
			return nil, time.Time{}, err
		}
		r.Day, _ = time.ParseInLocation("2006-01-02", day, loc)
		out = append(out, r)
	}
	if err := rows.Err(); err != nil {
		return nil, time.Time{}, err
	}
	// The first day the user recorded a spend or income bounds "usual":
	// months before they started aren't months of ₹0. Other kinds don't
	// count: a debt from before Sajni is dated before the user started.
	var first time.Time
	var firstDay *string
	if err := d.QueryRowContext(ctx, `SELECT MIN((txn_at AT TIME ZONE $2)::date)::text FROM fin_transactions
		WHERE user_id = $1 AND type IN ('income','expense','writeoff','refund')`, uid, loc.String()).Scan(&firstDay); err != nil {
		return nil, time.Time{}, err
	}
	if firstDay != nil {
		first, _ = time.ParseInLocation("2006-01-02", *firstDay, loc)
	}
	return out, first, nil
}

func monthKey(t time.Time) string { return t.Format("2006-01") }

// monthsWithData: months with anything recorded. An empty month is a gap,
// not ₹0.
func monthsWithData(rows []Row) map[string]bool {
	has := map[string]bool{}
	for _, r := range rows {
		has[monthKey(r.Day)] = true
	}
	return has
}

// usualMonths: the earlier months "usual" averages, newest first: of the
// three before month, those recorded in full and not empty.
func usualMonths(month, first time.Time, hasData map[string]bool) []time.Time {
	var base []time.Time
	for i := 1; i <= baseMonths; i++ {
		m := month.AddDate(0, -i, 0)
		if !full(m, first) {
			break
		}
		if hasData[monthKey(m)] {
			base = append(base, m)
		}
	}
	return base
}

func round(v float64) float64 { return math.Round(v*100) / 100 }

func ptr(v float64) *float64 { r := round(v); return &r }

func daysIn(m time.Time) int { return m.AddDate(0, 1, -1).Day() }

// started: the user had begun recording by the end of month m.
func started(m, first time.Time) bool { return first.IsZero() || m.AddDate(0, 1, 0).After(first) }

// full: the user was recording for all of month m.
func full(m, first time.Time) bool { return first.IsZero() || !first.After(m) }

// basis names the months "usual" averages (newest first): "October",
// "Sep–Oct average", "Aug, Oct average" when a month in between is empty.
func basis(base []time.Time) string {
	switch len(base) {
	case 0:
		return ""
	case 1:
		return base[0].Format("January")
	}
	newest, oldest := base[0], base[len(base)-1]
	if newest.AddDate(0, -(len(base) - 1), 0).Equal(oldest) {
		return oldest.Format("Jan") + "–" + newest.Format("Jan") + " average"
	}
	var names []string
	for i := len(base) - 1; i >= 0; i-- {
		names = append(names, base[i].Format("Jan"))
	}
	return strings.Join(names, ", ") + " average"
}

// MerchantKey groups a transaction title: case and spacing don't matter.
func MerchantKey(title string) string {
	return strings.Join(strings.Fields(strings.ToLower(title)), " ")
}

// Compute builds the report for month (local first day) from rows. now is
// the user's clock; first is the day they began recording (zero = unknown).
func Compute(rows []Row, month, now, first time.Time) Report {
	loc := month.Location()
	cur := time.Date(now.Year(), now.Month(), 1, 0, 0, 0, 0, loc)
	rep := Report{Month: monthKey(month), DaysInMonth: daysIn(month), Current: month.Equal(cur), CompareFrom: CompareFrom}
	rep.Day = rep.DaysInMonth
	if rep.Current {
		rep.Day = now.Day()
	}
	rep.Early = rep.Current && rep.Day < CompareFrom
	D := rep.Day
	// whole: the month is over (or on its last day), so earlier months count
	// in full, not cut at this month's length.
	whole := D == rep.DaysInMonth

	hasData := monthsWithData(rows)
	base := usualMonths(month, first, hasData)
	rep.BaseMonths = len(base)
	rep.UsualBasis = basis(base)
	inBase := map[string]bool{}
	for _, m := range base {
		inBase[monthKey(m)] = true
	}
	lastKey := monthKey(month.AddDate(0, -1, 0))
	thisKey := rep.Month

	// Plain spending by month and day, for cumulative lines and "usual";
	// everyByDay the same without recurring payments.
	plainByDay := map[string][]float64{} // month → [day]spend
	everyByDay := map[string][]float64{}
	dayArr := func(k string, m time.Time) {
		if _, ok := plainByDay[k]; ok {
			return
		}
		plainByDay[k] = make([]float64, daysIn(m)+1)
		everyByDay[k] = make([]float64, daysIn(m)+1)
	}
	dayArr(thisKey, month)
	dayArr(lastKey, month.AddDate(0, -1, 0))
	for _, m := range base {
		dayArr(monthKey(m), m)
	}

	type catAgg struct {
		c        Category
		plainToD float64
		baseToD  float64
	}
	cats := map[string]*catAgg{}
	catKey := func(r Row) string {
		if r.CategoryID == nil {
			return "none"
		}
		return fmt.Sprint(*r.CategoryID)
	}
	trend := map[string]*Month{}
	merchants := map[string]*Merchant{}
	daily := make([]float64, rep.DaysInMonth+1)
	days := make([]Day, rep.DaysInMonth+1)
	var thisRows []Row
	// Everyday Plain expenses before this month, for "big for you".
	bigFrom := month.AddDate(0, 0, -bigWindow)
	var bigHist []float64
	// Recurring payments before each row, per item, for "more than usual".
	recPrev := map[int64][]recPay{}
	// Per category, Plain expense sizes in the months before this one, and
	// the titles seen before (first-time spends).
	histStart := month.AddDate(0, -historyMonth, 0)
	sizes := map[string][]float64{}
	seenBefore := map[string]bool{}

	for _, r := range rows {
		k := monthKey(r.Day)
		mStart := time.Date(r.Day.Year(), r.Day.Month(), 1, 0, 0, 0, 0, loc)
		tm := trend[k]
		if tm == nil {
			tm = &Month{Month: k}
			trend[k] = tm
		}
		rec := r.Recurring != nil
		if r.Type == "income" {
			tm.Income += r.Amount
		} else {
			tm.Spent += r.Spend()
			if rec {
				tm.Recurring += r.Spend()
			} else {
				tm.Everyday += r.Spend()
			}
		}
		if r.Type == "income" {
			if k == thisKey {
				rep.Income += r.Amount
			}
			continue
		}
		s := r.Spend()
		if r.Plain {
			if a, ok := plainByDay[k]; ok && r.Day.Day() < len(a) {
				a[r.Day.Day()] += s
				if !rec {
					everyByDay[k][r.Day.Day()] += s
				}
			}
		}
		ck := catKey(r)
		if k == thisKey {
			thisRows = append(thisRows, r)
			rep.Spent += s
			if !r.Plain {
				rep.SlateSpent += s
			}
			daily[r.Day.Day()] += s
			if rec {
				rep.Recurring += s
			} else {
				rep.Everyday += s
			}
			dd := &days[r.Day.Day()]
			dd.Spent += s
			if !rec {
				dd.Everyday += s
			}
			it := DayItem{ID: r.ID, Title: r.Title, Amount: round(s), CategoryID: r.CategoryID, Category: r.Category, Color: r.Color, Recurring: rec}
			if !r.Plain {
				it.Slate = r.Slate
			}
			dd.Items = append(dd.Items, it)
			ca := cats[ck]
			if ca == nil {
				ca = &catAgg{c: Category{ID: r.CategoryID, Name: r.Category, Color: r.Color}}
				cats[ck] = ca
			}
			ca.c.Spent += s
			if r.Type != "refund" {
				ca.c.Count++
			}
			if r.Plain && r.Day.Day() <= D {
				ca.plainToD += s
			}
			if r.Type == "expense" {
				mk := MerchantKey(r.Title)
				m := merchants[mk]
				if m == nil {
					m = &Merchant{}
					merchants[mk] = m
				}
				m.Name = strings.TrimSpace(r.Title) // latest spelling wins
				m.Spent += r.Amount
				m.Count++
			}
			continue
		}
		if mStart.Before(month) {
			if inBase[k] && r.Plain && (whole || r.Day.Day() <= D) {
				ca := cats[ck]
				if ca == nil {
					ca = &catAgg{c: Category{ID: r.CategoryID, Name: r.Category, Color: r.Color}}
					cats[ck] = ca
				}
				ca.baseToD += s
			}
			if r.Type == "expense" {
				seenBefore[MerchantKey(r.Title)] = true
				if r.Plain && !rec && !r.Day.Before(histStart) {
					sizes[ck] = append(sizes[ck], r.Amount)
				}
				if r.Plain && !rec && !r.Day.Before(bigFrom) {
					bigHist = append(bigHist, r.Amount)
				}
				if rec && r.Type == "expense" {
					recPrev[*r.Recurring] = addRecPay(recPrev[*r.Recurring], r)
				}
			}
		}
	}

	rep.Spent = round(rep.Spent)
	rep.SlateSpent = round(rep.SlateSpent)
	rep.Income = round(rep.Income)
	rep.Saved = round(rep.Income - rep.Spent)
	if rep.Income > 0 {
		rep.Rate = ptr(rep.Saved / rep.Income * 100)
	}
	if D > 0 {
		rep.DailyAvg = round(rep.Spent / float64(D))
	}

	// Cumulative Plain lines: this month to today, last month, usual. A
	// longer earlier month's last days land on this month's last day, so the
	// lines end at whole-month totals (October's 31st isn't lost in November).
	cum := func(a []float64, upto int) []float64 {
		out := make([]float64, rep.DaysInMonth+1)
		run := 0.0
		for d := 1; d <= rep.DaysInMonth; d++ {
			if d < len(a) && d <= upto {
				run += a[d]
			}
			if d == rep.DaysInMonth && upto >= d {
				for _, v := range a[min(d+1, len(a)):] {
					run += v
				}
			}
			out[d] = run
		}
		return out
	}
	thisCum := cum(plainByDay[thisKey], D)
	lastCum := cum(plainByDay[lastKey], rep.DaysInMonth)
	thisEvCum := cum(everyByDay[thisKey], D)
	lastEvCum := cum(everyByDay[lastKey], rep.DaysInMonth)
	usualCum := make([]float64, rep.DaysInMonth+1)
	usualEvCum := make([]float64, rep.DaysInMonth+1)
	usualFull := 0.0
	for _, m := range base {
		c := cum(plainByDay[monthKey(m)], rep.DaysInMonth)
		ce := cum(everyByDay[monthKey(m)], rep.DaysInMonth)
		for d := 1; d <= rep.DaysInMonth; d++ {
			usualCum[d] += c[d] / float64(len(base))
			usualEvCum[d] += ce[d] / float64(len(base))
		}
		full := 0.0
		for _, v := range plainByDay[monthKey(m)] {
			full += v
		}
		usualFull += full / float64(len(base))
	}
	for d := 1; d <= rep.DaysInMonth; d++ {
		p := Point{Day: d, Last: round(lastCum[d]), LastEveryday: round(lastEvCum[d])}
		if d <= D {
			p.This = ptr(thisCum[d])
			p.ThisEveryday = ptr(thisEvCum[d])
		}
		if len(base) > 0 {
			p.Usual = ptr(usualCum[d])
		}
		rep.Cumulative = append(rep.Cumulative, p)
	}
	rep.Comparable = round(thisCum[D])
	rep.LastMonth = round(lastCum[min(D, rep.DaysInMonth)])
	rep.EverydayComparable = round(thisEvCum[D])
	rep.EverydayLastMonth = round(lastEvCum[min(D, rep.DaysInMonth)])
	if len(base) > 0 {
		rep.Usual = ptr(usualCum[D])
		rep.VsUsual = ptr(thisCum[D] - usualCum[D])
		rep.EverydayUsual = ptr(usualEvCum[D])
		rep.EverydayVsUsual = ptr(thisEvCum[D] - usualEvCum[D])
	}
	rep.Recurring = round(rep.Recurring)
	rep.Everyday = round(rep.Everyday)
	for d := 1; d <= rep.DaysInMonth; d++ {
		dd := days[d]
		dd.Day = d
		dd.Spent, dd.Everyday = round(dd.Spent), round(dd.Everyday)
		if dd.Items == nil {
			dd.Items = []DayItem{}
		}
		sort.SliceStable(dd.Items, func(i, j int) bool { return dd.Items[i].Amount > dd.Items[j].Amount })
		rep.Days = append(rep.Days, dd)
	}
	if rep.Current {
		var proj float64
		if len(base) > 0 {
			proj = rep.Spent + math.Max(0, usualFull-usualCum[D])
		} else if D > 0 {
			proj = rep.Spent / float64(D) * float64(rep.DaysInMonth)
		}
		rep.Projected = ptr(proj)
	}
	for d := 1; d <= D; d++ {
		rep.Daily = append(rep.Daily, DaySpend{Day: d, Spent: round(daily[d])})
	}

	// Categories, biggest first; "usual" only when there are earlier months.
	for _, ca := range cats {
		if ca.c.Count == 0 && ca.c.Spent == 0 && ca.baseToD == 0 {
			continue
		}
		c := ca.c
		c.Spent = round(c.Spent)
		if rep.Spent > 0 {
			c.Share = round(c.Spent / rep.Spent * 100)
		}
		if len(base) > 0 {
			c.Usual = ptr(ca.baseToD / float64(len(base)))
			c.Change = ptr(ca.plainToD - ca.baseToD/float64(len(base)))
		}
		rep.Categories = append(rep.Categories, c)
	}
	sort.Slice(rep.Categories, func(i, j int) bool {
		if rep.Categories[i].Spent != rep.Categories[j].Spent {
			return rep.Categories[i].Spent > rep.Categories[j].Spent
		}
		return rep.Categories[i].Name < rep.Categories[j].Name
	})

	for _, m := range merchants {
		m.Spent = round(m.Spent)
		m.Avg = round(m.Spent / float64(m.Count))
		rep.Merchants = append(rep.Merchants, *m)
	}
	sort.Slice(rep.Merchants, func(i, j int) bool {
		if rep.Merchants[i].Spent != rep.Merchants[j].Spent {
			return rep.Merchants[i].Spent > rep.Merchants[j].Spent
		}
		return rep.Merchants[i].Name < rep.Merchants[j].Name
	})
	if len(rep.Merchants) > 8 {
		rep.Merchants = rep.Merchants[:8]
	}

	toTxn := func(r Row) Txn {
		t := Txn{ID: r.ID, Title: r.Title, Amount: round(r.Amount), Date: r.Day.Format("2006-01-02"), Category: r.Category, Color: r.Color, Recurring: r.Recurring != nil}
		if !r.Plain {
			t.Slate = r.Slate
		}
		return t
	}
	spends := make([]Row, 0, len(thisRows))
	for _, r := range thisRows {
		if r.Type == "expense" || r.Type == "writeoff" {
			spends = append(spends, r)
		}
	}
	sort.SliceStable(spends, func(i, j int) bool { return spends[i].Amount > spends[j].Amount })
	for _, r := range spends[:min(5, len(spends))] {
		rep.Largest = append(rep.Largest, toTxn(r))
	}

	// Unusual: a Plain expense well above its category's typical size, or a
	// big spend somewhere new. Floors keep small change out of it.
	newFloor := math.Max(1000, 0.05*usualFull)
	seenThisMonth := map[string]bool{}
	for _, r := range spends {
		if r.Type != "expense" || !r.Plain {
			continue
		}
		mk := MerchantKey(r.Title)
		reason := ""
		if h := sizes[catKey(r)]; len(h) >= 4 {
			med := median(h)
			if med > 0 && r.Amount >= 2.5*med && r.Amount-med >= 300 {
				reason = fmt.Sprintf("%.1f× your usual %s spend (₹%s)", r.Amount/med, r.Category, money(med))
			}
		}
		// Without enough history for the category, a single spend that is a
		// big slice of the month, and bigger than anything like it before,
		// still stands out (a yearly domain renewal, an appliance).
		if h := sizes[catKey(r)]; reason == "" && len(h) < 4 && r.Amount >= 1000 && rep.Spent > 0 && r.Amount >= 0.15*rep.Spent {
			similar := false
			for _, x := range h {
				similar = similar || x >= 0.5*r.Amount
			}
			if !similar {
				reason = fmt.Sprintf("Big one-off: %.0f%% of this month's spending", r.Amount/rep.Spent*100)
			}
		}
		// "New" needs three full months of history before this one: with
		// less, most things are new.
		if reason == "" && !first.IsZero() && full(month.AddDate(0, -baseMonths, 0), first) &&
			!seenBefore[mk] && !seenThisMonth[mk] && r.Amount >= newFloor {
			reason = "New: nothing like it since you started"
			if !full(month.AddDate(0, -(trendMonths-1), 0), first) {
				reason = "New: nothing like it in the last year"
			}
		}
		seenThisMonth[mk] = true
		if reason != "" {
			t := toTxn(r)
			t.Reason = reason
			rep.Unusual = append(rep.Unusual, t)
		}
	}
	if len(rep.Unusual) > 5 {
		rep.Unusual = rep.Unusual[:5]
	}

	rep.BigLine, rep.Standouts = standouts(thisRows, bigHist, sizes, seenBefore, recPrev, catKey, toTxn, len(rows) > len(thisRows))
	rep.Places = places(thisRows)

	// Trend: the twelve months ending this one, from the first with data;
	// an earlier month with nothing recorded is left out, not drawn as ₹0.
	for i := trendMonths - 1; i >= 0; i-- {
		m := month.AddDate(0, -i, 0)
		if !started(m, first) || (i > 0 && !hasData[monthKey(m)]) {
			continue
		}
		tm := trend[monthKey(m)]
		if tm == nil {
			tm = &Month{Month: monthKey(m)}
		}
		out := Month{Month: tm.Month, Income: round(tm.Income), Spent: round(tm.Spent), Recurring: round(tm.Recurring), Everyday: round(tm.Everyday)}
		out.Saved = round(out.Income - out.Spent)
		if out.Income > 0 {
			out.Rate = ptr(out.Saved / out.Income * 100)
		}
		rep.Trend = append(rep.Trend, out)
	}

	if rep.Categories == nil {
		rep.Categories = []Category{}
	}
	if rep.Merchants == nil {
		rep.Merchants = []Merchant{}
	}
	if rep.Largest == nil {
		rep.Largest = []Txn{}
	}
	if rep.Unusual == nil {
		rep.Unusual = []Txn{}
	}
	if rep.Daily == nil {
		rep.Daily = []DaySpend{}
	}
	if rep.RecurringItems == nil {
		rep.RecurringItems = []RecurringCycle{}
	}
	return rep
}

// bigLine is the amount at which payments this size or bigger make up half
// of sizes' total: a money-weighted median, so a hundred ₹22 payments barely
// move it while a few big ones set it. 0 for no sizes.
func bigLine(sizes []float64) float64 {
	s := append([]float64(nil), sizes...)
	sort.Sort(sort.Reverse(sort.Float64Slice(s)))
	total := 0.0
	for _, v := range s {
		total += v
	}
	run := 0.0
	for _, v := range s {
		run += v
		if run >= total/2 {
			return v
		}
	}
	return 0
}

// recPay is one earlier recurring payment: a row, or for an item paid in
// parts a whole bill (bill = its id, amount = its total).
type recPay struct {
	bill   int64
	amount float64
}

// addRecPay adds a row to an item's earlier payments; the parts of one bill
// count once, as the bill.
func addRecPay(prev []recPay, r Row) []recPay {
	if !r.RecurringInParts {
		return append(prev, recPay{amount: r.Amount})
	}
	for _, p := range prev {
		if p.bill == r.RecurringBill {
			return prev
		}
	}
	return append(prev, recPay{bill: r.RecurringBill, amount: r.RecurringBillTotal})
}

func amounts(ps []recPay) []float64 {
	out := make([]float64, len(ps))
	for i, p := range ps {
		out[i] = p.amount
	}
	return out
}

// standouts lists the month's payments out of the ordinary, biggest first:
// everyday Plain expenses at or above "big for you" that aren't the usual
// size for their category, and recurring ones well above their usual amount. hist is the 90 days of everyday Plain expenses
// before the month; with fewer than bigMinRows, this month's join it (a first
// month still has a line). hadHistory: anything was recorded before.
func standouts(this []Row, hist []float64, sizes map[string][]float64, seen map[string]bool, recPrev map[int64][]recPay,
	catKey func(Row) string, toTxn func(Row) Txn, hadHistory bool) (*float64, []Txn) {
	if len(hist) < bigMinRows {
		hist = append([]float64(nil), hist...)
		for _, r := range this {
			if r.Type == "expense" && r.Plain && r.Recurring == nil {
				hist = append(hist, r.Amount)
			}
		}
	}
	var line *float64
	if len(hist) >= bigMinRows/2 {
		line = ptr(bigLine(hist))
	}
	out := []Txn{}
	seenNow := map[string]bool{}
	billSeen := map[int64]bool{}
	for _, r := range this {
		if r.Type != "expense" || !r.Plain {
			continue
		}
		mk := MerchantKey(r.Title)
		first := !seen[mk] && !seenNow[mk]
		seenNow[mk] = true
		reason := ""
		if r.Recurring != nil && r.RecurringInParts {
			// A bill paid in parts: the whole bill against earlier bills'
			// average, once (on its first part this month).
			if billSeen[r.RecurringBill] {
				continue
			}
			billSeen[r.RecurringBill] = true
			usual, n := 0.0, 0
			for _, p := range recPrev[*r.Recurring] {
				if p.bill != r.RecurringBill {
					usual += p.amount
					n++
				}
			}
			if n > 0 {
				usual /= float64(n)
			} else {
				usual = r.RecurringAmount
			}
			if total := r.RecurringBillTotal; usual > 0 && total >= billOver*usual {
				reason = fmt.Sprintf("This bill ₹%s, %.0f%% more than the usual ₹%s", money(total), (total/usual-1)*100, money(usual))
			}
		} else if r.Recurring != nil {
			// Fixed items against the last payment, bills that vary against
			// their average; the item's own amount before any payment.
			prev, usual, over := amounts(recPrev[*r.Recurring]), r.RecurringAmount, billOver
			if r.RecurringKind == "subscription" {
				over = fixedOver
				if len(prev) > 0 {
					usual = prev[len(prev)-1]
				}
			} else if len(prev) > 0 {
				usual = 0
				for _, v := range prev {
					usual += v / float64(len(prev))
				}
			}
			if usual > 0 && r.Amount >= over*usual {
				reason = fmt.Sprintf("%.0f%% more than the usual ₹%s", (r.Amount/usual-1)*100, money(usual))
			}
		} else if line != nil && r.Amount >= *line {
			// Big for you, and not the usual size for where it went: well
			// above its category's typical payment, somewhere new, or in a
			// category with too little history to say. A big payment of the
			// usual size at a usual place isn't out of the ordinary.
			h := sizes[catKey(r)]
			switch {
			case len(h) >= 4 && median(h) > 0 && r.Amount >= 2*median(h):
				reason = fmt.Sprintf("%s× your usual %s payment (₹%s)", times(r.Amount/median(h)), r.Category, money(median(h)))
			case first && hadHistory:
				reason = "First time here"
			case len(h) < 4:
				reason = "Bigger than most of your payments"
			}
		}
		if reason != "" {
			t := toTxn(r)
			t.Reason = reason
			out = append(out, t)
		}
	}
	sort.SliceStable(out, func(i, j int) bool { return out[i].Amount > out[j].Amount })
	if len(out) > maxStand {
		out = out[:maxStand]
	}
	return line, out
}

// times writes a ratio for a reason: "2.5", "4", "36".
func times(v float64) string {
	if v >= 10 {
		return fmt.Sprintf("%.0f", v)
	}
	return strings.TrimSuffix(fmt.Sprintf("%.1f", v), ".0")
}

// places groups the month's everyday expenses by title, biggest first.
func places(this []Row) []Place {
	by := map[string]*Place{}
	var order []string
	for _, r := range this {
		if r.Type != "expense" || r.Recurring != nil {
			continue
		}
		k := MerchantKey(r.Title)
		p := by[k]
		if p == nil {
			p = &Place{}
			by[k] = p
			order = append(order, k)
		}
		p.Name, p.Category, p.Color = strings.TrimSpace(r.Title), r.Category, r.Color // latest wins
		p.Count++
		p.Spent += r.Amount
	}
	out := make([]Place, 0, len(order))
	for _, k := range order {
		p := *by[k]
		p.Spent = round(p.Spent)
		p.Avg = round(p.Spent / float64(p.Count))
		out = append(out, p)
	}
	sort.SliceStable(out, func(i, j int) bool { return out[i].Spent > out[j].Spent })
	if len(out) > maxPlaces {
		out = out[:maxPlaces]
	}
	return out
}

func median(v []float64) float64 {
	s := append([]float64(nil), v...)
	sort.Float64s(s)
	n := len(s)
	if n%2 == 1 {
		return s[n/2]
	}
	return (s[n/2-1] + s[n/2]) / 2
}

// money formats a figure the app's way: Indian grouping, two decimals
// (1234.5 → "1,234.50"), never rounded to whole rupees.
func money(v float64) string {
	paise := int64(math.Round(math.Abs(v) * 100))
	s := fmt.Sprint(paise / 100)
	if len(s) > 3 {
		head, tail := s[:len(s)-3], s[len(s)-3:]
		var parts []string
		for len(head) > 2 {
			parts = append([]string{head[len(head)-2:]}, parts...)
			head = head[:len(head)-2]
		}
		if head != "" {
			parts = append([]string{head}, parts...)
		}
		s = strings.Join(parts, ",") + "," + tail
	}
	s = fmt.Sprintf("%s.%02d", s, paise%100)
	if v < 0 && paise > 0 {
		s = "-" + s
	}
	return s
}
