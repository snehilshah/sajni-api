package db

import (
	"bufio"
	"os"
	"strconv"
	"strings"
	"testing"
	"time"
)

// The owner's two cards as of 2 Dec 2026 (amounts and times only):
// testdata/cards-2026-12.tsv is account, type, amount, IST time, split share.
// slice's Sept and Oct bills were ₹10,831.09 and ₹14,068.11 and its Nov bill
// ₹18,675.50; the Amazon Pay card's were ₹11,058.76, ₹9,392.77 (₹9,374.77
// paid + POP's ₹18 off) and ₹16,860.
func TestCardCyclesRealCards(t *testing.T) {
	loc, _ := time.LoadLocation("Asia/Kolkata")
	f, err := os.Open("testdata/cards-2026-12.tsv")
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	rows := map[string][]cardRow{}
	sc := bufio.NewScanner(f)
	for sc.Scan() {
		p := strings.Split(sc.Text(), "\t")
		amt, _ := strconv.ParseFloat(p[2], 64)
		at, err := time.ParseInLocation("2006-01-02T15:04:05", p[3], loc)
		if err != nil {
			t.Fatal(err)
		}
		rows[p[0]] = append(rows[p[0]], cardRow{typ: p[1], amount: amt, at: at, share: p[4] == "true"})
	}
	now := time.Date(2026, 12, 2, 10, 0, 0, 0, loc)
	type want struct {
		start, due, state, paidOn string
		amount                    float64
	}
	check := func(name string, opening float64, open float64, bills []want) []CardBill {
		t.Helper()
		o, got := cardCycles(opening, rows[name], 1, 16, now)
		if o.Amount != open || o.Start != "2026-12-01" || o.BillDate != "2027-01-01" || o.DueDate != "2027-01-16" {
			t.Errorf("%s open: %+v", name, *o)
		}
		if len(got) != len(bills) {
			t.Fatalf("%s: %d bills %+v", name, len(got), got)
		}
		for i, w := range bills {
			g := got[i]
			if g.Start != w.start || g.DueDate != w.due || g.State != w.state || g.PaidOn != w.paidOn || g.Amount != w.amount {
				t.Errorf("%s bill %d: %+v, want %+v", name, i, g, w)
			}
		}
		return got
	}
	slice := check("24", -10831.09, 1917.35, []want{
		{"2026-11-01", "2026-12-16", "due", "", 18675.50},
		{"2026-10-01", "2026-11-16", "paid", "2026-11-03", 14068.11},
		{"2026-09-01", "2026-10-16", "paid", "2026-10-08", 10831.09},
	})
	if n := slice[0]; n.Spends != 16428.06 || n.ForOthers != 2427.44 || n.Cashback != 180 || n.Carried != 0 || n.Other != 0 {
		t.Errorf("slice Nov breakdown: %+v", n)
	}
	if o := slice[1]; o.Cashback != 80 || o.Carried != 0 || !slice[2].Partial || o.Partial {
		t.Errorf("slice Oct: Spark's ₹80 is cashback, not part of the Sept payment: %+v", o)
	}
	amazon := check("26", -11058.76, 0, []want{
		{"2026-11-01", "2026-12-16", "due", "", 16860},
		{"2026-10-01", "2026-11-16", "paid", "2026-11-03", 9392.77},
		{"2026-09-01", "2026-10-16", "paid", "2026-10-08", 11058.76},
	})
	if n := amazon[0]; n.Cashback != 0 || n.Carried != 0 || n.Spends+n.ForOthers != 16860 {
		t.Errorf("Amazon Nov: POP's ₹18 paid the Oct bill: %+v", n)
	}

	// A part payment leaves the rest due; past the due date it's late.
	late := time.Date(2026, 12, 20, 10, 0, 0, 0, loc)
	part := append(append([]cardRow{}, rows["24"]...), cardRow{typ: "transfer_in", amount: 10000, at: time.Date(2026, 12, 10, 9, 0, 0, 0, loc)})
	_, got := cardCycles(-10831.09, part, 1, 16, late)
	if b := got[0]; b.Paid != 10000 || b.Left != 8675.50 || b.State != "late" {
		t.Errorf("part payment: %+v", b)
	}

	// What really happened: Souled Store refunded ₹2,648.87 on 3 Dec, so
	// slice asked for ₹16,026.63; Kotak paid ₹16,001.63 and POP took ₹25
	// off on 4 Dec. The bill stays ₹18,675.50, ₹2,648.87 of it refunded.
	at := func(d, h, m int) time.Time { return time.Date(2026, 12, d, h, m, 0, 0, loc) }
	paid := append(append([]cardRow{}, rows["24"]...),
		cardRow{typ: "refund", amount: 1766.22, at: at(3, 16, 31)},
		cardRow{typ: "refund", amount: 882.65, at: at(3, 16, 49)},
		cardRow{typ: "transfer_in", amount: 16001.63, at: at(4, 12, 30)},
		cardRow{typ: "income", amount: 25, at: at(4, 12, 30)})
	_, got = cardCycles(-10831.09, paid, 1, 16, at(5, 10, 0))
	if b := got[0]; b.Amount != 18675.50 || b.Paid != 18675.50 || b.Refunded != 2648.87 || b.State != "paid" || b.PaidOn != "2026-12-04" {
		t.Errorf("slice Nov, refunds after the bill: %+v", b)
	}
}

func TestCardDueFor(t *testing.T) {
	ist, _ := time.LoadLocation("Asia/Kolkata")
	for _, c := range []struct {
		sd, dd  int
		stmt    string
		wantDue string
	}{
		{1, 16, "2026-12-01", "2026-12-16"},
		{15, 5, "2026-11-15", "2026-12-05"},
		{31, 30, "2026-11-30", "2026-12-30"},
		{1, 31, "2027-02-01", "2027-02-28"},
	} {
		s, _ := time.ParseInLocation("2006-01-02", c.stmt, ist)
		if got := CardDueFor(s, c.sd, c.dd).Format("2006-01-02"); got != c.wantDue {
			t.Errorf("CardDueFor(%s, %d, %d) = %s, want %s", c.stmt, c.sd, c.dd, got, c.wantDue)
		}
	}
	if got := CardStatementOn(2026, time.November, 31, ist).Format("2006-01-02"); got != "2026-11-30" {
		t.Errorf("a 31st statement day bills on %s in November", got)
	}
}
