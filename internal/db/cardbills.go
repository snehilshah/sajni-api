package db

import (
	"context"
	"database/sql"
	"math"
	"time"
)

// Card bills: each credit card's monthly bill, worked out from the card's
// own rows; nothing is stored.
//
// A cycle runs from one statement day (00:00 in the owner's calendar) to the
// next, so a charge on the statement day goes on the next bill. A bill is
// what the card owed when its cycle closed: the card's balance then. Credits
// after the close pay it, oldest first (POP's ₹18 discount counts with the
// ₹9,374.77 transfer toward a ₹9,392.77 bill), until the next close; anything
// still unpaid then is part of the next bill. Credits beyond the bill are the
// next cycle's cashback and refunds.
//
// Card bills are not spending: the spends inside them counted when they were
// made, and paying the bill is a transfer.

// CardBill is one cycle of a card. For the open cycle (not closed yet),
// Amount is the bill so far: this cycle's charges less its own credits.
type CardBill struct {
	Start    string  `json:"start"`     // the cycle's first day
	End      string  `json:"end"`       // its last day
	BillDate string  `json:"bill_date"` // the statement day that closes it
	DueDate  string  `json:"due_date"`
	Amount   float64 `json:"amount"`
	Paid     float64 `json:"paid"`
	// Refunded: the part of Paid that refunds after the close covered
	// (Souled Store's ₹2,648.87 on slice's ₹18,675.50 bill); the rest is
	// what the owner paid (transfers, POP's discount).
	Refunded float64 `json:"refunded"`
	Left     float64 `json:"left"`
	PaidOn   string  `json:"paid_on,omitempty"`
	// due | paid | late | none (nothing owed) | open (the running cycle)
	State string `json:"state"`
	// The cycle began before the card's rows in Sajni: only the amount and
	// its payment are known.
	Partial bool `json:"partial"`

	Spends        float64 `json:"spends"`
	SpendCount    int     `json:"spend_count"`
	ForOthers     float64 `json:"for_others"`
	OthersCount   int     `json:"others_count"`
	Cashback      float64 `json:"cashback"`
	CashbackCount int     `json:"cashback_count"`
	Refunds       float64 `json:"refunds"`
	RefundCount   int     `json:"refund_count"`
	// Other: money moved off the card (a refund sent on to the bank) less
	// credits that were neither payment, cashback nor refund.
	Other float64 `json:"other"`
	// Carried: left unpaid from the last bill (negative: credit from before).
	Carried float64 `json:"carried"`
	Entries int     `json:"entries"`
}

// CardBills is one credit card: what it owes now, the running cycle, and
// its bills, latest first.
type CardBills struct {
	AccountID    int64      `json:"account_id"`
	Account      string     `json:"account"`
	Color        string     `json:"color"`
	StatementDay int        `json:"statement_day"`
	DueDay       int        `json:"due_day"`
	Owed         float64    `json:"owed"`
	Open         *CardBill  `json:"open"`
	Bills        []CardBill `json:"bills"`
}

// CardStatementOn is the statement day in year/month, clamped to the
// month's last day (a 31st bills on 30 Nov), at midnight in loc.
func CardStatementOn(year int, month time.Month, statementDay int, loc *time.Location) time.Time {
	last := time.Date(year, month+1, 0, 0, 0, 0, 0, loc).Day()
	return time.Date(year, month, min(max(statementDay, 1), last), 0, 0, 0, 0, loc)
}

// CardDueFor is the due date of the bill made on stmt: the due day after
// it (the same month when it comes later in the month, else the next).
// No due day: 15 days after the statement.
func CardDueFor(stmt time.Time, statementDay, dueDay int) time.Time {
	if dueDay <= 0 {
		return stmt.AddDate(0, 0, 15)
	}
	m := time.Date(stmt.Year(), stmt.Month(), 1, 0, 0, 0, 0, stmt.Location())
	if dueDay <= statementDay {
		m = m.AddDate(0, 1, 0)
	}
	last := time.Date(m.Year(), m.Month()+1, 0, 0, 0, 0, 0, m.Location()).Day()
	return time.Date(m.Year(), m.Month(), min(dueDay, last), 0, 0, 0, 0, m.Location())
}

// CardStatementAfter is the first statement after at: the bill that will
// carry a charge made then (a charge on the statement day goes on the next).
func CardStatementAfter(at time.Time, statementDay int) time.Time {
	s := CardStatementOn(at.Year(), at.Month(), statementDay, at.Location())
	if !at.Before(s) {
		s = CardStatementOn(at.Year(), at.Month()+1, statementDay, at.Location())
	}
	return s
}

// CardCycleDue is the due date of the bill that will carry a charge made at
// `at` (a paid-for charge's default due date).
func CardCycleDue(at time.Time, statementDay, dueDay int) time.Time {
	return CardDueFor(CardStatementAfter(at, statementDay), statementDay, dueDay)
}

type cardRow struct {
	typ    string
	amount float64
	at     time.Time
	share  bool // a split bill's share: counted, not an entry of its own
}

// ListCardBills works out the bills of the owner's credit cards (one card
// when accountID > 0) as of now in loc.
func ListCardBills(ctx context.Context, q interface {
	QueryContext(context.Context, string, ...any) (*sql.Rows, error)
}, uid string, accountID int64, now time.Time, loc *time.Location) ([]CardBills, error) {
	rows, err := q.QueryContext(ctx, `SELECT id, name, COALESCE(color,''), COALESCE(statement_day,0), COALESCE(due_day,0), opening_balance
		FROM fin_accounts WHERE user_id = $1 AND type = 'credit_card' AND archived = FALSE AND ($2 = 0 OR id = $2)
		ORDER BY id`, uid, accountID)
	if err != nil {
		return nil, err
	}
	type card struct {
		CardBills
		opening float64
	}
	var cards []card
	for rows.Next() {
		var c card
		if err := rows.Scan(&c.AccountID, &c.Account, &c.Color, &c.StatementDay, &c.DueDay, &c.opening); err != nil {
			rows.Close()
			return nil, err
		}
		cards = append(cards, c)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, err
	}
	out := make([]CardBills, 0, len(cards))
	for _, c := range cards {
		trows, err := q.QueryContext(ctx, `SELECT type, amount, txn_at, split_of IS NOT NULL FROM fin_transactions
			WHERE user_id = $1 AND account_id = $2 ORDER BY txn_at, id`, uid, c.AccountID)
		if err != nil {
			return nil, err
		}
		var txns []cardRow
		for trows.Next() {
			var r cardRow
			if err := trows.Scan(&r.typ, &r.amount, &r.at, &r.share); err != nil {
				trows.Close()
				return nil, err
			}
			r.at = r.at.In(loc)
			txns = append(txns, r)
		}
		trows.Close()
		if err := trows.Err(); err != nil {
			return nil, err
		}
		cb := c.CardBills
		cb.Bills = []CardBill{}
		cb.Owed = c.opening
		for _, r := range txns {
			cb.Owed += cardDelta(r)
		}
		cb.Owed = round2(-cb.Owed)
		if cb.StatementDay > 0 {
			cb.Open, cb.Bills = cardCycles(c.opening, txns, cb.StatementDay, cb.DueDay, now.In(loc))
		}
		out = append(out, cb)
	}
	return out, nil
}

func cardDelta(r cardRow) float64 {
	switch r.typ {
	case "income", "refund", "transfer_in", "lend_repayment", "borrow":
		return r.amount
	case "expense", "transfer_out", "lend", "borrow_repayment":
		return -r.amount
	}
	return 0
}

func round2(v float64) float64 { return math.Round(v*100) / 100 }

// cardCycles walks the card's rows cycle by cycle. The first bill is the
// one made on the last statement day on or before the first row (or now):
// its cycle predates the rows, so it's partial.
func cardCycles(opening float64, txns []cardRow, sd, dd int, now time.Time) (*CardBill, []CardBill) {
	first := now
	if len(txns) > 0 && txns[0].at.Before(first) {
		first = txns[0].at
	}
	stmt := CardStatementAfter(first, sd)
	stmt = CardStatementOn(stmt.Year(), stmt.Month()-1, sd, now.Location())

	day := func(t time.Time) string { return t.Format("2006-01-02") }
	newBill := func(start, close time.Time) CardBill {
		return CardBill{Start: day(start), End: day(close.AddDate(0, 0, -1)), BillDate: day(close), DueDate: day(CardDueFor(close, sd, dd))}
	}
	prevStart := CardStatementOn(stmt.Year(), stmt.Month()-1, sd, now.Location())
	bill := newBill(prevStart, stmt)
	bill.Partial = true
	bill.Amount = round2(math.Max(0, -opening))
	bill.Carried = bill.Amount

	var bills []CardBill
	balance := opening
	i := 0
	for {
		next := CardStatementOn(stmt.Year(), stmt.Month()+1, sd, now.Location())
		cyc := newBill(stmt, next)
		var credits []cardRow
		for ; i < len(txns) && txns[i].at.Before(next); i++ {
			r := txns[i]
			d := cardDelta(r)
			balance += d
			if d != 0 && !r.share {
				cyc.Entries++
			}
			switch {
			case d > 0:
				credits = append(credits, r)
			case d < 0:
				switch r.typ {
				case "expense":
					cyc.Spends -= d
					cyc.SpendCount++
				case "lend":
					cyc.ForOthers -= d
					cyc.OthersCount++
				default:
					cyc.Other -= d
				}
			}
		}
		// The last bill is paid by transfers first (Salary → card), then by
		// other credits (POP's discount on the bill); the rest of each credit
		// is this cycle's cashback or refund.
		left := bill.Amount
		rest := make([]float64, len(credits))
		for pass := 0; pass < 2; pass++ {
			for k, r := range credits {
				if (r.typ == "transfer_in") != (pass == 0) {
					continue
				}
				rest[k] = r.amount
				take := math.Min(r.amount, math.Max(left, 0))
				if take <= 0 {
					continue
				}
				bill.Paid += take
				if r.typ == "refund" {
					bill.Refunded += take
				}
				rest[k] -= take
				if left -= take; left <= 0.005 && bill.PaidOn == "" {
					bill.PaidOn = day(r.at)
				}
			}
		}
		for k, r := range credits {
			if rest[k] <= 0.005 {
				continue
			}
			switch r.typ {
			case "income":
				cyc.Cashback += rest[k]
				cyc.CashbackCount++
			case "refund":
				cyc.Refunds += rest[k]
				cyc.RefundCount++
			default:
				cyc.Other -= rest[k]
			}
		}
		bill.Paid, bill.Refunded = round2(bill.Paid), round2(bill.Refunded)
		bill.Left = round2(math.Max(0, bill.Amount-bill.Paid))
		switch {
		case bill.Amount <= 0.005:
			bill.State = "none"
		case bill.Left <= 0.005:
			bill.State = "paid"
		case day(now) > bill.DueDate:
			bill.State = "late"
		default:
			bill.State = "due"
		}
		bills = append(bills, bill)

		charges := cyc.Spends + cyc.ForOthers + cyc.Other - cyc.Cashback - cyc.Refunds
		cyc.Spends, cyc.ForOthers, cyc.Cashback, cyc.Refunds, cyc.Other = round2(cyc.Spends), round2(cyc.ForOthers), round2(cyc.Cashback), round2(cyc.Refunds), round2(cyc.Other)
		if !next.After(now) {
			cyc.Amount = round2(math.Max(0, -balance))
			cyc.Carried = round2(cyc.Amount - charges)
			bill, stmt = cyc, next
			continue
		}
		cyc.Amount = round2(charges)
		cyc.State = "open"
		// Latest first; a partial first bill with nothing owed says nothing.
		out := make([]CardBill, 0, len(bills))
		for j := len(bills) - 1; j >= 0; j-- {
			if bills[j].Partial && bills[j].State == "none" {
				continue
			}
			out = append(out, bills[j])
		}
		return &cyc, out
	}
}
