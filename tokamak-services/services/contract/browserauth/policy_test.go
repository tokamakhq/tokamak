package browserauth

import "testing"

func TestPolicyExactOrigins(t *testing.T) {
	p, err := NewPolicy(true, []string{"https://app.example.com", "https://admin.example.com:8443"})
	if err != nil {
		t.Fatal(err)
	}
	for _, values := range [][]string{{"https://app.example.com"}, {"https://admin.example.com:8443"}} {
		if !p.Allows(values) {
			t.Fatalf("configured origin denied: %v", values)
		}
	}
	for _, values := range [][]string{nil, {""}, {"null"}, {"https://evil.example.com"}, {"https://app.example.com.evil"}, {"https://app.example.com/"}, {"https://app.example.com:443"}, {"HTTPS://app.example.com"}, {"https://app.example.com", "https://app.example.com"}, {"https://app.example.com,https://admin.example.com:8443"}, {" https://app.example.com"}} {
		if p.Allows(values) {
			t.Errorf("unsafe origin accepted: %v", values)
		}
	}
	var absent *Policy
	if !absent.Secure() || absent.Allows([]string{"https://app.example.com"}) {
		t.Fatal("nil policy must fail secure/closed")
	}
}

func TestPolicyRejectsInvalidConfiguredOrigins(t *testing.T) {
	for _, origin := range []string{"", "null", "*", "https://*.example.com", "ftp://app.example.com", "https://app.example.com/", "https://app.example.com/path", "https://user@app.example.com", "https://app.example.com?x=y", "https://app.example.com#fragment", "https://app.example.com:", "https://app.example.com:0", "https://app.example.com:65536", "https://app.example.com:abc", "https://bad_name.example.com", "https://-bad.example.com", "https://app.example.com.", "https://app.example.com,https://other.example.com", "https://app.example.com\\evil", "http://app.example.com", "http://localhost.evil", "https://app.example.com\n", "https://[app.example.com]", "https://::1:443"} {
		if _, err := NewPolicy(true, []string{origin}); err == nil {
			t.Errorf("invalid configured origin accepted: %q", origin)
		}
	}
	if _, err := NewPolicy(true, Origins("https://app.example.com,")); err == nil {
		t.Fatal("empty CSV entry accepted")
	}
}

func TestInsecurePolicyRequiresExplicitLocalHTTP(t *testing.T) {
	for _, origins := range [][]string{nil, {"https://localhost:3001"}, {"https://app.example.com"}, {"http://localhost:3001", "https://app.example.com"}, {"http://0.0.0.0:3001"}, {"http://192.0.2.1:3001"}} {
		if _, err := NewPolicy(false, origins); err == nil {
			t.Errorf("insecure nonlocal policy accepted: %v", origins)
		}
	}
	for _, origin := range []string{"http://localhost:3001", "http://127.0.0.1:3003", "http://[::1]:3001"} {
		p, err := NewPolicy(false, []string{origin})
		if err != nil || p.Secure() || !p.Allows([]string{origin}) {
			t.Fatalf("explicit local policy: %v", err)
		}
	}
	p, err := NewPolicy(true, nil)
	if err != nil || !p.Secure() {
		t.Fatal("secure must be the safe default with no browser origins")
	}
}
