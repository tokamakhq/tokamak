package guardrail

import (
	"crypto/sha256"
	"math/big"
	"net"
	"regexp"
	"strings"
)

// EntityInfo describes a built-in PII entity for the catalog the UI reads.
type EntityInfo struct {
	Key          string `json:"key"`
	Label        string `json:"label"`
	Check        string `json:"check"`
	Cloakable    bool   `json:"cloakable"`
	NeedsContext bool   `json:"needs_context"`
	Tag          string `json:"tag"`
}

// entityCatalog is the built-in PII set. Every entity is validated beyond its
// shape (checksum, range or context), so a bare digit run does not fire.
var entityCatalog = map[string]EntityInfo{
	"email":          {Label: "Email", Check: "pattern + TLD", Cloakable: true, Tag: "[EMAIL]"},
	"phone":          {Label: "Phone (international)", Check: "+country code, 8-15 digits", Cloakable: true, Tag: "[PHONE]"},
	"us_phone":       {Label: "US phone", Check: "(NNN) NNN-NNNN", Cloakable: true, Tag: "[PHONE]"},
	"sg_phone":       {Label: "Singapore phone", Check: "+65, or a context word for 8 local digits", Cloakable: true, Tag: "[PHONE]"},
	"credit_card":    {Label: "Card number", Check: "Luhn + IIN", Cloakable: true, Tag: "[CREDIT_CARD]"},
	"iban":           {Label: "IBAN", Check: "mod-97 + country length", Cloakable: true, Tag: "[IBAN]"},
	"us_ssn":         {Label: "US SSN", Check: "issuance ranges", Tag: "[US_SSN]"},
	"us_itin":        {Label: "US ITIN", Check: "9XX + group ranges", Tag: "[US_ITIN]"},
	"us_aba_routing": {Label: "US bank routing number", Check: "ABA checksum + context", NeedsContext: true, Tag: "[US_ABA_ROUTING]"},
	"uk_nino":        {Label: "UK National Insurance number", Check: "prefix and suffix rules", Tag: "[UK_NINO]"},
	"uk_nhs":         {Label: "UK NHS number", Check: "mod-11 + context", NeedsContext: true, Tag: "[UK_NHS]"},
	"es_nif":         {Label: "Spain DNI / NIE", Check: "mod-23 check letter", Tag: "[ES_NIF]"},
	"fr_insee":       {Label: "France social security number (NIR)", Check: "97 key; unspaced needs context", Tag: "[FR_INSEE]"},
	"it_fiscal_code": {Label: "Italy codice fiscale", Check: "check character", Tag: "[IT_FISCAL_CODE]"},
	"sg_nric":        {Label: "Singapore NRIC / FIN", Check: "check letter", Tag: "[SG_NRIC]"},
	"ip_address":     {Label: "IP address", Check: "public ranges only", Cloakable: true, Tag: "[IP_ADDRESS]"},
	"mac_address":    {Label: "MAC address", Check: "pattern", Tag: "[MAC_ADDRESS]"},
	"crypto_wallet":  {Label: "Bitcoin address", Check: "base58check", Tag: "[CRYPTO_WALLET]"},
}

// EntityCatalog returns the built-in entities in display order.
func EntityCatalog() []EntityInfo {
	order := []string{"email", "phone", "us_phone", "sg_phone", "credit_card", "iban", "us_ssn", "us_itin",
		"us_aba_routing", "uk_nino", "uk_nhs", "es_nif", "fr_insee", "it_fiscal_code", "sg_nric",
		"ip_address", "mac_address", "crypto_wallet"}
	out := make([]EntityInfo, 0, len(order))
	for _, k := range order {
		e := entityCatalog[k]
		e.Key = k
		out = append(out, e)
	}
	return out
}

func entityTag(entity string) string {
	if e, ok := entityCatalog[entity]; ok {
		return e.Tag
	}
	return "[" + strings.ToUpper(entity) + "]"
}

// hit is one detector finding inside one text.
type hit struct {
	start, end int
	entity     string // pii entity, secret rule id, keyword, …
	score      float64
	ruleType   RuleType
}

var (
	reEmail    = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._%+-]{0,63}@[A-Za-z0-9](?:[A-Za-z0-9-]{0,62}[A-Za-z0-9])?(?:\.[A-Za-z0-9](?:[A-Za-z0-9-]{0,62}[A-Za-z0-9])?)*\.[A-Za-z]{2,24}$`)
	reMACExact = regexp.MustCompile(`^(?:[0-9A-Fa-f]{2}:){5}[0-9A-Fa-f]{2}$|^(?:[0-9A-Fa-f]{2}-){5}[0-9A-Fa-f]{2}$`)
	reBTC      = regexp.MustCompile(`\b[13][a-km-zA-HJ-NP-Z1-9]{25,34}\b`)
	reUSPhone  = regexp.MustCompile(`^(?:\+?1[ .-]?)?(?:\(\d{3}\)\s?|\d{3}[.-])\d{3}[.-]\d{4}$`)
	reSSN      = regexp.MustCompile(`^(\d{3})-(\d{2})-(\d{4})$`)
)

var fileExtensionTLDs = map[string]bool{"png": true, "jpg": true, "jpeg": true, "gif": true, "svg": true, "webp": true,
	"js": true, "ts": true, "css": true, "map": true, "json": true, "py": true, "go": true, "rs": true, "md": true,
	// private names, never a mailbox on the internet
	"internal": true, "local": true, "localhost": true, "lan": true, "corp": true, "home": true}

// Context words: a match within contextWindow bytes after one of these gains
// contextBoost (Presidio's model: base score + 0.35).
const (
	contextWindow = 48
	contextBoost  = 0.35
)

var contextWords = map[string][]string{
	"phone":          {"phone", "tel", "mobile", "cell", "call", "whatsapp"},
	"us_phone":       {"phone", "tel", "mobile", "cell", "call"},
	"sg_phone":       {"phone", "tel", "mobile", "cell", "call", "handphone", "whatsapp", "contact"},
	"credit_card":    {"card", "visa", "mastercard", "amex", "credit", "debit", "pan"},
	"us_ssn":         {"ssn", "social security", "ss#", "ss #"},
	"us_itin":        {"itin", "taxpayer", "tax id"},
	"us_aba_routing": {"routing", "aba ", "aba:", "aba#", "rtn"},
	"uk_nino":        {"national insurance", "nino", "ni number", "ni no"},
	"uk_nhs":         {"nhs", "health service", "patient number", "patient id"},
	"es_nif":         {"dni", "nie", "nif", "documento"},
	"fr_insee":       {"insee", "nir", "sécurité sociale", "securite sociale", "sécu", "social security", "carte vitale"},
	"it_fiscal_code": {"codice fiscale", "fiscal code", "tax code"},
	"sg_nric":        {"nric", "fin no", "fin:", "ic no", "identity card"},
	"iban":           {"iban", "bank", "account"},
}

func hasContext(lowerText string, start int, entity string) bool {
	words := contextWords[entity]
	if len(words) == 0 {
		return false
	}
	from := start - contextWindow
	if from < 0 {
		from = 0
	}
	window := lowerText[from:start]
	for _, w := range words {
		if strings.Contains(window, w) {
			return true
		}
	}
	return false
}

// detectPII runs the enabled built-in entities over text. Nothing here runs a
// regular expression over the whole text: cheap byte anchors ('@', digit runs,
// ':' between hex digits, an upper-case pair before two digits) select small
// windows, and only those are matched and validated.
func detectPII(text, lower string, enabled map[string]bool) []hit {
	var hits []hit
	add := func(s, e int, entity string, score float64) {
		if hasContext(lower, s, entity) {
			score += contextBoost
		}
		if score > 1 {
			score = 1
		}
		hits = append(hits, hit{start: s, end: e, entity: entity, score: score, ruleType: RulePII})
	}
	if enabled["email"] {
		for _, c := range emailCandidates(text) {
			v := text[c[0]:c[1]]
			tld := strings.ToLower(v[strings.LastIndexByte(v, '.')+1:])
			if fileExtensionTLDs[tld] || !reEmail.MatchString(v) {
				continue
			}
			add(c[0], c[1], "email", 0.9)
		}
	}
	if enabled["iban"] {
		for _, p := range ibanAnchors(text) {
			end := minInt(len(text), p+46)
			if m := reIBANPrefix.FindStringIndex(text[p:end]); m != nil && validIBAN(text[p+m[0]:p+m[1]]) {
				add(p+m[0], p+m[1], "iban", 0.95)
			}
		}
	}
	if anyEnabled(enabled, alnumEntities...) {
		scanAlnumIDs(text, func(s, e int) {
			if entity, score, ok := classifyAlnum(text[s:e], enabled); ok {
				add(s, e, entity, score)
			}
		})
	}
	digitEntities := anyEnabled(enabled, digitEntityKeys...)
	wantIP := enabled["ip_address"]
	if digitEntities || wantIP {
		scanDigitRuns(text, func(s, e int, dotted bool) {
			cand := text[s:e]
			if wantIP && dotted {
				if m := reIPv4Exact.FindStringIndex(cand); m != nil {
					if ipv4Acceptable(text, lower, s+m[0], s+m[1]) {
						add(s+m[0], s+m[1], "ip_address", 0.75)
					}
					return
				}
			}
			if !digitEntities {
				return
			}
			ctx := func(entity string) bool { return hasContext(lower, s, entity) }
			if entity, score, ok := classifyDigits(cand, enabled, ctx); ok {
				add(s, e, entity, score)
			}
		})
	}
	if wantIP || enabled["mac_address"] {
		for _, c := range hexColonRuns(text) {
			v := text[c[0]:c[1]]
			if enabled["mac_address"] && len(v) == 17 && reMACExact.MatchString(v) {
				add(c[0], c[1], "mac_address", 0.8)
				continue
			}
			if wantIP && strings.Count(v, ":") >= 3 {
				if ip := net.ParseIP(v); ip != nil && ip.To4() == nil && publicIP(ip) {
					add(c[0], c[1], "ip_address", 0.75)
				}
			}
		}
	}
	if enabled["crypto_wallet"] {
		for _, m := range windowedFind(reBTC, text, btcAnchors(text), 1, 36) {
			if validBase58Check(text[m[0]:m[1]]) {
				add(m[0], m[1], "crypto_wallet", 0.85)
			}
		}
	}
	return dedupeHits(hits)
}

var (
	reIBANPrefix = regexp.MustCompile(`^[A-Z]{2}\d{2}(?:[ ]?[A-Z0-9]){11,30}\b`)
	reIPv4Exact  = regexp.MustCompile(`^(?:\d{1,3}\.){3}\d{1,3}$`)
	reVersionCue = regexp.MustCompile(`(?i)(?:\bversion|\bver|\bbuild|\brelease|\bv)[\s:=@]*$`)
)

func ipv4Acceptable(text, lower string, s, e int) bool {
	if s > 0 && (text[s-1] == '.' || text[s-1] == 'v' || text[s-1] == 'V') {
		return false
	}
	if e < len(text) && text[e] == '.' && e+1 < len(text) && text[e+1] >= '0' && text[e+1] <= '9' {
		return false
	}
	if reVersionCue.MatchString(lower[maxInt(0, s-24):s]) {
		return false
	}
	ip := net.ParseIP(text[s:e])
	return ip != nil && publicIP(ip)
}

func isEmailLocal(c byte) bool {
	return c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9' || c == '.' || c == '_' || c == '%' || c == '+' || c == '-'
}

func isDomainByte(c byte) bool {
	return c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9' || c == '.' || c == '-'
}

// emailCandidates expands each '@' to the longest local@domain around it.
func emailCandidates(text string) [][2]int {
	var out [][2]int
	for _, p := range anchorsOf(text, '@') {
		l := p
		for l > 0 && p-l < 64 && isEmailLocal(text[l-1]) {
			l--
		}
		for l < p && (text[l] < 'a' || text[l] > 'z') && (text[l] < 'A' || text[l] > 'Z') && (text[l] < '0' || text[l] > '9') {
			l++
		}
		r := p + 1
		for r < len(text) && r-p < 256 && isDomainByte(text[r]) {
			r++
		}
		for r > p+1 && (text[r-1] == '.' || text[r-1] == '-') {
			r--
		}
		// URL credentials (scheme://user:pass@host) are not an address.
		if l > 0 && (text[l-1] == ':' || text[l-1] == '/') {
			continue
		}
		if l < p && r > p+3 {
			out = append(out, [2]int{l, r})
		}
	}
	return out
}

func isHexOrColon(c byte) bool {
	return c >= '0' && c <= '9' || c >= 'a' && c <= 'f' || c >= 'A' && c <= 'F' || c == ':' || c == '-' || c == '.'
}

// hexColonRuns are maximal runs of hex digits and separators that contain a
// ':' or '-' and stand alone as a word (IPv6 / MAC candidates).
func hexColonRuns(text string) [][2]int {
	var out [][2]int
	for i := 0; i < len(text); {
		j := strings.IndexAny(text[i:], ":-")
		if j < 0 {
			break
		}
		p := i + j
		l, r := p, p
		for l > 0 && isHexOrColon(text[l-1]) {
			l--
		}
		for r < len(text) && isHexOrColon(text[r]) {
			r++
		}
		i = r + 1
		for l < r && (text[l] == '-' || text[l] == '.') {
			l++
		}
		for r > l && (text[r-1] == '-' || text[r-1] == '.') {
			r--
		}
		if r-l < 7 || (l > 0 && isWordByte(text[l-1]) && text[l-1] != '-') || (r < len(text) && isWordByte(text[r]) && text[r] != '-') {
			continue
		}
		out = append(out, [2]int{l, r})
	}
	return out
}

// anchorsOf returns the offsets of every occurrence of c.
func anchorsOf(text string, c byte) []int {
	var out []int
	for i := 0; i < len(text); {
		j := strings.IndexByte(text[i:], c)
		if j < 0 {
			break
		}
		out = append(out, i+j)
		i += j + 1
	}
	return out
}

func ibanAnchors(text string) []int {
	var out []int
	for i := 0; i+4 <= len(text); i++ {
		c := text[i]
		if c < 'A' || c > 'Z' || (i > 0 && isWordByte(text[i-1])) {
			continue
		}
		if text[i+1] >= 'A' && text[i+1] <= 'Z' && text[i+2] >= '0' && text[i+2] <= '9' && text[i+3] >= '0' && text[i+3] <= '9' {
			out = append(out, i)
		}
	}
	return out
}

func btcAnchors(text string) []int {
	var out []int
	for i := 0; i < len(text); i++ {
		if (text[i] == '1' || text[i] == '3') && (i == 0 || !isWordByte(text[i-1])) && i+26 <= len(text) {
			out = append(out, i)
		}
	}
	return out
}

// windowedFind runs re over merged windows around anchors and returns
// absolute, de-duplicated match spans.
func windowedFind(re *regexp.Regexp, text string, anchors []int, before, after int) [][]int {
	if len(anchors) == 0 {
		return nil
	}
	var out [][]int
	seen := map[[2]int]bool{}
	run := func(from, to int) {
		for _, m := range re.FindAllStringIndex(text[from:to], -1) {
			k := [2]int{from + m[0], from + m[1]}
			if !seen[k] {
				seen[k] = true
				out = append(out, []int{k[0], k[1]})
			}
		}
	}
	curFrom, curTo := -1, -1
	for _, p := range anchors {
		from := maxInt(0, p-before)
		for i := 0; i < 64 && from > 0 && isWordByte(text[from-1]); i++ {
			from--
		}
		from = clampUTF8(text, from)
		to := clampUTF8End(text, minInt(len(text), p+after))
		if curTo >= 0 && from <= curTo && to-curFrom <= maxMergedWindow {
			if to > curTo {
				curTo = to
			}
			continue
		}
		if curTo >= 0 {
			run(curFrom, curTo)
		}
		curFrom, curTo = from, to
	}
	if curTo >= 0 {
		run(curFrom, curTo)
	}
	return out
}

// scanDigitRuns finds candidate runs of digits with phone/card separators
// (space - . ( )) and an optional leading +, of at least 7 digits, without a
// regular expression. dotted reports a run containing '.' (IPv4 candidate,
// which may be shorter).
func scanDigitRuns(text string, fn func(start, end int, dotted bool)) {
	n := len(text)
	for i := 0; i < n; i++ {
		c := text[i]
		startOK := c >= '0' && c <= '9' ||
			(c == '+' || c == '(') && i+1 < n && text[i+1] >= '0' && text[i+1] <= '9'
		if !startOK || (i > 0 && (isWordByte(text[i-1]) || text[i-1] == '.')) {
			continue
		}
		j, digits, lastDigit, dotted := i, 0, -1, false
		if c == '+' || c == '(' {
			j++
		}
		for j < n && j-i < 40 {
			ch := text[j]
			switch {
			case ch >= '0' && ch <= '9':
				digits++
				lastDigit = j
			case ch == ' ' || ch == '-' || ch == '(' || ch == ')':
				if j+1 < n && (text[j+1] == ' ' || text[j+1] == '\n') {
					goto end
				}
			case ch == '.':
				dotted = true
			default:
				goto end
			}
			j++
		}
	end:
		if lastDigit < 0 {
			continue
		}
		end := lastDigit + 1
		if end < n && isWordByte(text[end]) {
			i = end
			continue
		}
		start := i
		if c == '(' && strings.IndexByte(text[i:end], ')') < 0 {
			start = i + 1 // an unpaired "(" is punctuation around the number, not part of it
		}
		if digits >= 7 || (dotted && digits >= 4) {
			fn(start, end, dotted)
		}
		i = end
	}
}

func anyEnabled(enabled map[string]bool, keys ...string) bool {
	for _, k := range keys {
		if enabled[k] {
			return true
		}
	}
	return false
}

// classifyDigits decides which digit entity a candidate run is, if any. Each
// candidate maps to at most one entity, tried from most to least specific.
func classifyDigits(cand string, enabled map[string]bool, ctx func(entity string) bool) (string, float64, bool) {
	digits := onlyDigits(cand)
	n := len(digits)
	plus := strings.HasPrefix(cand, "+")
	seps := strings.Map(func(r rune) rune {
		if r >= '0' && r <= '9' || r == '+' {
			return -1
		}
		return r
	}, cand)
	// card: 13-19 digits, separators only spaces or dashes
	if enabled["credit_card"] && n >= 13 && n <= 19 && !plus && strings.Trim(seps, " -") == "" &&
		luhnValid(digits) && knownIIN(digits) {
		return "credit_card", 0.95, true
	}
	if enabled["us_ssn"] {
		if sm := reSSN.FindStringSubmatch(cand); sm != nil && validSSN(sm[1], sm[2], sm[3]) {
			return "us_ssn", 0.6, true
		}
		if n == 9 && cand == digits && ctx("us_ssn") && validSSN(digits[:3], digits[3:5], digits[5:]) {
			return "us_ssn", 0.3, true // + context boost
		}
	}
	if entity, score, ok := classifyNationalDigits(cand, digits, plus, enabled, ctx); ok {
		return entity, score, true
	}
	if enabled["us_phone"] && reUSPhone.MatchString(cand) {
		return "us_phone", 0.6, true
	}
	if enabled["phone"] && plus && n >= 8 && n <= 15 && !strings.Contains(cand, "..") {
		return "phone", 0.75, true
	}
	return "", 0, false
}

func onlyDigits(s string) string {
	b := make([]byte, 0, len(s))
	for i := 0; i < len(s); i++ {
		if s[i] >= '0' && s[i] <= '9' {
			b = append(b, s[i])
		}
	}
	return string(b)
}

func luhnValid(digits string) bool {
	sum, double := 0, false
	for i := len(digits) - 1; i >= 0; i-- {
		d := int(digits[i] - '0')
		if double {
			d *= 2
			if d > 9 {
				d -= 9
			}
		}
		sum += d
		double = !double
	}
	return len(digits) > 1 && sum%10 == 0
}

// knownIIN reports whether a PAN starts with a known network's issuer range.
func knownIIN(d string) bool {
	p2 := atoi(d[:2])
	p3 := atoi(d[:3])
	p4 := atoi(d[:4])
	switch {
	case d[0] == '4': // Visa
		return true
	case p2 >= 51 && p2 <= 55, p4 >= 2221 && p4 <= 2720: // Mastercard
		return true
	case p2 == 34 || p2 == 37: // Amex
		return true
	case p4 == 6011, p3 >= 644 && p3 <= 649, p2 == 65: // Discover
		return true
	case p4 >= 3528 && p4 <= 3589: // JCB
		return true
	case p3 >= 300 && p3 <= 305, p2 == 36, p2 == 38, p2 == 39: // Diners
		return true
	case p2 == 62: // UnionPay
		return true
	case p4 >= 2200 && p4 <= 2204: // Mir
		return true
	}
	return false
}

func atoi(s string) int {
	n := 0
	for i := 0; i < len(s); i++ {
		n = n*10 + int(s[i]-'0')
	}
	return n
}

func validSSN(area, group, serial string) bool {
	a := atoi(area)
	if a == 0 || a == 666 || a >= 900 || atoi(group) == 0 || atoi(serial) == 0 {
		return false
	}
	all := area + group + serial
	return strings.Count(all, all[:1]) != len(all) && all != "123456789"
}

// ibanLengths is the registry length per country (SWIFT IBAN registry).
var ibanLengths = map[string]int{"AD": 24, "AE": 23, "AL": 28, "AT": 20, "AZ": 28, "BA": 20, "BE": 16, "BG": 22,
	"BH": 22, "BR": 29, "CH": 21, "CR": 22, "CY": 28, "CZ": 24, "DE": 22, "DK": 18, "DO": 28, "EE": 20, "EG": 29,
	"ES": 24, "FI": 18, "FO": 18, "FR": 27, "GB": 22, "GE": 22, "GI": 23, "GL": 18, "GR": 27, "GT": 28, "HR": 21,
	"HU": 28, "IE": 22, "IL": 23, "IQ": 23, "IS": 26, "IT": 27, "JO": 30, "KW": 30, "KZ": 20, "LB": 28, "LC": 32,
	"LI": 21, "LT": 20, "LU": 20, "LV": 21, "MC": 27, "MD": 24, "ME": 22, "MK": 19, "MR": 27, "MT": 31, "MU": 30,
	"NL": 18, "NO": 15, "PK": 24, "PL": 28, "PS": 29, "PT": 25, "QA": 29, "RO": 24, "RS": 22, "SA": 24, "SC": 31,
	"SE": 24, "SI": 19, "SK": 24, "SM": 27, "TN": 24, "TR": 26, "UA": 29, "VA": 22, "VG": 24, "XK": 20}

func validIBAN(s string) bool {
	c := strings.ReplaceAll(s, " ", "")
	if want, ok := ibanLengths[c[:2]]; !ok || len(c) != want {
		return false
	}
	return ibanMod97(c[4:]+c[:4]) == 1
}

func ibanMod97(s string) int {
	rem := 0
	for i := 0; i < len(s); i++ {
		ch := s[i]
		var v int
		switch {
		case ch >= '0' && ch <= '9':
			v = int(ch - '0')
			rem = (rem*10 + v) % 97
		case ch >= 'A' && ch <= 'Z':
			v = int(ch-'A') + 10
			rem = (rem*100 + v) % 97
		default:
			return -1
		}
	}
	return rem
}

func publicIP(ip net.IP) bool {
	if ip.IsLoopback() || ip.IsPrivate() || ip.IsUnspecified() || ip.IsLinkLocalUnicast() ||
		ip.IsLinkLocalMulticast() || ip.IsMulticast() || ip.IsInterfaceLocalMulticast() {
		return false
	}
	for _, cidr := range docRanges {
		if cidr.Contains(ip) {
			return false
		}
	}
	if v4 := ip.To4(); v4 != nil && (v4[0] == 0 || v4[0] >= 240) {
		return false
	}
	return true
}

var docRanges = func() []*net.IPNet {
	var out []*net.IPNet
	for _, c := range []string{"192.0.2.0/24", "198.51.100.0/24", "203.0.113.0/24", "2001:db8::/32", "100.64.0.0/10"} {
		_, n, _ := net.ParseCIDR(c)
		out = append(out, n)
	}
	return out
}()

const base58Alphabet = "123456789ABCDEFGHJKLMNPQRSTUVWXYZabcdefghijkmnopqrstuvwxyz"

func validBase58Check(s string) bool {
	n := new(big.Int)
	radix := big.NewInt(58)
	for i := 0; i < len(s); i++ {
		idx := strings.IndexByte(base58Alphabet, s[i])
		if idx < 0 {
			return false
		}
		n.Mul(n, radix)
		n.Add(n, big.NewInt(int64(idx)))
	}
	raw := n.Bytes()
	for i := 0; i < len(s) && s[i] == '1'; i++ {
		raw = append([]byte{0}, raw...)
	}
	if len(raw) != 25 {
		return false
	}
	h1 := sha256.Sum256(raw[:21])
	h2 := sha256.Sum256(h1[:])
	return string(h2[:4]) == string(raw[21:])
}
