package rules

import "testing"

func TestIndiaPlaceOfSupply(t *testing.T) {
	p, _ := Lookup("IN", Override{})
	for _, c := range []struct {
		supply Supply
		kind   string
		parts  []Part
	}{
		{Supply{HomeCountry: "IN", HomeRegion: "29", PartyCountry: "IN", PartyRegion: "29"}, IntraState, []Part{{"CGST", 900, 9000}, {"SGST", 900, 9000}}},
		{Supply{HomeCountry: "IN", HomeRegion: "29", PartyCountry: "IN", PartyRegion: "27"}, InterState, []Part{{"IGST", 1800, 18000}}},
		{Supply{HomeCountry: "IN", HomeRegion: "04", PartyCountry: "IN", PartyRegion: "04"}, IntraState, []Part{{"CGST", 900, 9000}, {"UTGST", 900, 9000}}},
		{Supply{HomeCountry: "IN", HomeRegion: "29", PartyCountry: "US"}, Export, []Part{{"IGST", 0, 0}}},
	} {
		got := p.Treat(c.supply)
		parts := got.Split(100000, 1800)
		if got.Type != c.kind || len(parts) != len(c.parts) {
			t.Fatalf("%+v: %+v %+v", c.supply, got, parts)
		}
		for i := range parts {
			if parts[i] != c.parts[i] {
				t.Fatalf("%+v: %+v, want %+v", c.supply, parts, c.parts)
			}
		}
	}
}

func TestVAT(t *testing.T) {
	de, _ := Lookup("DE", Override{})
	b2b := de.Treat(Supply{HomeCountry: "DE", PartyCountry: "FR", PartyHasTaxID: true})
	if !b2b.Zero || !b2b.Reverse || b2b.Type != IntraEU {
		t.Fatalf("%+v", b2b)
	}
	if in := de.Treat(Supply{Purchase: true, HomeCountry: "DE", PartyCountry: "US"}); !in.Reverse || in.Zero || in.Type != Import {
		t.Fatalf("%+v", in)
	}
}

func TestWithholding(t *testing.T) {
	p, _ := Lookup("IN", Override{})
	w := p.Withholding[1] // contractor, 30 000 single, 100 000 a year
	const unit, bp = 100, 200
	for _, c := range []struct{ base, billed, withheld, want int64 }{
		{2000000, 0, 0, 0},                 // 20 000: under both
		{4000000, 0, 0, 80000},             // 40 000: over the single limit
		{3000000, 9000000, 0, 240000},      // crosses 100 000: 2% of 120 000
		{1000000, 12000000, 240000, 20000}, // after crossing
	} {
		if got := w.Due(c.base, c.billed, c.withheld, bp, unit); got != c.want {
			t.Errorf("%+v: %d", c, got)
		}
	}
}

func TestIdentifiers(t *testing.T) {
	p, _ := Lookup("IN", Override{})
	if !p.ValidTaxID("27AAPFU0939F1ZV") || p.ValidTaxID("27AAPFU0939F1ZX") {
		t.Error("GSTIN check digit")
	}
	if !ValidIBAN("GB82WEST12345698765432") || ValidIBAN("GB82WEST12345698765433") {
		t.Error("IBAN check digits")
	}
}
