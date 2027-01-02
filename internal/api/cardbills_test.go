package api

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"sajni/internal/auth"
	"sajni/internal/db"
	"sajni/internal/dbtest"
)

// A card bill read over the API, and its reminders: a heads-up, then one
// nudge once it's late, each once; paying it in full stops them.
func TestCardBillsAPI(t *testing.T) {
	dsn := dbtest.URL(t)
	if dsn == "" {
		t.Skip("SAJNI_TEST_DATABASE_URL not set")
	}
	d, err := db.New(dsn)
	if err != nil {
		t.Fatal(err)
	}
	defer d.Close()
	uid := "01900000-0000-7000-8000-0000000000d7"
	d.Exec(`DELETE FROM users WHERE id = $1`, uid)
	d.Exec(`INSERT INTO users (id, email, name, timezone) VALUES ($1, 'cardbills@test', 'T', 'Asia/Kolkata')`, uid)
	d.Exec(`INSERT INTO fin_slates (user_id, name, is_plain) VALUES ($1, 'Plain', TRUE)`, uid)
	defer d.Exec(`DELETE FROM users WHERE id = $1`, uid)
	var card, salary int64
	d.QueryRow(`INSERT INTO fin_accounts (user_id, name, type, statement_day, due_day) VALUES ($1,'RuPay','credit_card',1,16) RETURNING id`, uid).Scan(&card)
	d.QueryRow(`INSERT INTO fin_accounts (user_id, name, type) VALUES ($1,'Salary','savings') RETURNING id`, uid).Scan(&salary)
	add := func(acct int64, typ string, amount float64, at string) {
		if _, err := d.Exec(`INSERT INTO fin_transactions (user_id, account_id, type, amount, description, txn_at) VALUES ($1,$2,$3,$4,'x',$5)`, uid, acct, typ, amount, at); err != nil {
			t.Fatal(err)
		}
	}
	add(card, "expense", 9618, "2026-11-27T10:16:00+05:30")
	add(card, "income", 50, "2026-11-24T23:21:00+05:30")
	add(card, "expense", 22, "2026-12-01T08:53:00+05:30") // statement day: the next bill

	mux := http.NewServeMux()
	deps := Deps{DB: d, AILimiter: newAILimiter()}
	registerFinanceRoutes(mux, deps)
	get := func() []db.CardBills {
		t.Helper()
		req := httptest.NewRequest("GET", "/api/finance/cards/bills", &bytes.Buffer{})
		req = req.WithContext(context.WithValue(req.Context(), auth.ContextKey{}, uid))
		rec := httptest.NewRecorder()
		mux.ServeHTTP(rec, req)
		var out []db.CardBills
		if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil || rec.Code != 200 {
			t.Fatalf("bills: %d %s", rec.Code, rec.Body.String())
		}
		return out
	}
	ist, _ := time.LoadLocation("Asia/Kolkata")
	defer func() { cardBillNow = time.Now }()
	cardBillNow = func() time.Time { return time.Date(2026, 12, 10, 10, 0, 0, 0, ist) }
	cards := get()
	if len(cards) != 1 || len(cards[0].Bills) != 1 || cards[0].Bills[0].Amount != 9568 || cards[0].Bills[0].DueDate != "2026-12-16" || cards[0].Owed != 9590 {
		t.Fatalf("cards: %+v", cards)
	}

	alerts := func(kind string) (n int) {
		d.QueryRow(`SELECT COUNT(*) FROM fin_card_bill_alerts WHERE account_id = $1 AND kind = $2`, card, kind).Scan(&n)
		return
	}
	cardBillNow = func() time.Time { return time.Date(2026, 12, 14, 10, 0, 0, 0, ist) }
	processCardBills(context.Background(), deps)
	processCardBills(context.Background(), deps)
	cardBillNow = func() time.Time { return time.Date(2026, 12, 18, 10, 0, 0, 0, ist) }
	processCardBills(context.Background(), deps)
	processCardBills(context.Background(), deps)
	if alerts("upcoming") != 1 || alerts("missed") != 1 {
		t.Fatalf("alerts: upcoming %d, missed %d", alerts("upcoming"), alerts("missed"))
	}

	// Paid in full (a transfer Salary → card): the bill reads paid.
	d.Exec(`INSERT INTO fin_transactions (user_id, account_id, type, amount, description, txn_at) VALUES ($1,$2,'transfer_in',9568,'Card bill','2026-12-19T09:00:00+05:30')`, uid, card)
	cardBillNow = func() time.Time { return time.Date(2027, 1, 14, 10, 0, 0, 0, ist) }
	if b := get()[0].Bills; b[len(b)-1].State != "paid" || b[len(b)-1].PaidOn != "2026-12-19" {
		t.Fatalf("after paying: %+v", b)
	}
}
