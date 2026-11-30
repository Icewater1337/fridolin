package plaud

import (
	"regexp"
	"strings"
	"unicode"
)

// A spoken yes or no to an approval poll: the whole recording is one of
// these short phrases (English and German), so that "yes, and also send
// Martin the file" is a request for the brain, not a vote.
var (
	voiceYes = map[string]bool{"yes": true, "yes please": true, "yeah": true, "yep": true, "sure": true, "ok": true, "okay": true,
		"approve": true, "approved": true, "go ahead": true, "do it": true,
		"ja": true, "ja bitte": true, "jawohl": true, "klar": true, "genehmigt": true, "mach das": true, "mach es": true}
	voiceNo = map[string]bool{"no": true, "no thanks": true, "no thank you": true, "nope": true, "deny": true, "denied": true, "cancel": true, "don't": true, "do not": true,
		"nein": true, "nee": true, "nein danke": true, "abgelehnt": true, "lieber nicht": true}
	// transcriptLabel is the timestamp and speaker label Plaud puts before a line.
	transcriptLabel = regexp.MustCompile(`(?m)^\s*\[[^\]]*\]\s*(Speaker \d+:|Sprecher \d+:)?\s*`)
)

// voiceYesNo reads text as a yes or a no; ok is false when it is neither.
func voiceYesNo(text string) (yes, ok bool) {
	text = transcriptLabel.ReplaceAllString(text, "")
	words := strings.FieldsFunc(strings.ToLower(text), func(r rune) bool { return unicode.IsSpace(r) || (unicode.IsPunct(r) && r != '\'') })
	if len(words) == 0 || len(words) > 3 {
		return false, false
	}
	s := strings.Join(words, " ")
	return voiceYes[s], voiceYes[s] || voiceNo[s]
}
