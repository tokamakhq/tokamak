package guardrail

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"fmt"

	"strings"
)

// Cloaker turns a real value into a format-valid stand-in from a range
// reserved for testing or documentation, deterministically per organization:
// the same value always gets the same stand-in, across turns and replicas, so
// no mapping is ever stored. Each request rebuilds its reverse map from the
// real values in that request — the client re-sends its history, and the
// history holds the values Tokamak restored on the previous turn.
type Cloaker struct {
	key []byte
}

// NewCloaker derives the organization's key from the platform secret, the
// organization id and the key version (rotation bumps the version).
func NewCloaker(platformSecret []byte, orgID uint, version int) *Cloaker {
	if len(platformSecret) == 0 {
		return nil
	}
	mac := hmac.New(sha256.New, platformSecret)
	fmt.Fprintf(mac, "tokamak-guardrail-cloak|%d|%d", orgID, version)
	return &Cloaker{key: mac.Sum(nil)}
}

func (c *Cloaker) digest(entity, value string) []byte {
	mac := hmac.New(sha256.New, c.key)
	mac.Write([]byte(entity))
	mac.Write([]byte{0})
	mac.Write([]byte(normalizeForCloak(entity, value)))
	return mac.Sum(nil)
}

func normalizeForCloak(entity, value string) string {
	switch entity {
	case "email":
		return strings.ToLower(value)
	case "credit_card", "phone", "us_phone", "sg_phone":
		return onlyDigits(value)
	case "iban":
		return strings.ToUpper(strings.ReplaceAll(value, " ", ""))
	}
	return value
}

// StandIn returns the stand-in for value, or false when the entity has no
// generator (the caller then masks it).
func (c *Cloaker) StandIn(entity, value string) (string, bool) {
	if c == nil {
		return "", false
	}
	d := c.digest(entity, value)
	switch entity {
	case "email":
		return "u" + hex.EncodeToString(d[:4])[:7] + "@example.com", true
	case "phone", "us_phone", "sg_phone":
		// NANP 555-0100..0199 is reserved for fiction.
		return fmt.Sprintf("+1 555-01%02d", int(d[0])%100), true
	case "credit_card":
		return cloakCard(value, d), true
	case "iban":
		return cloakIBAN(value, d), true
	case "ip_address":
		if strings.Contains(value, ":") {
			return fmt.Sprintf("2001:db8::%x", binary.BigEndian.Uint16(d[:2])), true
		}
		nets := []string{"192.0.2", "198.51.100", "203.0.113"}
		return fmt.Sprintf("%s.%d", nets[int(d[0])%3], 1+int(d[1])%254), true
	}
	return "", false
}

// cloakCard keeps the network's first digit, the length and the grouping, and
// fills the rest from the digest with a valid Luhn check digit.
func cloakCard(value string, d []byte) string {
	digits := onlyDigits(value)
	n := len(digits)
	out := make([]byte, n)
	out[0] = digits[0]
	for i := 1; i < n-1; i++ {
		out[i] = '0' + d[i%len(d)]%10
	}
	out[n-1] = '0'
	for c := byte('0'); c <= '9'; c++ {
		out[n-1] = c
		if luhnValid(string(out)) {
			break
		}
	}
	return regroup(value, string(out))
}

// cloakIBAN keeps the country and length with recomputed check digits.
func cloakIBAN(value string, d []byte) string {
	c := strings.ToUpper(strings.ReplaceAll(value, " ", ""))
	country := c[:2]
	bban := make([]byte, len(c)-4)
	for i := range bban {
		bban[i] = '0' + d[i%len(d)]%10
	}
	rem := ibanMod97(string(bban) + country + "00")
	check := 98 - rem
	out := country + fmt.Sprintf("%02d", check) + string(bban)
	return regroup(value, out)
}

// regroup lays digits/characters of compact over the separators of original.
func regroup(original, compact string) string {
	var b strings.Builder
	j := 0
	for i := 0; i < len(original) && j < len(compact); i++ {
		ch := original[i]
		if ch == ' ' || ch == '-' {
			b.WriteByte(ch)
			continue
		}
		b.WriteByte(compact[j])
		j++
	}
	b.WriteString(compact[j:])
	return b.String()
}
