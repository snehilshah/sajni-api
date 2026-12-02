package finstats

import (
	"context"
	"testing"
	"time"

	"sajni/internal/db"
	"sajni/internal/dbtest"
)

// Load: a blank category becomes the user's Unknown (the database's
// default), deleting a category moves its rows there too, and a debt from
// before Sajni doesn't move the start of history.
func TestLoad(t *testing.T) {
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
	uid := "01900000-0000-7000-8000-0000000000f5"
	d.Exec(`DELETE FROM users WHERE id = $1`, uid)
	_, err = d.Exec(`INSERT INTO users (id, email, name) VALUES ($1, 'finstats@test', 'T')`, uid)
	must(err)
	var plain, bank, others int64
	must(d.QueryRow(`INSERT INTO fin_slates (user_id, name, is_plain) VALUES ($1, 'Plain', TRUE) RETURNING id`, uid).Scan(&plain))
	must(d.QueryRow(`INSERT INTO fin_accounts (user_id, name, type) VALUES ($1,'Bank','savings') RETURNING id`, uid).Scan(&bank))
	d.Exec(`DELETE FROM fin_categories WHERE user_id = $1`, uid)
	must(d.QueryRow(`INSERT INTO fin_categories (user_id, name, kind, color) VALUES ($1,'Others','expense','#123456') RETURNING id`, uid).Scan(&others))
	add := func(typ string, cat any, at string) {
		t.Helper()
		_, err := d.Exec(`INSERT INTO fin_transactions (user_id, account_id, category_id, type, amount, description, txn_at, slate_id) VALUES ($1,$2,$3,$4,100,'x',$5,$6)`,
			uid, bank, cat, typ, at, plain)
		must(err)
	}
	add("owed", nil, "2026-09-30T12:00:00+05:30")
	add("expense", nil, "2026-10-01T20:40:00+05:30")
	add("expense", others, "2026-10-02T10:00:00+05:30")

	ist, _ := time.LoadLocation("Asia/Kolkata")
	rows, first, err := Load(context.Background(), d, uid, time.Date(2026, 10, 1, 0, 0, 0, 0, ist))
	must(err)
	if want := time.Date(2026, 10, 1, 0, 0, 0, 0, ist); !first.Equal(want) {
		t.Fatalf("first = %v, want %v", first, want)
	}
	if len(rows) != 2 {
		t.Fatalf("rows: %+v", rows)
	}
	var unknown int64
	must(d.QueryRow(`SELECT id FROM fin_categories WHERE user_id = $1 AND kind = 'expense' AND fallback AND name = 'Unknown'`, uid).Scan(&unknown))
	if r := rows[0]; r.CategoryID == nil || *r.CategoryID != unknown || r.Category != "Unknown" {
		t.Fatalf("blank row: %+v", r)
	}
	if r := rows[1]; r.CategoryID == nil || *r.CategoryID != others || r.Category != "Others" || r.Color != "#123456" {
		t.Fatalf("Others row: %+v", r)
	}
	// Deleting Others moves its row to Unknown; the owed row stays blank.
	_, err = d.Exec(`DELETE FROM fin_categories WHERE id = $1`, others)
	must(err)
	var blanks, inUnknown int
	must(d.QueryRow(`SELECT COUNT(*) FILTER (WHERE category_id IS NULL), COUNT(*) FILTER (WHERE category_id = $2) FROM fin_transactions WHERE user_id = $1`, uid, unknown).Scan(&blanks, &inUnknown))
	if blanks != 1 || inUnknown != 2 {
		t.Fatalf("after delete: %d blank, %d Unknown", blanks, inUnknown)
	}
	// An income row gets the income Unknown; deleting the user still works.
	add("income", nil, "2026-10-03T10:00:00+05:30")
	var kind string
	must(d.QueryRow(`SELECT c.kind FROM fin_transactions t JOIN fin_categories c ON c.id = t.category_id WHERE t.user_id = $1 AND t.type = 'income'`, uid).Scan(&kind))
	if kind != "income" {
		t.Fatalf("income row's Unknown kind = %q", kind)
	}
	_, err = d.Exec(`DELETE FROM users WHERE id = $1`, uid)
	must(err)
}

// A payment linked to a Recurring item loads as recurring; the month's
// cycles list paid, to come and not recorded; a category's panel counts
// what was paid for others apart.
func TestRecurringCyclesAndCategory(t *testing.T) {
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
	uid := "01900000-0000-7000-8000-0000000000f6"
	d.Exec(`DELETE FROM users WHERE id = $1`, uid)
	_, err = d.Exec(`INSERT INTO users (id, email, name) VALUES ($1, 'finstats2@test', 'T')`, uid)
	must(err)
	var plain, bank, home, food, contrib int64
	must(d.QueryRow(`INSERT INTO fin_slates (user_id, name, is_plain) VALUES ($1, 'Plain', TRUE) RETURNING id`, uid).Scan(&plain))
	must(d.QueryRow(`INSERT INTO fin_accounts (user_id, name, type) VALUES ($1,'Bank','savings') RETURNING id`, uid).Scan(&bank))
	must(d.QueryRow(`INSERT INTO fin_categories (user_id, name, kind, color) VALUES ($1,'Home','expense','#2e9468') RETURNING id`, uid).Scan(&home))
	must(d.QueryRow(`INSERT INTO fin_categories (user_id, name, kind, color) VALUES ($1,'Food','expense','#F97316') RETURNING id`, uid).Scan(&food))
	add := func(typ string, cat int64, amount float64, title, at string) int64 {
		t.Helper()
		var id int64
		must(d.QueryRow(`INSERT INTO fin_transactions (user_id, account_id, category_id, type, amount, description, txn_at, slate_id) VALUES ($1,$2,$3,$4,$5,$6,$7,$8) RETURNING id`,
			uid, bank, cat, typ, amount, title, at, plain).Scan(&id))
		return id
	}
	item := func(name, kind string, amount float64, next string, cat int64) int64 {
		t.Helper()
		var id int64
		must(d.QueryRow(`INSERT INTO fin_billers (user_id, name, kind, amount, next_due_date, category_id) VALUES ($1,$2,$3,$4,$5,$6) RETURNING id`,
			uid, name, kind, amount, next, cat).Scan(&id))
		return id
	}
	pay := func(item int64, due, paid string, amount float64, txn int64) {
		t.Helper()
		var pid int64
		must(d.QueryRow(`INSERT INTO fin_biller_payments (user_id, biller_id, due_date, paid_date, amount) VALUES ($1,$2,$3,$4,$5) RETURNING id`,
			uid, item, due, paid, amount).Scan(&pid))
		_, err := d.Exec(`INSERT INTO fin_biller_payment_txns (payment_id, txn_id) VALUES ($1,$2)`, pid, txn)
		must(err)
	}
	contrib = item("Home Contrib", "subscription", 22000, "2026-12-05", home)
	item("ChatGPT Plus", "subscription", 1950, "2026-11-23", food)
	item("Electricity", "bill", 3930, "2026-11-01", home)
	pay(contrib, "2026-10-05", "2026-10-05", 21000, add("expense", home, 21000, "Home Contrib", "2026-10-05T10:00:00+05:30"))
	h := add("expense", home, 22000, "Home Contrib", "2026-11-06T10:00:00+05:30")
	pay(contrib, "2026-11-05", "2026-11-06", 22000, h)
	add("expense", food, 300, "Lunch", "2026-11-07T13:00:00+05:30")
	add("lend", food, 558.44, "Cake for Riya", "2026-11-08T18:00:00+05:30")

	ist, _ := time.LoadLocation("Asia/Kolkata")
	nov := time.Date(2026, 11, 1, 0, 0, 0, 0, ist)
	now := time.Date(2026, 11, 15, 12, 0, 0, 0, ist)
	rep, err := Build(ctx, d, uid, nov, now)
	must(err)
	if rep.Recurring != 22000 || rep.Everyday != 300 {
		t.Fatalf("split: %v / %v", rep.Recurring, rep.Everyday)
	}
	c := rep.RecurringItems
	if len(c) != 3 || c[0].Name != "Electricity" || c[0].State != "not_recorded" ||
		c[1].Name != "Home Contrib" || c[1].State != "paid" || *c[1].Paid != 22000 || *c[1].PaidOn != "2026-11-06" || *c[1].Last != 21000 ||
		c[2].Name != "ChatGPT Plus" || c[2].State != "to_come" || c[2].Due != "2026-11-23" || c[2].Color != "#F97316" {
		t.Fatalf("cycles: %+v", c)
	}
	f, err := BuildCategory(ctx, d, uid, food, nov, now)
	must(err)
	if f.Name != "Food" || f.Spent != 300 || f.ForOthers != 558.44 || f.ForOthersCount != 1 || len(f.Payments) != 1 {
		t.Fatalf("food: %+v", f)
	}
	if _, err := BuildCategory(ctx, d, uid, 999999999, nov, now); err == nil {
		t.Fatal("another user's or a missing category should fail")
	}
	_, err = d.Exec(`DELETE FROM users WHERE id = $1`, uid)
	must(err)
}
