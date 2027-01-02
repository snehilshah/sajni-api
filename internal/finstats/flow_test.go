package finstats

import (
	"context"
	"fmt"
	"testing"
	"time"

	"sajni/internal/db"
	"sajni/internal/dbtest"
)

// The owner's December: salary ₹57,460 less Home Contrib and Claude is what
// is theirs to spend; RD interest is other income. Souled Store's refund
// counts against the purchase, and both bags came back.
func TestFlowMadeUpAndAverage(t *testing.T) {
	ist, _ := time.LoadLocation("Asia/Kolkata")
	day := func(s string) time.Time { d, _ := time.ParseInLocation("2006-01-02", s, ist); return d }
	food, shop := int64(1), int64(2)
	item := int64(3)
	var id int64
	row := func(date, typ string, amount float64, title string, cat int64) Row {
		id++
		c := cat
		return Row{ID: id, Type: typ, Amount: amount, Title: title, Day: day(date), CategoryID: &c, Category: map[int64]string{food: "Food", shop: "Shopping"}[cat], Plain: true}
	}
	salary := func(date string, amount float64) Row {
		r := row(date, "income", amount, "Salary", 9)
		r.Salary = true
		return r
	}
	home := func(date string) Row {
		r := row(date, "expense", 22000, "Home Contrib", 8)
		r.Recurring, r.RecurringKind, r.RecurringAmount = &item, "subscription", 22000
		return r
	}
	rows := []Row{
		salary("2026-10-05", 59070), home("2026-10-05"), row("2026-10-08", "expense", 10000, "Zara", shop),
		salary("2026-11-05", 67772), home("2026-11-06"), row("2026-11-27", "expense", 9618, "Souled Store", shop),
	}
	refund := row("2026-11-27", "refund", 2648.87, "Souled Store", shop)
	souled := rows[len(rows)-1].ID
	refund.RefundOf = &souled
	rows = append(rows, refund)
	rows = append(rows, salary("2026-12-04", 57460), home("2026-12-10"),
		row("2026-12-12", "income", 6734, "RD interest", 9))
	bags := row("2026-12-03", "expense", 2805, "2 Bags", shop)
	back := row("2026-12-03", "refund", 2800, "Bags refund", shop)
	back.RefundOf = &bags.ID
	rows = append(rows, bags, back, row("2026-12-13", "refund", 50, "Goodwill", food))
	for i := 1; i <= 14; i++ {
		rows = append(rows, row(fmt.Sprintf("2026-12-%02d", i), "expense", float64(100*i), fmt.Sprintf("Place %d", i), food))
	}
	now := time.Date(2027, 1, 2, 9, 0, 0, 0, ist)
	dec, _ := ParseMonth("2026-12", now)
	r := Compute(rows, dec, now, day("2026-10-01"))

	// Everyday: 10,500 of places + 5 of bags − 50.
	if f := r.Flow; !f.FromSalary || f.Salary != 57460 || f.Recurring != 22000 || f.ToSpend != 35460 || f.Everyday != 10455 || f.Left != 25005 || f.OtherIncome != 6734 {
		t.Fatalf("flow: %+v", f)
	}
	m := r.MadeUp
	if len(m.Top) != maxTop || m.Top[0].Title != "Place 14" || m.Top[11].Title != "Place 3" || m.TopTotal != 10200 {
		t.Fatalf("top: %+v", m)
	}
	if round(m.TopTotal+m.Rest) != r.Everyday || m.Rest != 255 || m.RestCount != 3 || len(m.RestCategories) != 2 ||
		m.RestCategories[0].Name != "Food" || m.RestCategories[0].Spent != 250 || m.RestCategories[1].Spent != 5 || m.RestCategories[1].Count != 1 {
		t.Fatalf("rest: %+v", m)
	}
	a := r.Average
	if a == nil || a.Basis != "Oct–Dec average" || a.Salary != 61434 || a.Recurring != 22000 || a.Left != round((27070+38802.87+25005)/3) {
		t.Fatalf("average: %+v", a)
	}
	if n := r.Trend[1]; n.Month != "2026-11" || n.ToSpend != 45772 || n.Everyday != 6969.13 || n.Left != 38802.87 {
		t.Fatalf("november: %+v", n)
	}

	// Looked at in November, the refund is part of the purchase's row.
	nov, _ := ParseMonth("2026-11", now)
	n := Compute(rows, nov, now, day("2026-10-01"))
	if s := n.MadeUp.Top[0]; s.Amount != 6969.13 || s.Refunded != 2648.87 || n.MadeUp.Rest != 0 {
		t.Fatalf("souled store: %+v", n.MadeUp)
	}
	if n.Average == nil || n.Average.Basis != "Oct–Nov average" {
		t.Fatalf("average in november: %+v", n.Average)
	}

	// Without an income item, the flow starts from all income.
	plain := append([]Row(nil), rows...)
	for i := range plain {
		plain[i].Salary = false
	}
	if f := Compute(plain, dec, now, day("2026-10-01")).Flow; f.FromSalary || f.Salary != 64194 || f.OtherIncome != 0 || f.Left != 31739 {
		t.Fatalf("no salary item: %+v", f)
	}
}

func TestRecurringToCome(t *testing.T) {
	paid := 3000.0
	items := []RecurringCycle{
		{ID: 1, Amount: 22000, State: "to_come"},
		{ID: 2, Amount: 6600, State: "not_recorded"},           // paid for someone else last time
		{ID: 3, Amount: 7000, State: "part_paid", Paid: &paid}, // half of it theirs
		{ID: 4, Amount: 489, State: "paid", Paid: &paid},
	}
	if v := recurringToCome(items, map[int64]float64{1: 1, 2: 0, 3: 0.5}); v != 24000 {
		t.Fatalf("to come: %v", v)
	}
	// Income not linked to its item yet counts toward the salary expected.
	f := Flow{Salary: 20000, Everyday: 500}
	f.expect(59070, 22000)
	if f.Salary != 59070 || f.SalaryToCome != 39070 || f.ToSpend != 37070 || f.Left != 36570 {
		t.Fatalf("expect: %+v", f)
	}
}

// From the database: a salary linked to its item, a refund dated in January
// for a December purchase, and January's salary and bills still to come, the
// electricity bill at ₹0 because the last one was paid for someone else.
func TestFlowFromDatabase(t *testing.T) {
	dsn := dbtest.URL(t)
	if dsn == "" {
		t.Skip("SAJNI_TEST_DATABASE_URL not set")
	}
	d, err := db.New(dsn)
	if err != nil {
		t.Fatal(err)
	}
	defer d.Close()
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	ctx := context.Background()
	uid := "01900000-0000-7000-8000-0000000000f7"
	d.Exec(`DELETE FROM users WHERE id = $1`, uid)
	_, err = d.Exec(`INSERT INTO users (id, email, name) VALUES ($1, 'finstats3@test', 'T')`, uid)
	must(err)
	var plain, bank int64
	must(d.QueryRow(`INSERT INTO fin_slates (user_id, name, is_plain) VALUES ($1, 'Plain', TRUE) RETURNING id`, uid).Scan(&plain))
	must(d.QueryRow(`INSERT INTO fin_accounts (user_id, name, type) VALUES ($1,'Bank','savings') RETURNING id`, uid).Scan(&bank))
	add := func(typ string, amount float64, title, at string, refundOf any) int64 {
		t.Helper()
		var id int64
		must(d.QueryRow(`INSERT INTO fin_transactions (user_id, account_id, type, amount, description, txn_at, slate_id, refund_of) VALUES ($1,$2,$3,$4,$5,$6,$7,$8) RETURNING id`,
			uid, bank, typ, amount, title, at, plain, refundOf).Scan(&id))
		return id
	}
	item := func(name string, amount float64, income bool, next, due string, txn int64) {
		t.Helper()
		var id, pid int64
		must(d.QueryRow(`INSERT INTO fin_billers (user_id, name, kind, amount, income, next_due_date) VALUES ($1,$2,'bill',$3,$4,$5) RETURNING id`,
			uid, name, amount, income, next).Scan(&id))
		must(d.QueryRow(`INSERT INTO fin_biller_payments (user_id, biller_id, due_date, paid_date, amount) VALUES ($1,$2,$3,$3,$4) RETURNING id`,
			uid, id, due, amount).Scan(&pid))
		_, err := d.Exec(`INSERT INTO fin_biller_payment_txns (payment_id, txn_id) VALUES ($1,$2)`, pid, txn)
		must(err)
	}
	item("Salary", 57460, true, "2027-01-05", "2026-12-05", add("income", 57460, "Salary", "2026-12-04T11:00:00+05:30", nil))
	item("Home", 22000, false, "2027-01-05", "2026-12-05", add("expense", 22000, "Home", "2026-12-10T11:00:00+05:30", nil))
	item("Electricity", 4060, false, "2027-01-16", "2026-12-31", add("lend", 4060, "Electricity", "2026-12-31T11:00:00+05:30", nil))
	add("income", 273, "Interest", "2026-12-31T23:59:00+05:30", nil)
	shoes := add("expense", 3000, "Shoes", "2026-12-30T11:00:00+05:30", nil)
	add("refund", 1000, "Shoes back", "2027-01-02T08:00:00+05:30", shoes)
	add("expense", 260, "Drinks", "2027-01-01T02:00:00+05:30", nil)

	ist, _ := time.LoadLocation("Asia/Kolkata")
	now := time.Date(2027, 1, 2, 9, 0, 0, 0, ist)
	dec, err := Build(ctx, d, uid, time.Date(2026, 12, 1, 0, 0, 0, 0, ist), now)
	must(err)
	if f := dec.Flow; !f.FromSalary || f.Salary != 57460 || f.OtherIncome != 273 || f.Recurring != 22000 || f.Everyday != 2000 || f.Left != 33460 || f.SalaryToCome != 0 {
		t.Fatalf("december: %+v", f)
	}
	if s := dec.MadeUp.Top[0]; s.Title != "Shoes" || s.Amount != 2000 || s.Refunded != 1000 {
		t.Fatalf("shoes: %+v", s)
	}
	jan, err := Build(ctx, d, uid, time.Date(2027, 1, 1, 0, 0, 0, 0, ist), now)
	must(err)
	if f := jan.Flow; f.Salary != 57460 || f.SalaryToCome != 57460 || f.Recurring != 22000 || f.RecurringToCome != 22000 || f.Everyday != 260 || f.Left != 35200 {
		t.Fatalf("january: %+v", f)
	}
	if m := jan.Trend[len(jan.Trend)-1]; m.Left != 35200 || m.ToSpend != 35460 {
		t.Fatalf("january in the trend: %+v", m)
	}
	_, err = d.Exec(`DELETE FROM users WHERE id = $1`, uid)
	must(err)
}
