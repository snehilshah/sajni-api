package finstats

import (
	"fmt"
	"sort"
	"strings"
	"testing"
	"time"
)

func TestCompute(t *testing.T) {
	ist, _ := time.LoadLocation("Asia/Kolkata")
	day := func(s string) time.Time { d, _ := time.ParseInLocation("2006-01-02", s, ist); return d }
	food, rent := int64(1), int64(2)
	var id int64
	row := func(date, typ string, amount float64, title string, cat *int64, plain bool) Row {
		id++
		name := "Others"
		if cat == &food {
			name = "Food"
		} else if cat == &rent {
			name = "Rent"
		}
		return Row{ID: id, Type: typ, Amount: amount, Title: title, Day: day(date), CategoryID: cat, Category: name, Plain: plain, Slate: map[bool]string{false: "Goa"}[plain]}
	}
	var rows []Row
	// July–September: rent ₹10,000 on the 1st, four ₹500 lunches by the 15th,
	// salary ₹50,000.
	for _, m := range []string{"2026-07", "2026-08", "2026-09"} {
		rows = append(rows, row(m+"-01", "income", 50000, "Salary", nil, true))
		rows = append(rows, row(m+"-01", "expense", 10000, "Rent", &rent, true))
		for _, d := range []string{"03", "06", "09", "12"} {
			rows = append(rows, row(m+"-"+d, "expense", 500, "Cafe X", &food, true))
		}
	}
	// October to the 16th: rent, the usual lunches, one ₹4,000 dinner, a
	// ₹2,500 first-time purchase, a ₹200 refund on Food, and a Goa trip.
	rows = append(rows,
		row("2026-10-01", "income", 50000, "Salary", nil, true),
		row("2026-10-01", "expense", 10000, "Rent", &rent, true),
		row("2026-10-03", "expense", 500, "Cafe X", &food, true),
		row("2026-10-06", "expense", 500, "cafe  x", &food, true),
		row("2026-10-08", "expense", 4000, "Fancy dinner", &food, true),
		row("2026-10-10", "expense", 2500, "Headphones", nil, true),
		row("2026-10-11", "refund", 200, "Cafe X refund", &food, true),
		row("2026-10-12", "expense", 8000, "Goa flights", nil, false),
	)
	now := time.Date(2026, 10, 16, 21, 0, 0, 0, ist)
	month, err := ParseMonth("", now)
	if err != nil {
		t.Fatal(err)
	}
	r := Compute(rows, month, now, day("2026-07-01"))

	if r.Month != "2026-10" || r.Day != 16 || !r.Current || r.BaseMonths != 3 {
		t.Fatalf("header: %+v", r)
	}
	// 10000 + 500 + 500 + 4000 + 2500 − 200 + 8000
	if r.Spent != 25300 || r.SlateSpent != 8000 || r.Income != 50000 || r.Saved != 24700 {
		t.Fatalf("totals: spent %v slate %v income %v saved %v", r.Spent, r.SlateSpent, r.Income, r.Saved)
	}
	if r.Rate == nil || *r.Rate != 49.4 {
		t.Fatalf("rate: %v", r.Rate)
	}
	// Usual by the 16th: rent + four lunches = 12,000. Plain this month: 17,300.
	if r.Usual == nil || *r.Usual != 12000 || r.Comparable != 17300 || *r.VsUsual != 5300 {
		t.Fatalf("usual: %v comparable %v vs %v", r.Usual, r.Comparable, r.VsUsual)
	}
	// Nothing more usually happens after the 16th.
	if r.Projected == nil || *r.Projected != 25300 {
		t.Fatalf("projected: %v", r.Projected)
	}
	if len(r.Cumulative) != 31 || r.Cumulative[15].This == nil || r.Cumulative[16].This != nil || *r.Cumulative[15].This != 17300 {
		t.Fatalf("cumulative: %+v", r.Cumulative[14:17])
	}

	// Food drives it: 4,800 this month to date vs 2,000 usual.
	var foodCat *Category
	for i := range r.Categories {
		if r.Categories[i].Name == "Food" {
			foodCat = &r.Categories[i]
		}
	}
	if foodCat == nil || foodCat.Spent != 4800 || *foodCat.Change != 2800 {
		t.Fatalf("food: %+v", foodCat)
	}
	// Others (headphones + the Goa flights, 10,500) outweighs Rent.
	if r.Categories[0].Name != "Others" || r.Categories[1].Name != "Rent" {
		t.Fatalf("biggest category first: %+v", r.Categories[0])
	}

	// Titles group case- and space-insensitively.
	var cafe *Merchant
	for i := range r.Merchants {
		if MerchantKey(r.Merchants[i].Name) == "cafe x" {
			cafe = &r.Merchants[i]
		}
	}
	if cafe == nil || cafe.Count != 2 || cafe.Spent != 1000 {
		t.Fatalf("merchants: %+v", r.Merchants)
	}

	if len(r.Largest) != 5 || r.Largest[0].Title != "Rent" || r.Largest[1].Slate != "Goa" {
		t.Fatalf("largest: %+v", r.Largest)
	}
	// The dinner is 8× a usual lunch; the headphones are new; the trip is a
	// slate, so it's never "unusual".
	if len(r.Unusual) != 2 || r.Unusual[0].Title != "Fancy dinner" || !strings.Contains(r.Unusual[0].Reason, "8.0×") ||
		r.Unusual[1].Title != "Headphones" || !strings.HasPrefix(r.Unusual[1].Reason, "New") {
		t.Fatalf("unusual: %+v", r.Unusual)
	}

	if len(r.Trend) != 4 || r.Trend[0].Month != "2026-07" || r.Trend[0].Spent != 12000 || r.Trend[3].Spent != 25300 {
		t.Fatalf("trend: %+v", r.Trend)
	}

	// A past month counts all its days and has no projection.
	sep, _ := ParseMonth("2026-09", now)
	p := Compute(rows, sep, now, day("2026-07-01"))
	if p.Current || p.Day != 30 || p.Projected != nil || p.BaseMonths != 2 || p.Spent != 12000 {
		t.Fatalf("past month: %+v", p)
	}
	// A first month: no usual, but a big one-off still stands out.
	oct := []Row{
		row("2026-10-02", "expense", 3669, "Cloudflare Domain", nil, true),
		row("2026-10-03", "expense", 400, "Lunch", &food, true),
		row("2026-10-04", "expense", 9000, "Rent", &rent, true),
		row("2026-10-05", "expense", 500, "Lunch", &food, true),
	}
	f := Compute(oct, month, now, day("2026-10-02"))
	if f.BaseMonths != 0 || f.Usual != nil || len(f.Trend) != 1 || len(f.Unusual) != 2 ||
		f.Unusual[0].Title != "Rent" || !strings.HasPrefix(f.Unusual[0].Reason, "Big one-off: 66%") {
		t.Fatalf("first month: %+v", f)
	}
	if _, err := ParseMonth("2026-11", now); err == nil {
		t.Fatal("a future month should be refused")
	}
}

// The owner's first months: recording from 1 Oct, Home Contrib ₹22,000 paid
// on 5 Oct and 6 Nov. On 15 Nov its usual is October's ₹22,000, not
// (22,000 + an empty September) ÷ 2.
func TestFirstMonthsAndWholeMonths(t *testing.T) {
	ist, _ := time.LoadLocation("Asia/Kolkata")
	day := func(s string) time.Time { d, _ := time.ParseInLocation("2006-01-02", s, ist); return d }
	home, food := int64(4350), int64(1)
	var id int64
	row := func(date string, amount float64, title string, cat *int64) Row {
		id++
		name := map[*int64]string{&home: "Home Contrib", &food: "Food"}[cat]
		return Row{ID: id, Type: "expense", Amount: amount, Title: title, Day: day(date), CategoryID: cat, Category: name, Plain: true}
	}
	rows := []Row{
		row("2026-10-01", 500, "Zara Perfume", &food),
		row("2026-10-05", 22000, "Home Contrib", &home),
		row("2026-10-31", 1000, "Halloween", &food),
		row("2026-11-06", 22000, "Home Contrib", &home),
		row("2026-11-10", 700, "Zomato", &food),
	}
	now := time.Date(2026, 11, 15, 12, 0, 0, 0, ist)
	nov, _ := ParseMonth("", now)
	r := Compute(rows, nov, now, day("2026-10-01"))
	if r.BaseMonths != 1 || r.UsualBasis != "October" || r.Usual == nil || *r.Usual != 22500 || *r.VsUsual != 200 {
		t.Fatalf("usual: base %d %q usual %v vs %v", r.BaseMonths, r.UsualBasis, r.Usual, r.VsUsual)
	}
	for _, c := range r.Categories {
		if c.Name == "Home Contrib" && (*c.Usual != 22000 || *c.Change != 0) {
			t.Fatalf("home contrib: usual %v change %v", *c.Usual, *c.Change)
		}
	}
	// One month of history: nothing is "new" yet.
	if len(r.Unusual) != 0 {
		t.Fatalf("unusual: %+v", r.Unusual)
	}
	// October's rest (the 31st) is still to come at this pace.
	if r.Projected == nil || *r.Projected != 23700 {
		t.Fatalf("projected: %v", r.Projected)
	}
	if len(r.Trend) != 2 || r.Trend[0].Month != "2026-10" {
		t.Fatalf("trend: %+v", r.Trend)
	}

	// November, looked back on in December, compares whole months: October's
	// 31st counts in usual and on the last point of its line.
	dec := time.Date(2026, 12, 2, 9, 0, 0, 0, ist)
	novPast, _ := ParseMonth("2026-11", dec)
	p := Compute(rows, novPast, dec, day("2026-10-01"))
	if p.Day != 30 || *p.Usual != 23500 || *p.VsUsual != -800 || p.LastMonth != 23500 || p.Cumulative[29].Last != 23500 {
		t.Fatalf("whole months: usual %v vs %v last %v", *p.Usual, *p.VsUsual, p.LastMonth)
	}
	for _, c := range p.Categories {
		if c.Name == "Food" && (*c.Usual != 1500 || *c.Change != -800) {
			t.Fatalf("food whole month: usual %v change %v", *c.Usual, *c.Change)
		}
	}

	// A month with nothing recorded is a gap, not ₹0: February's usual skips
	// an empty December and averages October and November.
	feb := time.Date(2027, 2, 10, 9, 0, 0, 0, ist)
	gap := append(rows[:len(rows):len(rows)], row("2027-01-03", 400, "Lunch", &food), row("2027-02-03", 400, "Lunch", &food))
	fm, _ := ParseMonth("", feb)
	g := Compute(gap, fm, feb, day("2026-10-01"))
	if g.BaseMonths != 2 || g.UsualBasis != "Nov, Jan average" {
		t.Fatalf("gap: base %d %q", g.BaseMonths, g.UsualBasis)
	}
	for _, m := range g.Trend {
		if m.Month == "2026-12" {
			t.Fatalf("empty December in the trend: %+v", g.Trend)
		}
	}
	// A first part-month never counts: recording from 20 Oct, November has
	// nothing to compare with.
	late := Compute(rows[3:], nov, now, day("2026-10-20"))
	if late.BaseMonths != 0 || late.Usual != nil || late.UsualBasis != "" {
		t.Fatalf("part month: %+v", late)
	}
	if b := basis([]time.Time{day("2026-12-01"), day("2026-11-01"), day("2026-10-01")}); b != "Oct–Dec average" {
		t.Fatalf("basis: %q", b)
	}
}

func TestMoney(t *testing.T) {
	for in, want := range map[float64]string{0: "0.00", 999: "999.00", 1000.5: "1,000.50", 125000: "1,25,000.00", 12345678.9: "1,23,45,678.90", -42.25: "-42.25"} {
		if got := money(in); got != want {
			t.Fatalf("money(%v) = %s, want %s", in, got, want)
		}
	}
}

// Recurring and everyday, the owner's November: Home Contrib and the
// electricity bill are linked to Recurring items; Smoke and lunches are
// daily; Souled Store, a concert and a big dinner stand out.
func TestRecurringEverydayAndStandouts(t *testing.T) {
	ist, _ := time.LoadLocation("Asia/Kolkata")
	day := func(s string) time.Time { d, _ := time.ParseInLocation("2006-01-02", s, ist); return d }
	home, smoke, food, shop, party, bills := int64(1), int64(2), int64(3), int64(4), int64(5), int64(6)
	names := map[int64]string{home: "Home Contrib", smoke: "Smoke", food: "Food", shop: "Shopping", party: "Party", bills: "Bills & Utilities"}
	homeItem, elecItem := int64(3), int64(6)
	var id int64
	row := func(date string, amount float64, title string, cat int64) Row {
		id++
		c := cat
		return Row{ID: id, Type: "expense", Amount: amount, Title: title, Day: day(date), CategoryID: &c, Category: names[cat], Plain: true}
	}
	rec := func(r Row, item int64, kind string, amount float64) Row {
		r.Recurring, r.RecurringKind, r.RecurringAmount = &item, kind, amount
		return r
	}
	var rows []Row
	for _, m := range []string{"2026-10", "2026-11"} {
		for d := 1; d <= 30; d++ {
			rows = append(rows, row(fmt.Sprintf("%s-%02d", m, d), 22, "Smoke", smoke))
		}
		for d := 2; d <= 16; d += 2 {
			rows = append(rows, row(fmt.Sprintf("%s-%02d", m, d), 200, "Lunch", food))
		}
	}
	rows = append(rows,
		row("2026-10-01", 1950, "Zara Perfume", shop),
		rec(row("2026-10-05", 22000, "Home Contrib", home), homeItem, "subscription", 22000),
		rec(row("2026-11-06", 22000, "Home Contrib", home), homeItem, "subscription", 22000),
		row("2026-11-15", 1475, "Bhagat Tarachand", food),
		row("2026-11-22", 3342, "Martin Garrix Concert", party),
		row("2026-11-27", 9618, "Souled Store", shop),
		rec(row("2026-11-30", 6320, "MSEDCL Electricity", bills), elecItem, "bill", 3930),
	)
	sort.SliceStable(rows, func(i, j int) bool { return rows[i].Day.Before(rows[j].Day) })
	dec := time.Date(2026, 12, 2, 9, 0, 0, 0, ist)
	nov, _ := ParseMonth("2026-11", dec)
	r := Compute(rows, nov, dec, day("2026-10-01"))

	if r.Recurring != 28320 || r.Everyday != 16695 || r.Spent != 45015 || r.Early {
		t.Fatalf("split: recurring %v everyday %v spent %v early %v", r.Recurring, r.Everyday, r.Spent, r.Early)
	}
	// October's everyday, whole month: 660 + 1,600 + 1,950.
	if r.EverydayUsual == nil || *r.EverydayUsual != 4210 || *r.EverydayVsUsual != 12485 || r.EverydayLastMonth != 4210 {
		t.Fatalf("everyday usual: %v vs %v last %v", r.EverydayUsual, r.EverydayVsUsual, r.EverydayLastMonth)
	}
	// Half of October's everyday money was in payments of ₹200 or more.
	if r.BigLine == nil || *r.BigLine != 200 {
		t.Fatalf("big line: %v", r.BigLine)
	}
	// The lunches reach the line but are the usual Food size; Home Contrib
	// is its usual amount; the bill is 61% over its estimate.
	want := []struct{ title, reason string }{
		{"Souled Store", "First time here"},
		{"MSEDCL Electricity", "61% more than the usual ₹3,930.00"},
		{"Martin Garrix Concert", "First time here"},
		{"Bhagat Tarachand", "7.4× your usual Food payment (₹200.00)"},
	}
	if len(r.Standouts) != len(want) {
		t.Fatalf("standouts: %+v", r.Standouts)
	}
	for i, w := range want {
		if s := r.Standouts[i]; s.Title != w.title || s.Reason != w.reason {
			t.Fatalf("standout %d: %+v, want %+v", i, s, w)
		}
	}
	if !r.Standouts[1].Recurring || r.Standouts[0].Recurring {
		t.Fatalf("recurring flags: %+v", r.Standouts)
	}
	if len(r.Days) != 30 || r.Days[26].Items[0].Title != "Souled Store" || r.Days[5].Everyday != 222 || r.Days[5].Spent != 22222 || !r.Days[5].Items[0].Recurring {
		t.Fatalf("days: %+v %+v", r.Days[26], r.Days[5])
	}
	if r.Cumulative[29].ThisEveryday == nil || *r.Cumulative[29].ThisEveryday != 16695 || r.Cumulative[29].LastEveryday != 4210 {
		t.Fatalf("everyday line: %+v", r.Cumulative[29])
	}
	if r.Places[0].Name != "Souled Store" || r.Places[2].Name != "Lunch" || r.Places[3].Name != "Bhagat Tarachand" {
		t.Fatalf("places: %+v", r.Places[:3])
	}
	for _, p := range r.Places {
		if p.Name == "Smoke" && (p.Count != 30 || p.Avg != 22) || p.Name == "Home Contrib" {
			t.Fatalf("place: %+v", p)
		}
	}
	if m := r.Trend[len(r.Trend)-1]; m.Recurring != 28320 || m.Everyday != 16695 {
		t.Fatalf("trend: %+v", m)
	}
	// Before the 5th it's too early to compare.
	if e := Compute(rows, nov, time.Date(2026, 11, 3, 9, 0, 0, 0, ist), day("2026-10-01")); !e.Early || e.CompareFrom != 5 {
		t.Fatalf("early: %v", e.Early)
	}

	// Food's panel: what moved it is the dinner; lunches held level.
	f := ComputeCategory(rows, nov, dec, day("2026-10-01"), food)
	if f.Name != "Food" || f.Spent != 3075 || f.Count != 9 || f.Typical == nil || *f.Typical != 200 || *f.Change != 1475 {
		t.Fatalf("food: %+v", f)
	}
	if len(f.Places) != 2 || f.Places[0].Name != "Bhagat Tarachand" || *f.Places[0].Change != 1475 || *f.Places[1].Change != 0 {
		t.Fatalf("food places: %+v", f.Places)
	}
	if len(f.Months) != 2 || f.Months[0].Spent != 1600 || f.Months[1].Spent != 3075 || f.Payments[0].Date != "2026-11-16" || f.Payments[1].Title != "Bhagat Tarachand" {
		t.Fatalf("food months/payments: %+v %+v", f.Months, f.Payments[0])
	}
	// Shopping: Souled Store up, the perfume not bought again.
	s := ComputeCategory(rows, nov, dec, day("2026-10-01"), shop)
	if len(s.Places) != 2 || s.Places[0].Name != "Souled Store" || s.Places[1].Name != "Zara Perfume" || *s.Places[1].Change != -1950 {
		t.Fatalf("shopping places: %+v", s.Places)
	}
}

// A bill paid in parts is compared as a whole bill, once: October's
// electricity was ₹3,000 + ₹3,930 = ₹6,930; a December bill of ₹4,000 +
// ₹7,000 = ₹11,000 is 66% more than their average (₹6,625), and a ₹6,320 bill isn't out of the ordinary.
func TestStandoutsBillsPaidInParts(t *testing.T) {
	item := int64(6)
	part := func(id int64, amount float64, bill int64, total float64) Row {
		return Row{ID: id, Type: "expense", Amount: amount, Title: "Electricity", Plain: true,
			Recurring: &item, RecurringKind: "bill", RecurringAmount: 6600, RecurringBill: bill, RecurringInParts: true, RecurringBillTotal: total}
	}
	var prev []recPay
	for _, r := range []Row{part(1, 3000, 10, 6930), part(2, 3930, 10, 6930), part(3, 6320, 11, 6320)} {
		prev = addRecPay(prev, r)
	}
	if len(prev) != 2 || prev[0].amount != 6930 || prev[1].amount != 6320 {
		t.Fatalf("earlier bills: %+v", prev)
	}
	toTxn := func(r Row) Txn { return Txn{ID: r.ID, Amount: r.Amount} }
	catKey := func(r Row) string { return r.Category }
	_, out := standouts([]Row{part(4, 4000, 12, 11000), part(5, 7000, 12, 11000)}, nil, nil, nil, map[int64][]recPay{item: prev}, catKey, toTxn, true)
	if len(out) != 1 || out[0].ID != 4 || out[0].Reason != "This bill ₹11,000.00, 66% more than the usual ₹6,625.00" {
		t.Fatalf("standouts: %+v", out)
	}
	_, out = standouts([]Row{part(6, 6320, 13, 6320)}, nil, nil, nil, map[int64][]recPay{item: prev}, catKey, toTxn, true)
	if len(out) != 0 {
		t.Fatalf("a usual bill stood out: %+v", out)
	}
}
