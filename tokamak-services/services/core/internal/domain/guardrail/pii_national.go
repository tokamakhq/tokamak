package guardrail

import (
	"regexp"
	"strings"
)

// Country identifiers (US, UK, Spain, France, Italy, Singapore). Each one is
// validated beyond its shape: a check digit or letter where the issuer defines
// one, otherwise issuance rules, and a bare digit run that neither can tell
// apart from an ordinary number also needs a context word.

// digitEntityKeys are the entities classifyDigits can return.
var digitEntityKeys = []string{"phone", "us_phone", "sg_phone", "credit_card", "us_ssn", "us_itin",
	"us_aba_routing", "uk_nhs", "fr_insee"}

// alnumEntities mix letters and digits; scanAlnumIDs finds their candidates.
var alnumEntities = []string{"uk_nino", "es_nif", "it_fiscal_code", "sg_nric"}

var (
	reITIN         = regexp.MustCompile(`^9\d{2}-(\d{2})-\d{4}$`)
	reNHS          = regexp.MustCompile(`^\d{10}$|^\d{3} \d{3} \d{4}$|^\d{3}-\d{3}-\d{4}$`)
	reNIRSpaced    = regexp.MustCompile(`^\d \d{2} \d{2} \d{2} \d{3} \d{3} \d{2}$`)
	reSGPhoneIntl  = regexp.MustCompile(`^\+65[3689]\d{7}$`)
	reSGPhoneLocal = regexp.MustCompile(`^[3689]\d{3}[ -]?\d{4}$`)
	reNINOSpaced   = regexp.MustCompile(`^[A-Z]{2} \d{2} \d{2} \d{2} [A-D]$`)
)

// classifyNationalDigits is classifyDigits' step for the country digit
// entities, tried after cards and SSNs and before generic phone formats.
func classifyNationalDigits(cand, digits string, plus bool, enabled map[string]bool, ctx func(string) bool) (string, float64, bool) {
	n := len(digits)
	if enabled["us_itin"] {
		if sm := reITIN.FindStringSubmatch(cand); sm != nil && validITINGroup(sm[1]) {
			return "us_itin", 0.6, true
		}
		if n == 9 && cand == digits && digits[0] == '9' && validITINGroup(digits[3:5]) && ctx("us_itin") {
			return "us_itin", 0.3, true // + context boost
		}
	}
	if enabled["us_aba_routing"] && n == 9 && cand == digits && validABA(digits) && ctx("us_aba_routing") {
		return "us_aba_routing", 0.3, true // + context boost
	}
	if enabled["uk_nhs"] && n == 10 && reNHS.MatchString(cand) && validNHS(digits) && ctx("uk_nhs") {
		return "uk_nhs", 0.3, true // + context boost
	}
	if enabled["fr_insee"] && n == 15 && validNIR(digits) {
		if reNIRSpaced.MatchString(cand) {
			return "fr_insee", 0.6, true
		}
		if cand == digits && ctx("fr_insee") {
			return "fr_insee", 0.3, true // + context boost
		}
	}
	if enabled["sg_phone"] {
		compact := strings.NewReplacer(" ", "", "-", "", ".", "", "(", "", ")", "").Replace(cand)
		if reSGPhoneIntl.MatchString(compact) {
			return "sg_phone", 0.8, true
		}
		if !plus && reSGPhoneLocal.MatchString(cand) && ctx("sg_phone") {
			return "sg_phone", 0.3, true // + context boost
		}
	}
	return "", 0, false
}

// validITINGroup: an ITIN's middle digits are 50-65, 70-88, 90-92 or 94-99.
func validITINGroup(g string) bool {
	v := atoi(g)
	return v >= 50 && v <= 65 || v >= 70 && v <= 88 || v >= 90 && v <= 92 || v >= 94
}

// validABA checks a routing number's Federal Reserve prefix and its 3-7-1
// weighted checksum.
func validABA(d string) bool {
	p := atoi(d[:2])
	if (p > 12 && (p < 21 || p > 32) && (p < 61 || p > 72) && p != 80) || allSame(d) {
		return false
	}
	w := [3]int{3, 7, 1}
	sum := 0
	for i := 0; i < 9; i++ {
		sum += int(d[i]-'0') * w[i%3]
	}
	return sum%10 == 0
}

// validNHS checks the mod-11 check digit (weights 10..2; a remainder that
// would need check digit 10 is never issued).
func validNHS(d string) bool {
	if allSame(d) {
		return false
	}
	sum := 0
	for i := 0; i < 9; i++ {
		sum += int(d[i]-'0') * (10 - i)
	}
	check := 11 - sum%11
	if check == 11 {
		check = 0
	}
	return check != 10 && check == int(d[9]-'0')
}

// validNIR checks a French social security number: sex digit, month and the
// 97 key over the first 13 digits. Corsican department codes (2A/2B) contain
// letters and are not matched.
func validNIR(d string) bool {
	switch d[0] {
	case '1', '2', '3', '4', '7', '8':
	default:
		return false
	}
	if m := atoi(d[3:5]); (m < 1 || m > 12) && (m < 20 || m > 42) && m < 50 {
		return false
	}
	body := 0
	for i := 0; i < 13; i++ {
		body = (body*10 + int(d[i]-'0')) % 97
	}
	return 97-body == atoi(d[13:15])
}

func allSame(s string) bool {
	return strings.Count(s, s[:1]) == len(s)
}

func isAlnum(c byte) bool {
	return c >= '0' && c <= '9' || c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z'
}

// scanAlnumIDs reports standalone tokens of ASCII letters and digits (inner
// hyphens allowed) 9 to 16 bytes long that contain a digit, and the spaced UK
// form "AB 12 34 56 C", without a regular expression over the text.
func scanAlnumIDs(text string, fn func(start, end int)) {
	n := len(text)
	for i := 0; i < n; {
		if !isAlnum(text[i]) || (i > 0 && isWordByte(text[i-1])) {
			i++
			continue
		}
		j, digit := i, false
		for j < n && (isAlnum(text[j]) || text[j] == '-') {
			digit = digit || text[j] >= '0' && text[j] <= '9'
			j++
		}
		if k := j; k < n && isWordByte(text[k]) { // '_' or a non-ASCII letter is glued on
			for k < n && isWordByte(text[k]) {
				k++
			}
			i = k
			continue
		}
		end := j
		for end > i && text[end-1] == '-' {
			end--
		}
		switch l := end - i; {
		case l == 2 && i+13 <= n && reNINOSpaced.MatchString(text[i:i+13]) && (i+13 == n || !isWordByte(text[i+13])):
			fn(i, i+13)
			j = i + 13
		case digit && l >= 9 && l <= 16:
			fn(i, end)
		}
		i = j
	}
}

// classifyAlnum decides which letter-and-digit identifier a token is, if any.
func classifyAlnum(tok string, enabled map[string]bool) (string, float64, bool) {
	if enabled["uk_nino"] && validNINO(tok) {
		return "uk_nino", 0.6, true
	}
	up := strings.ToUpper(tok)
	if enabled["sg_nric"] && validNRIC(up) {
		return "sg_nric", 0.75, true
	}
	if enabled["es_nif"] && validNIF(up) {
		return "es_nif", 0.7, true
	}
	if enabled["it_fiscal_code"] && validFiscalCode(up) {
		return "it_fiscal_code", 0.85, true
	}
	return "", 0, false
}

// validNINO checks a National Insurance number's shape and HMRC's allocation
// rules. It has no check character, so only the upper-case form is accepted.
func validNINO(tok string) bool {
	c := strings.ReplaceAll(tok, " ", "")
	if len(c) != 9 || !strings.ContainsRune("ABCEGHJKLMNOPRSTWXYZ", rune(c[0])) ||
		!strings.ContainsRune("ABCEGHJKLMNPRSTWXYZ", rune(c[1])) || c[8] < 'A' || c[8] > 'D' {
		return false
	}
	switch c[:2] {
	case "BG", "GB", "KN", "NK", "NT", "TN", "ZZ":
		return false
	}
	return onlyDigits(c[2:8]) == c[2:8]
}

// validNRIC checks a Singapore NRIC (S/T) or FIN (F/G/M) check letter.
func validNRIC(c string) bool {
	if len(c) != 9 || onlyDigits(c[1:8]) != c[1:8] {
		return false
	}
	w := [7]int{2, 7, 6, 5, 4, 3, 2}
	sum := 0
	for i := 0; i < 7; i++ {
		sum += int(c[1+i]-'0') * w[i]
	}
	var table string
	switch c[0] {
	case 'S':
		table = "JZIHGFEDCBA"
	case 'T':
		sum, table = sum+4, "JZIHGFEDCBA"
	case 'F':
		table = "XWUTRQPNMLK"
	case 'G':
		sum, table = sum+4, "XWUTRQPNMLK"
	case 'M':
		sum, table = sum+3, "XWUTRQPNJLK"
	default:
		return false
	}
	return c[8] == table[sum%11]
}

// validNIF checks a Spanish DNI (8 digits) or NIE (X/Y/Z + 7 digits) and its
// mod-23 check letter, optionally written with a hyphen before the letter.
func validNIF(c string) bool {
	if len(c) == 10 && c[8] == '-' {
		c = c[:8] + c[9:]
	}
	if len(c) != 9 {
		return false
	}
	num := []byte(c[:8])
	if p := strings.IndexByte("XYZ", num[0]); p >= 0 {
		num[0] = byte('0' + p) //nolint:gosec // G115: p is an index into "XYZ" (0..2)
	}
	if onlyDigits(string(num)) != string(num) || allSame(string(num)) {
		return false
	}
	return c[8] == "TRWAGMYFPDXBNJZSQVHLCKE"[atoi(string(num))%23]
}

// fiscalOdd is the codice fiscale value of 0-9 / A-Z at odd (1-based)
// positions; at even positions a character counts as its index.
var fiscalOdd = [26]int{1, 0, 5, 7, 9, 13, 15, 17, 19, 21, 2, 4, 18, 20, 11, 3, 6, 8, 12, 14, 16, 10, 22, 25, 24, 23}

// validFiscalCode checks an Italian codice fiscale: name letters, birth date
// (with omocodia letters in place of digits), municipality and check letter.
func validFiscalCode(c string) bool {
	if len(c) != 16 {
		return false
	}
	letter := func(b byte) bool { return b >= 'A' && b <= 'Z' }
	digit := func(i int) (int, bool) {
		if c[i] >= '0' && c[i] <= '9' {
			return int(c[i] - '0'), true
		}
		p := strings.IndexByte("LMNPQRSTUV", c[i])
		return p, p >= 0
	}
	for _, i := range []int{0, 1, 2, 3, 4, 5, 8, 11, 15} {
		if !letter(c[i]) {
			return false
		}
	}
	for _, i := range []int{6, 7, 9, 10, 12, 13, 14} {
		if _, ok := digit(i); !ok {
			return false
		}
	}
	if strings.IndexByte("ABCDEHLMPRST", c[8]) < 0 {
		return false
	}
	d1, _ := digit(9)
	d2, _ := digit(10)
	if day := d1*10 + d2; (day < 1 || day > 31) && (day < 41 || day > 71) {
		return false
	}
	sum := 0
	for i := 0; i < 15; i++ {
		v := int(c[i] - 'A')
		if c[i] >= '0' && c[i] <= '9' {
			v = int(c[i] - '0')
		}
		if i%2 == 0 {
			sum += fiscalOdd[v]
		} else {
			sum += v
		}
	}
	return c[15] == byte('A'+sum%26)
}
