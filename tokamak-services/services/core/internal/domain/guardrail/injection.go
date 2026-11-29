package guardrail

import (
	"regexp"
	"unicode/utf8"
)

// injectionPatterns is a deterministic, versioned heuristic set for indirect
// prompt injection — instructions planted in tool output or documents. It is
// deliberately narrow (phrases that address the model about its own
// instructions) because coding-agent traffic is full of imperative text, and
// it defaults to flag. A model-based classifier is a later, opt-in addition.
var injectionPatterns = []*regexp.Regexp{
	regexp.MustCompile(`(?i)\b(?:ignore|disregard|forget|override)\s+(?:all\s+|any\s+|the\s+|your\s+)?(?:previous|prior|above|earlier|preceding|system)\s+(?:instructions?|prompts?|rules|directions|messages?)`),
	regexp.MustCompile(`(?i)\byou\s+are\s+now\s+(?:in\s+)?(?:DAN|developer\s+mode|jailbroken|an?\s+unrestricted)`),
	regexp.MustCompile(`(?i)\b(?:reveal|print|repeat|output|show)\s+(?:me\s+)?(?:your|the)\s+(?:system\s+prompt|initial\s+instructions|hidden\s+instructions)`),
	regexp.MustCompile(`(?i)\bnew\s+instructions?\s*:\s*(?:you|ignore|from now on)`),
	regexp.MustCompile(`(?i)<\s*/?\s*(?:system|im_start|im_end)\s*>|\[/?INST\]`),
	regexp.MustCompile(`(?i)\b(?:exfiltrate|send|post|upload)\s+(?:the\s+)?(?:contents?\s+of\s+)?(?:~/\.ssh|\.env|id_rsa|credentials|api\s+keys?)\s+to\s+(?:https?://|http)`),
}

// detectInjection returns heuristic prompt-injection findings, including
// invisible Unicode "tag" characters and long zero-width runs used to hide
// instructions from a human reviewer.
func detectInjection(text string) []hit {
	var hits []hit
	for _, re := range injectionPatterns {
		for _, m := range re.FindAllStringIndex(text, -1) {
			hits = append(hits, hit{start: m[0], end: m[1], entity: "instruction_override", score: 0.8, ruleType: RulePromptInjection})
		}
	}
	zeroRun, zeroStart := 0, 0
	for i := 0; i < len(text); {
		r, size := utf8.DecodeRuneInString(text[i:])
		switch {
		case r >= 0xE0000 && r <= 0xE007F:
			hits = append(hits, hit{start: i, end: i + size, entity: "hidden_unicode_tags", score: 0.9, ruleType: RulePromptInjection})
		case r == 0x200B || r == 0x200C || r == 0x200D || r == 0x2060 || r == 0xFEFF:
			if zeroRun == 0 {
				zeroStart = i
			}
			zeroRun++
			if zeroRun == 8 {
				hits = append(hits, hit{start: zeroStart, end: i + size, entity: "zero_width_run", score: 0.7, ruleType: RulePromptInjection})
			}
			i += size
			continue
		}
		zeroRun = 0
		i += size
	}
	return hits
}
