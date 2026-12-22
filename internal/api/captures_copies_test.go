package api

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"sajni/internal/ai"
	"sajni/internal/auth"
	"sajni/internal/db"
	"sajni/internal/dbtest"
)

// The owner's 30 Nov 2026 messages: a copy whose account was guessed from a
// name (POP → the slice card, Amazon Pay → the wallet) is still a copy of the
// payment another channel filed on the real account, and one app's two
// notifications for one payment are two reporters.
func TestCaptureCopyGuessedAccount(t *testing.T) {
	dsn := dbtest.URL(t)
	if dsn == "" {
		t.Skip("SAJNI_TEST_DATABASE_URL not set")
	}
	d, err := db.New(dsn)
	if err != nil {
		t.Fatal(err)
	}
	defer d.Close()
	uid := "01900000-0000-7000-8000-0000000000d3"
	d.Exec(`DELETE FROM users WHERE id = $1`, uid)
	d.Exec(`INSERT INTO users (id, email, name) VALUES ($1, 'copies@test', 'T')`, uid)
	d.Exec(`INSERT INTO fin_slates (user_id, name, is_plain) VALUES ($1, 'Plain', TRUE)`, uid)
	defer d.Exec(`DELETE FROM users WHERE id = $1`, uid)
	var kotak, rupay, card, wallet int64
	d.QueryRow(`INSERT INTO fin_accounts (user_id, name, type, match_hints) VALUES ($1,'Salary','savings','2851, kotak') RETURNING id`, uid).Scan(&kotak)
	d.QueryRow(`INSERT INTO fin_accounts (user_id, name, type, match_hints) VALUES ($1,'RuPay','credit_card','7744, slice, POP') RETURNING id`, uid).Scan(&rupay)
	d.QueryRow(`INSERT INTO fin_accounts (user_id, name, type, match_hints) VALUES ($1,'Amazon Pay CC','credit_card','8004, Amazon Pay ICICI') RETURNING id`, uid).Scan(&card)
	d.QueryRow(`INSERT INTO fin_accounts (user_id, name, type, match_hints) VALUES ($1,'Amazon Wallet','cash','Amazon Pay, Apay') RETURNING id`, uid).Scan(&wallet)

	canned := map[string]ai.ParsedTxn{}
	parse := func(text string, p ai.ParsedTxn) string { canned[text] = p; return text }
	captureParserSwapped = true
	old := captureParser
	captureParser = func(_ context.Context, _ Deps, _, text, _ string) (ai.ParsedTxn, int, error) {
		return canned[text], 1, nil
	}
	defer func() { captureParser, captureParserSwapped = old, false }()
	mux := http.NewServeMux()
	registerFinanceRoutes(mux, Deps{DB: d, AILimiter: newAILimiter()})
	// channel "" is what the phone sends for an app that isn't mail.
	post := func(text, source, sender, channel string) captureResp {
		t.Helper()
		var buf bytes.Buffer
		json.NewEncoder(&buf).Encode(map[string]any{"text": text, "source": source, "sender": sender, "channel": channel, "sender_label": sender})
		req := httptest.NewRequest("POST", "/api/finance/captures", &buf)
		req = req.WithContext(context.WithValue(req.Context(), auth.ContextKey{}, uid))
		rec := httptest.NewRecorder()
		mux.ServeHTTP(rec, req)
		var out captureResp
		if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil || rec.Code >= 300 {
			t.Fatalf("capture: %d %s", rec.Code, rec.Body.String())
		}
		return out
	}
	rows := func(acct int64) (n int) {
		d.QueryRow(`SELECT count(*) FROM fin_transactions WHERE user_id = $1 AND account_id = $2`, uid, acct).Scan(&n)
		return
	}
	want := func(name string, got captureResp, outcome string) {
		t.Helper()
		if got.Outcome != outcome {
			t.Fatalf("%s: %q (%s), want %q", name, got.Outcome, got.Reason, outcome)
		}
	}
	day := "2026-11-30"

	// POP's ₹34.20 cashback: Kotak's SMS, then POP's two notifications.
	sms := parse("Received Rs.34.20 in your Kotak Bank AC 2851 from POPCLUBPAYOUTS on 30-11-26.UPI Ref:633476595282",
		ai.ParsedTxn{Amount: 34.2, Type: "income", Description: "Popclubpayouts", Date: day, Time: "09:12", AccountHint: "2851", RefID: "633476595282"})
	want("Kotak SMS", post(sms, "sms", "JD-KOTAKB-S", ""), "created")
	credited := parse("₹34.2 credited 💸\nCashback has been successfully credited to your primary bank account linked with POP UPI. 💰",
		ai.ParsedTxn{Amount: 34.2, Type: "income", Description: "POP UPI", Date: day, Time: "09:14", AccountHint: "POP UPI"})
	want("POP credited", post(credited, "notification", "com.popclub.android", ""), "absorbed")
	received := parse("₹34.2 received on POP\nYou have received ₹34.2 from POPCLUBPAYOUTS on POP App.",
		ai.ParsedTxn{Amount: 34.2, Type: "income", Description: "Popclubpayouts", Date: day, Time: "09:14", AccountHint: "POP"})
	want("POP received", post(received, "notification", "com.popclub.android", ""), "absorbed")
	if rows(kotak) != 1 || rows(rupay) != 0 {
		t.Fatalf("cashback: Kotak %d, RuPay %d rows; want 1, 0", rows(kotak), rows(rupay))
	}

	// The electricity bill: the ICICI card's SMS, then Amazon Pay's mail.
	cardSMS := parse("Rs 6,320.00 spent on ICICI Bank Card XX8004 on 30-Nov-26 at AMAZON PAY IN U.",
		ai.ParsedTxn{Amount: 6320, Type: "expense", Description: "Amazon Pay In Utility", Date: day, Time: "09:13", AccountHint: "8004"})
	want("card SMS", post(cardSMS, "sms", "JD-ICICIT-S", ""), "created")
	bill := parse("Your Electricity bill payment for Rs.6320.00 is successful\nPaid to MSEDCL",
		ai.ParsedTxn{Amount: 6320, Type: "expense", Description: "MSEDCL", Date: day, Time: "09:24", AccountHint: "Amazon Pay", RefID: "402-4146494-4845946"})
	want("Amazon Pay mail", post(bill, "notification", "com.google.android.gm", "com.google.android.gm/amazon pay india/your electricity bill payment for rs. is successful"), "absorbed")
	if rows(card) != 1 || rows(wallet) != 0 {
		t.Fatalf("bill: card %d, wallet %d rows; want 1, 0", rows(card), rows(wallet))
	}

	// Digits still decide: a card SMS for the same amount on another card is
	// its own payment.
	other := parse("Rs 34.20 spent on slice card xx7744", ai.ParsedTxn{Amount: 34.2, Type: "income", Description: "Refund", Date: day, Time: "09:30", AccountHint: "7744"})
	want("other card", post(other, "notification", "com.google.android.gm", "com.google.android.gm/slice/refund"), "created")
	if rows(rupay) != 1 {
		t.Fatalf("other card: RuPay %d rows; want 1", rows(rupay))
	}

	// 22 Dec: POP's notification came first and landed on the card hinted
	// "POP"; Kotak's SMS, naming 2851, is the same ₹200 and moves it to Kotak.
	popFirst := parse("₹200 received on POP\nYou have received ₹200 from DARSHAN SANJAY BORNARE on POP App.",
		ai.ParsedTxn{Amount: 200, Type: "income", Description: "Darshan Sanjay Bornare", Date: "2026-12-22", Time: "20:14", AccountHint: "POP"})
	first := post(popFirst, "notification", "com.popclub.android", "")
	want("POP first", first, "created")
	kotakSMS := parse("Received Rs.200.00 in your Kotak Bank AC 2851 from DARSHAN SANJAY BORNA on 22-12-26.UPI Ref:262300726316",
		ai.ParsedTxn{Amount: 200, Type: "income", Description: "Darshan Sanjay Borna", Date: "2026-12-22", Time: "20:14", AccountHint: "2851", RefID: "262300726316"})
	second := post(kotakSMS, "sms", "JD-KOTAKB-S", "")
	want("Kotak SMS second", second, "absorbed")
	if second.TxnID != first.TxnID {
		t.Fatalf("Kotak SMS joined %d, want %d", second.TxnID, first.TxnID)
	}
	var on int64
	d.QueryRow(`SELECT account_id FROM fin_transactions WHERE id = $1`, first.TxnID).Scan(&on)
	if on != kotak {
		t.Fatalf("₹200 on account %d, want Kotak %d", on, kotak)
	}
	var stray int
	d.QueryRow(`SELECT count(*) FROM fin_captures WHERE txn_id = $1 AND account_id IS DISTINCT FROM $2`, first.TxnID, kotak).Scan(&stray)
	if stray != 0 {
		t.Fatalf("%d captures of the ₹200 still on another account", stray)
	}
}
