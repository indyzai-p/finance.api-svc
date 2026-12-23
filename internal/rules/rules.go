// Package rules holds the tax rules of each country as data (packs.json) and evaluates them. An
// organization can add or replace tax and withholding codes of a pack; nothing here touches a database.
package rules

import (
	_ "embed"
	"encoding/json"
	"errors"
	"math/big"
	"regexp"
	"slices"
	"strings"
)

//go:embed packs.json
var packsJSON []byte

// Rate applies from a date, in basis points (1800 is 18%).
type Rate struct {
	From string `json:"from"`
	BP   int64  `json:"bp"`
}

// Code is a tax rate a document line can carry.
type Code struct {
	Code  string `json:"code"`
	Label string `json:"label"`
	Rates []Rate `json:"rates"`
}

// Withholding is tax the payer deducts. Thresholds are in major units of the pack currency.
type Withholding struct {
	Code  string `json:"code"`
	Label string `json:"label"`
	Rates []Rate `json:"rates"`
	// SingleThreshold makes one document above it liable on its own.
	SingleThreshold int64 `json:"singleThreshold"`
	// PeriodThreshold is the total per party in a Period ("year" or "month") above which tax is due.
	PeriodThreshold int64  `json:"periodThreshold"`
	Period          string `json:"period"`
	// Mode "full" taxes the whole total once over the threshold, "excess" only what is above it.
	Mode string `json:"mode"`
}

// Region is a state, emirate or territory.
type Region struct {
	Code  string `json:"code"`
	Name  string `json:"name"`
	Union bool   `json:"union,omitempty"`
}

// Pack is the rules of one country.
type Pack struct {
	Country          string        `json:"country"`
	Name             string        `json:"name"`
	Currency         string        `json:"currency"`
	Regime           string        `json:"regime"` // GST, VAT or NONE
	TaxName          string        `json:"taxName"`
	EUMember         bool          `json:"euMember"`
	FiscalStartMonth int           `json:"fiscalStartMonth"`
	TaxIDLabel       string        `json:"taxIdLabel"`
	TaxIDPattern     string        `json:"taxIdPattern"`
	Regions          []Region      `json:"regions"`
	TaxCodes         []Code        `json:"taxCodes"`
	Withholding      []Withholding `json:"withholding"`
}

var packs = func() map[string]Pack {
	var list []Pack
	if err := json.Unmarshal(packsJSON, &list); err != nil {
		panic("rules/packs.json: " + err.Error())
	}
	out := map[string]Pack{}
	for _, p := range list {
		out[p.Country] = p
	}
	return out
}()

// Countries lists the packs by country code.
func Countries() []Pack {
	out := []Pack{}
	for _, p := range packs {
		out = append(out, p)
	}
	slices.SortFunc(out, func(a, b Pack) int { return strings.Compare(a.Name, b.Name) })
	return out
}

// Override adds codes to a pack or replaces those with the same code.
type Override struct {
	TaxCodes    []Code        `json:"taxCodes"`
	Withholding []Withholding `json:"withholding"`
}

var codeForm = regexp.MustCompile(`^[A-Z0-9_-]{1,24}$`)
var dateForm = regexp.MustCompile(`^\d{4}-\d{2}-\d{2}$`)

func validRates(rates []Rate) bool {
	if len(rates) == 0 || len(rates) > 40 {
		return false
	}
	for _, r := range rates {
		if !dateForm.MatchString(r.From) || r.BP < 0 || r.BP > 10000 {
			return false
		}
	}
	return true
}

// Validate checks an override written by a user.
func (o Override) Validate() error {
	if len(o.TaxCodes) > 100 || len(o.Withholding) > 100 {
		return errors.New("too many codes")
	}
	for _, c := range o.TaxCodes {
		if !codeForm.MatchString(c.Code) || c.Label == "" || len(c.Label) > 120 || !validRates(c.Rates) {
			return errors.New("each tax code needs a code (A-Z, 0-9, - or _), a label and dated rates from 0 to 100%")
		}
	}
	for _, w := range o.Withholding {
		if !codeForm.MatchString(w.Code) || w.Label == "" || len(w.Label) > 120 || !validRates(w.Rates) ||
			w.SingleThreshold < 0 || w.PeriodThreshold < 0 || (w.Period != "year" && w.Period != "month") || (w.Mode != "full" && w.Mode != "excess") {
			return errors.New("each withholding code needs a code, label, rates, thresholds, a period (year, month) and a mode (full, excess)")
		}
	}
	return nil
}

func merge[T any](base, extra []T, key func(T) string) []T {
	out := slices.Clone(base)
	for _, e := range extra {
		if i := slices.IndexFunc(out, func(v T) bool { return key(v) == key(e) }); i >= 0 {
			out[i] = e
		} else {
			out = append(out, e)
		}
	}
	return out
}

// Lookup returns the pack of a country with an override applied.
func Lookup(country string, o Override) (Pack, bool) {
	p, ok := packs[strings.ToUpper(country)]
	if !ok {
		return p, false
	}
	p.TaxCodes = merge(p.TaxCodes, o.TaxCodes, func(c Code) string { return c.Code })
	p.Withholding = merge(p.Withholding, o.Withholding, func(w Withholding) string { return w.Code })
	return p, true
}

// RateOn is the rate in force on date, if any.
func RateOn(rates []Rate, date string) (int64, bool) {
	from, bp, found := "", int64(0), false
	for _, r := range rates {
		if r.From <= date && r.From >= from {
			from, bp, found = r.From, r.BP, true
		}
	}
	return bp, found
}

// HasRegion reports whether code is a region of the pack; a pack without regions accepts any.
func (p Pack) HasRegion(code string) bool {
	return len(p.Regions) == 0 || slices.ContainsFunc(p.Regions, func(r Region) bool { return r.Code == code })
}

// Supply types.
const (
	Domestic      = "DOMESTIC"
	IntraState    = "INTRA_STATE"
	InterState    = "INTER_STATE"
	Export        = "EXPORT"
	Import        = "IMPORT"
	IntraEU       = "INTRA_EU"
	ReverseCharge = "REVERSE_CHARGE"
)

// Supply describes who sells to whom.
type Supply struct {
	Purchase      bool
	HomeCountry   string
	HomeRegion    string
	PartyCountry  string
	PartyRegion   string
	PartyHasTaxID bool
	// PlaceRegion is where a sale is supplied; empty means the party's region.
	PlaceRegion   string
	ReverseCharge bool
}

// Treatment is how tax applies to a supply.
type Treatment struct {
	Type string
	// Zero charges no tax whatever the line's code says.
	Zero bool
	// Reverse makes the buyer account for the tax instead of the seller.
	Reverse bool
	// Components split the line's rate between tax accounts.
	Components []string
}

// Treat applies the place-of-supply rules of the home country.
func (p Pack) Treat(s Supply) Treatment {
	foreign := s.PartyCountry != "" && s.PartyCountry != s.HomeCountry
	t := Treatment{Type: Domestic, Reverse: s.ReverseCharge, Components: []string{"VAT"}}
	switch p.Regime {
	case "NONE":
		return Treatment{Type: Domestic, Zero: true}
	case "GST":
		t.Components = []string{"IGST"}
		place, seller := s.PlaceRegion, s.HomeRegion
		if s.Purchase {
			place, seller = s.HomeRegion, s.PartyRegion
		} else if place == "" {
			place = s.PartyRegion
		}
		switch {
		case foreign && s.Purchase:
			t.Type, t.Reverse = Import, true
		case foreign:
			t.Type, t.Zero = Export, true
		case seller != "" && place != "" && seller != place:
			t.Type = InterState
		default:
			t.Type = IntraState
			second := "SGST"
			if slices.ContainsFunc(p.Regions, func(r Region) bool { return r.Code == place && r.Union }) {
				second = "UTGST"
			}
			t.Components = []string{"CGST", second}
		}
	default: // VAT
		party, known := packs[s.PartyCountry]
		eu := foreign && p.EUMember && known && party.EUMember
		switch {
		case foreign && s.Purchase:
			t.Type, t.Reverse = Import, true
			if eu {
				t.Type = IntraEU
			}
		case eu && s.PartyHasTaxID:
			t.Type, t.Zero, t.Reverse = IntraEU, true, true
		case eu:
			// Consumers elsewhere in the EU are charged the home rate; OSS rates are not modelled.
			t.Type = IntraEU
		case foreign:
			t.Type, t.Zero = Export, true
		}
	}
	if t.Reverse && t.Type == Domestic {
		t.Type = ReverseCharge
	}
	return t
}

// Part is one tax component of a line.
type Part struct {
	Component string `json:"component"`
	RateBP    int64  `json:"rateBp"`
	Amount    int64  `json:"amount"`
}

// MulDiv is a*b/c rounded half away from zero.
func MulDiv(a, b, c int64) int64 {
	n := new(big.Int).Mul(big.NewInt(a), big.NewInt(b))
	half := big.NewInt(c / 2)
	if n.Sign() < 0 {
		half.Neg(half)
	}
	return n.Add(n, half).Quo(n, big.NewInt(c)).Int64()
}

// Split computes the tax on a net amount, component by component.
func (t Treatment) Split(net, rateBP int64) []Part {
	if t.Zero {
		rateBP = 0
	}
	out := []Part{}
	n := int64(len(t.Components))
	for _, c := range t.Components {
		out = append(out, Part{Component: c, RateBP: rateBP / n, Amount: MulDiv(net, rateBP, 10000*n)})
	}
	return out
}

// Due is the tax to withhold on a document of base minor units, given what the party was already
// billed and had withheld earlier in the same period.
func (w Withholding) Due(base, billed, withheld, rateBP, unit int64) int64 {
	total := billed + base
	over := w.PeriodThreshold > 0 && total > w.PeriodThreshold*unit
	single := w.SingleThreshold > 0 && base > w.SingleThreshold*unit
	var due int64
	switch {
	case w.PeriodThreshold == 0 && w.SingleThreshold == 0:
		due = MulDiv(base, rateBP, 10000)
	case w.Mode == "excess":
		if over {
			due = MulDiv(total-w.PeriodThreshold*unit, rateBP, 10000) - withheld
		}
	case over:
		// Catches up on earlier documents that stayed under the threshold.
		due = MulDiv(total, rateBP, 10000) - withheld
	case single:
		due = MulDiv(base, rateBP, 10000)
	}
	return max(0, min(due, base))
}
