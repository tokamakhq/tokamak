package realtime

import (
	"regexp"
	"strings"
	"unicode"
	"unicode/utf8"
)

// maxSentenceChars is where a long sentence is split again, at a comma or a
// space: a short turn is the one a Realtime model reads back verbatim.
const maxSentenceChars = 300

// sentenceEnd matches the end of a sentence: terminal punctuation (and any
// closing quote or bracket) followed by space, full-width terminal
// punctuation (no space follows it in Chinese or Japanese), or a line break.
var sentenceEnd = regexp.MustCompile(`[.!?…]+["'”’)\]]*\s+|[。！？]+["'”’」』）)\]]*\s*|\n+`)

// splitSentences cuts text into the sentences a speech request reads one turn
// at a time. Abbreviations ("Dr.", "e.g.") may split a sentence early; that
// costs a turn, never a word.
func splitSentences(text string) []string {
	var out []string
	add := func(s string) {
		s = strings.TrimSpace(s)
		if s == "" {
			return
		}
		for len(s) > maxSentenceChars {
			cut := strings.LastIndex(s[:maxSentenceChars], ", ")
			if cut < maxSentenceChars/2 {
				cut = strings.LastIndex(s[:maxSentenceChars], " ")
			}
			if cut <= 0 {
				// No space to split at (Chinese, Japanese, Thai): cut at the
				// byte limit, stepped back to a character boundary.
				cut = maxSentenceChars
				for cut > 0 && !utf8.RuneStart(s[cut]) {
					cut--
				}
			} else {
				cut++
			}
			out = append(out, strings.TrimSpace(s[:cut]))
			s = strings.TrimSpace(s[cut:])
		}
		if s != "" {
			out = append(out, s)
		}
	}
	last := 0
	for _, m := range sentenceEnd.FindAllStringIndex(text, -1) {
		// "9 a.m. on Monday": a lower-case word after the stop continues the
		// sentence.
		if next := text[m[1]:]; next != "" && !strings.Contains(text[m[0]:m[1]], "\n") {
			if r := []rune(next)[0]; unicode.IsLower(r) {
				continue
			}
		}
		add(text[last:m[1]])
		last = m[1]
	}
	add(text[last:])
	return mergeAbbreviations(out)
}

// abbreviation is a short dotted token a sentence split must not end on.
var abbreviation = regexp.MustCompile(`(?i)(^|\s)(mr|mrs|ms|dr|st|jr|sr|prof|inc|ltd|co|vs|etc|jan|feb|mar|apr|jun|jul|aug|sep|sept|oct|nov|dec|no|[a-z])\.$`)

// mergeAbbreviations rejoins a split that ended on an abbreviation ("Dr.").
func mergeAbbreviations(in []string) []string {
	var out []string
	for _, s := range in {
		if n := len(out); n > 0 && abbreviation.MatchString(out[n-1]) && len(out[n-1])+len(s) < maxSentenceChars {
			out[n-1] += " " + s
			continue
		}
		out = append(out, s)
	}
	return out
}

// plainWords are the words of s a spoken read-back must keep as written:
// letters only, lower-cased. Anything with a digit or a symbol is left out
// (a voice says "48213" as "four eight two one three" and "clee@corp.test" as
// "clee at acme dot ai"), as are one-letter words and dotted abbreviations
// ("Jan." is read "January").
func plainWords(s string) []string {
	var out []string
	for _, f := range strings.Fields(s) {
		trimmed := strings.TrimFunc(f, func(r rune) bool { return !unicode.IsLetter(r) && !unicode.IsDigit(r) })
		if trimmed == "" || len([]rune(trimmed)) < 2 {
			continue
		}
		if strings.HasSuffix(strings.TrimRight(f, `"'”’)],;:!?`), ".") && len([]rune(trimmed)) <= 4 && abbreviation.MatchString(" "+trimmed+".") {
			continue
		}
		plain := true
		for _, r := range trimmed {
			if !unicode.IsLetter(r) && r != '\'' && r != '’' && r != '-' {
				plain = false
				break
			}
		}
		if plain {
			out = append(out, strings.ToLower(strings.ReplaceAll(trimmed, "’", "'")))
		}
	}
	return out
}

// readBack reports whether a turn's transcript is the sentence read aloud,
// not an answer to it: nearly every plain word of the sentence is spoken in
// order (recall), and the transcript holds few more plain words than the
// sentence once its digits and symbols are spoken (an answer appended after
// it, or given in place of it, adds words).
func readBack(sentence, transcript string) bool {
	if unspaced(sentence) {
		return readBackChars(sentence, transcript)
	}
	want, got := plainWords(sentence), plainWords(transcript)
	if len(got) > len(want)+spokenExpansion(sentence)+max(4, len(want)/3) {
		return false
	}
	if len(want) == 0 {
		return true // digits and symbols only: the length guard is all there is
	}
	return float64(lcs(want, got))/float64(len(want)) >= 0.9
}

// unspaced reports whether s is mostly written in a script that does not put
// spaces between words (Han, Hiragana, Katakana, Thai, Lao, Khmer, Myanmar),
// where plainWords sees one long token, or none.
func unspaced(s string) bool {
	var letters, closed int
	for _, r := range s {
		if !unicode.IsLetter(r) {
			continue
		}
		letters++
		if unicode.In(r, unicode.Han, unicode.Hiragana, unicode.Katakana, unicode.Thai, unicode.Lao, unicode.Khmer, unicode.Myanmar) {
			closed++
		}
	}
	return letters > 0 && closed*2 >= letters
}

// readBackChars is readBack for unspaced scripts, on letters instead of words:
// nearly every letter of the sentence is heard in order, and the transcript
// holds few more letters than the sentence (an answer adds them). A reader may
// write a homophone in another script (kanji as kana), so recall is looser.
func readBackChars(sentence, transcript string) bool {
	want, got := letterRunes(sentence), letterRunes(transcript)
	if len(got) > len(want)+spokenExpansion(sentence)+max(6, len(want)/3) {
		return false
	}
	if len(want) == 0 {
		return true
	}
	return float64(lcs(want, got))/float64(len(want)) >= 0.8
}

// letterRunes are the letters of s, lower-cased, one string each.
func letterRunes(s string) []string {
	var out []string
	for _, r := range s {
		if unicode.IsLetter(r) {
			out = append(out, string(unicode.ToLower(r)))
		}
	}
	return out
}

// spokenExpansion bounds the plain words a voice adds reading the digits and
// symbols of s aloud: "48213" is five words, "$1,250.75" about nine, "@" is
// "at", "." in an address "dot".
func spokenExpansion(s string) int {
	n := 0
	for _, r := range s {
		switch {
		case unicode.IsDigit(r):
			n += 2 // "twelve hundred", "twenty twenty seven", "oh three"
		case strings.ContainsRune("$%@+&/#=*", r):
			n += 2 // "dollars", "percent", "at", "plus", "and", "slash"
		case strings.ContainsRune(".-_:()", r):
			n++ // "dot", "dash", "point", "underscore", "colon"
		}
	}
	return n
}

// lcs is the length of the longest common subsequence of a and b.
func lcs(a, b []string) int {
	prev := make([]int, len(b)+1)
	cur := make([]int, len(b)+1)
	for i := 1; i <= len(a); i++ {
		for j := 1; j <= len(b); j++ {
			switch {
			case a[i-1] == b[j-1]:
				cur[j] = prev[j-1] + 1
			case prev[j] >= cur[j-1]:
				cur[j] = prev[j]
			default:
				cur[j] = cur[j-1]
			}
		}
		prev, cur = cur, prev
	}
	return prev[len(b)]
}
