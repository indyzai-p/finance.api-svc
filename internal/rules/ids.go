package rules

import (
	"math/big"
	"regexp"
	"strings"
)

const gstinChars = "0123456789ABCDEFGHIJKLMNOPQRSTUVWXYZ"

// gstinCheck is the last character of an Indian GSTIN.
func gstinCheck(first14 string) byte {
	sum := 0
	for i, c := range first14 {
		v := strings.IndexRune(gstinChars, c) * (1 + i%2)
		sum += v/36 + v%36
	}
	return gstinChars[(36-sum%36)%36]
}

// NormalizeID upper-cases an identifier and removes spacing.
func NormalizeID(id string) string {
	return strings.ToUpper(strings.NewReplacer(" ", "", "-", "", ".", "").Replace(id))
}

// ValidTaxID checks a normalized tax registration number against the pack's form.
func (p Pack) ValidTaxID(id string) bool {
	if id == "" || p.TaxIDPattern == "" {
		return len(id) <= 30
	}
	if ok, _ := regexp.MatchString(p.TaxIDPattern, id); !ok {
		return false
	}
	return p.Country != "IN" || gstinCheck(id[:14]) == id[14]
}

var ibanForm = regexp.MustCompile(`^[A-Z]{2}[0-9]{2}[A-Z0-9]{11,30}$`)

// ValidIBAN checks the ISO 13616 mod 97 digits.
func ValidIBAN(iban string) bool {
	if !ibanForm.MatchString(iban) {
		return false
	}
	var digits strings.Builder
	for _, c := range iban[4:] + iban[:4] {
		digits.WriteString(big.NewInt(int64(strings.IndexRune(gstinChars, c))).String())
	}
	n, ok := new(big.Int).SetString(digits.String(), 10)
	return ok && n.Mod(n, big.NewInt(97)).Int64() == 1
}
