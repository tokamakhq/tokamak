package orgdomain

import (
	"fmt"
	"net"
	"strings"
)

// publicProviders are consumer mailbox domains. Nobody can prove control of
// them, and claiming one would sweep strangers into an organization, so they
// are refused before any DNS check.
var publicProviders = map[string]struct{}{}

func init() {
	for _, d := range strings.Fields(`
		gmail.com googlemail.com outlook.com hotmail.com hotmail.co.uk live.com msn.com
		yahoo.com yahoo.co.uk yahoo.co.jp ymail.com rocketmail.com icloud.com me.com mac.com
		aol.com proton.me protonmail.com protonmail.ch pm.me gmx.com gmx.net gmx.de mail.com
		yandex.com yandex.ru ya.ru zoho.com zohomail.com qq.com 163.com 126.com sina.com
		fastmail.com hey.com tutanota.com tuta.io mail.ru web.de naver.com daum.net
		comcast.net verizon.net att.net sbcglobal.net orange.fr free.fr laposte.net
		libero.it t-online.de seznam.cz rediffmail.com hushmail.com duck.com`) {
		publicProviders[d] = struct{}{}
	}
}

// IsPublicProvider reports whether domain is a consumer mailbox provider.
func IsPublicProvider(domain string) bool {
	_, ok := publicProviders[domain]
	return ok
}

// Normalize lower-cases and validates a domain the way it is stored: no
// scheme, no '@', no trailing dot, at least two labels, LDH labels of at most
// 63 characters, at most 253 in total, and not an IP address. An address such
// as "ops@acme.com" is accepted and reduced to its domain, because that is
// what people paste.
func Normalize(raw string) (string, error) {
	d := strings.ToLower(strings.TrimSpace(raw))
	if at := strings.LastIndex(d, "@"); at >= 0 {
		d = d[at+1:]
	}
	d = strings.TrimSuffix(d, ".")
	if d == "" {
		return "", fmt.Errorf("%w: enter a domain such as example.com", ErrInvalid)
	}
	if len(d) > 253 {
		return "", fmt.Errorf("%w: %q is longer than 253 characters", ErrInvalid, d)
	}
	if net.ParseIP(d) != nil {
		return "", fmt.Errorf("%w: %q is an IP address", ErrInvalid, d)
	}
	labels := strings.Split(d, ".")
	if len(labels) < 2 {
		return "", fmt.Errorf("%w: %q needs a top-level domain", ErrInvalid, d)
	}
	for _, label := range labels {
		if !validLabel(label) {
			return "", fmt.Errorf("%w: %q is not a valid domain name", ErrInvalid, d)
		}
	}
	return d, nil
}

func validLabel(label string) bool {
	if label == "" || len(label) > 63 || label[0] == '-' || label[len(label)-1] == '-' {
		return false
	}
	for _, r := range label {
		if (r < 'a' || r > 'z') && (r < '0' || r > '9') && r != '-' {
			return false
		}
	}
	return true
}
