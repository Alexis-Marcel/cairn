package taxfr

// The walk through the history TaxFR uses, as in Fundarr's
// pkg/portfolio/portfolio.go at f3c40c6.

import (
	"sort"
	"time"

	"github.com/Alexis-Marcel/fundarr/pkg/model"
	"github.com/shopspring/decimal"
)

// Price is the unit price of an asset on the day of at, in euros; ok is
// false when no price is known. A pkg/portfolio Price converts to it.
type Price func(a model.Asset, at time.Time) (p decimal.Decimal, ok bool)

// Cached remembers p's answers by asset and day: the same days come back
// for every disposal.
func Cached(p Price) Price {
	type key struct{ asset, day string }
	type val struct {
		p  decimal.Decimal
		ok bool
	}
	memo := map[key]val{}
	return func(a model.Asset, at time.Time) (decimal.Decimal, bool) {
		k := key{a.Key(), at.UTC().Format(time.DateOnly)}
		if v, ok := memo[k]; ok {
			return v.p, v.ok
		}
		v, ok := p(a, at)
		memo[k] = val{v, ok}
		return v, ok
	}
}

// value of an amount; nothing is worth nothing, priced or not.
func (p Price) value(a model.Amount, at time.Time) (decimal.Decimal, bool) {
	if a.Qty.IsZero() {
		return decimal.Zero, true
	}
	u, ok := p(a.Asset, at)
	return u.Mul(a.Qty), ok
}

func crypto(a model.Asset) bool { return a.Kind == model.Crypto }

// legs returns what a trade brought in and what it gave.
func legs(a model.Activity) (in, given model.Amount) {
	if a.Side == model.Sell {
		return *a.Quote, a.Base
	}
	return a.Base, *a.Quote
}

func isTrade(a model.Activity) bool { return a.Type == model.Trade && a.Quote != nil }

// walker replays the history in order and keeps what each source holds
// (of the assets keep says) and the money invested so far.
type walker struct {
	keep     func(model.Asset) bool
	price    Price
	in, out  map[string]string // deposit → withdrawal, withdrawal → deposit
	held     map[string]map[string]decimal.Decimal
	assets   map[string]model.Asset
	invested decimal.Decimal
	unpriced map[string]model.Asset
}

func newWalker(price Price, in map[string]string, keep func(model.Asset) bool) *walker {
	w := &walker{keep: keep, price: price, in: in, out: map[string]string{}, held: map[string]map[string]decimal.Decimal{},
		assets: map[string]model.Asset{}, unpriced: map[string]model.Asset{}}
	for i, o := range in {
		w.out[o] = i
	}
	return w
}

func (w *walker) move(src string, a model.Amount, sign int64) {
	if !w.keep(a.Asset) || a.Qty.IsZero() {
		return
	}
	k := a.Asset.Key()
	if w.held[k] == nil {
		w.held[k], w.assets[k] = map[string]decimal.Decimal{}, a.Asset
	}
	w.held[k][src] = w.held[k][src].Add(a.Qty.Mul(decimal.NewFromInt(sign)))
}

// worth values what is known, recording what is not.
func (w *walker) worth(a model.Amount, at time.Time) decimal.Decimal {
	v, ok := w.price.value(a, at)
	if !ok {
		w.unpriced[a.Asset.Key()] = a.Asset
	}
	return v
}

// external: a move to or from outside your sources (or a correction).
func (w *walker) external(a model.Activity) bool {
	switch a.Type {
	case model.Deposit:
		return w.in[a.ID] == ""
	case model.Withdrawal:
		return w.out[a.ID] == ""
	}
	return a.Type == model.Adjustment
}

// apply replays one activity.
func (w *walker) apply(a model.Activity) {
	switch {
	case isTrade(a):
		in, given := legs(a)
		if !w.keep(in.Asset) && !w.keep(given.Asset) {
			break
		}
		w.move(a.SourceID, in, 1)
		w.move(a.SourceID, given, -1)
		switch {
		case given.Asset.Kind == model.Fiat && w.keep(in.Asset):
			w.invested = w.invested.Add(w.worth(given, a.Time))
		case w.keep(given.Asset) && in.Asset.Kind == model.Fiat:
			w.invested = w.invested.Sub(w.worth(in, a.Time))
		}
		if a.Fee != nil && a.Fee.Asset.Kind == model.Fiat {
			w.invested = w.invested.Add(w.worth(*a.Fee, a.Time))
		}
	case a.Inflow():
		w.move(a.SourceID, a.Base, 1)
		if w.keep(a.Base.Asset) && w.external(a) {
			w.invested = w.invested.Add(w.worth(a.Base, a.Time))
		}
	case a.Outflow():
		w.move(a.SourceID, a.Base, -1)
		if w.keep(a.Base.Asset) && w.external(a) {
			w.invested = w.invested.Sub(w.worth(a.Base, a.Time))
		}
	}
	if a.Fee != nil {
		w.move(a.SourceID, *a.Fee, -1)
	}
}

// qty held of an asset key, across sources (a source showing more leaving
// than arriving holds nothing).
func (w *walker) qty(k string) decimal.Decimal {
	q := decimal.Zero
	for _, v := range w.held[k] {
		if v.IsPositive() {
			q = q.Add(v)
		}
	}
	return q
}

// value of everything held, at the day's prices.
func (w *walker) value(at time.Time) decimal.Decimal {
	total := decimal.Zero
	for k, a := range w.assets {
		if q := w.qty(k); q.IsPositive() {
			total = total.Add(w.worth(model.Amount{Asset: a, Qty: q}, at))
		}
	}
	return total
}

func (w *walker) unpricedList() []model.Asset {
	out := []model.Asset{}
	for _, a := range w.unpriced {
		out = append(out, a)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Key() < out[j].Key() })
	return out
}
