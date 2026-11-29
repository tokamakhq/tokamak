package token

import (
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/golang-jwt/jwt/v5"
	"tokamak/auth/internal/domain/identity"
)

func TestPairExpirationMatchesSignedClaims(t *testing.T) {
	key := []byte(strings.Repeat("x", 32))
	issuer, err := NewIssuer(key, "test", time.Minute, 336*time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	pair, err := issuer.IssuePair(identity.User{ID: 7}, nil, 42)
	if err != nil {
		t.Fatal(err)
	}
	var issued int64
	for _, tc := range []struct {
		raw, purpose string
		expiry       time.Time
	}{{pair.AccessToken, "access", pair.ExpiresAt}, {pair.RefreshToken, "refresh", pair.RefreshExpiresAt}} {
		parsed, err := jwt.Parse(tc.raw, func(*jwt.Token) (any, error) { return key, nil }, jwt.WithValidMethods([]string{"HS256"}))
		if err != nil {
			t.Fatal(err)
		}
		claims := parsed.Claims.(jwt.MapClaims)
		exp, err := claims.GetExpirationTime()
		if err != nil || exp == nil || !exp.Equal(tc.expiry) {
			t.Fatal("internal expiry differs from signed expiry")
		}
		if claims["type"] != tc.purpose {
			t.Fatal("token purpose changed")
		}
		iat, _ := claims.GetIssuedAt()
		if issued != 0 && issued != iat.Unix() {
			t.Fatal("pair sampled different issuance clocks")
		}
		issued = iat.Unix()
	}
	encoded, err := json.Marshal(pair)
	if err != nil {
		t.Fatal(err)
	}
	var out map[string]any
	if err := json.Unmarshal(encoded, &out); err != nil {
		t.Fatal(err)
	}
	if len(out) != 4 || out["expires_in"] != float64(60) || out["token_type"] != "Bearer" {
		t.Fatal("pair public JSON changed")
	}
}
