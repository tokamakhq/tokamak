package usagelimits

import (
	"errors"
	"testing"

	"github.com/shopspring/decimal"
)

func TestWithWindowExtra(t *testing.T) {
	ten := decimal.NewFromInt(10)
	five := Window{ExtraCostUSD: decimal.NewFromInt(5)}
	fixed := Policy{WindowKind: WindowFixed, LimitUSD: &ten}
	if got := WithWindowExtra(fixed, five).LimitUSD; !got.Equal(decimal.NewFromInt(15)) {
		t.Fatalf("fixed: %s", got)
	}
	if !fixed.LimitUSD.Equal(ten) {
		t.Fatal("the stored policy must not change")
	}
	seven := 7
	rolling := Policy{WindowKind: WindowRolling, RollingDays: &seven, LimitUSD: &ten}
	if got := WithWindowExtra(rolling, five).LimitUSD; !got.Equal(ten) {
		t.Fatalf("rolling budgets are never extended: %s", got)
	}
	requestsOnly := Policy{WindowKind: WindowFixed}
	if WithWindowExtra(requestsOnly, five).LimitUSD != nil {
		t.Fatal("no USD limit to raise")
	}
}

func TestValidateExtension(t *testing.T) {
	ten := decimal.NewFromInt(10)
	policy := Policy{WindowKind: WindowCalendarMonth, LimitUSD: &ten}
	for _, tc := range []struct {
		amount string
		ok     bool
	}{{"5", true}, {"0.000001", true}, {"0", false}, {"-1", false}, {"0.0000001", false}, {"999990", false}} {
		err := ValidateExtension(policy, decimal.Zero, decimal.RequireFromString(tc.amount))
		if (err == nil) != tc.ok {
			t.Errorf("%s: %v", tc.amount, err)
		}
	}
	if err := ValidateExtension(Policy{WindowKind: WindowFixed}, decimal.Zero, ten); !errors.Is(err, ErrWindowNotExtendable) {
		t.Fatalf("requests-only budget: %v", err)
	}
}

func TestNormalizeNote(t *testing.T) {
	blank := "   "
	if got, err := normalizeNote(&blank); err != nil || got != nil {
		t.Fatalf("blank: %v %v", got, err)
	}
	long := string(make([]rune, MaxAdjustmentNoteRunes+1))
	if _, err := normalizeNote(&long); !errors.Is(err, ErrAdjustmentNoteLength) {
		t.Fatalf("long: %v", err)
	}
}
