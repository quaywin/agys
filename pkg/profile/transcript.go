package profile

import (
	"regexp"
	"strings"
	"unicode"
)

// UserRequestRegex extracts user request content wrapped in <USER_REQUEST>...</USER_REQUEST> tags.
var UserRequestRegex = regexp.MustCompile(`(?s)<USER_REQUEST>\s*(.*?)\s*</USER_REQUEST>`)

var (
	conversationalLeadInRegexes = []*regexp.Regexp{
		regexp.MustCompile(`(?i)^(?:về\s+(?:phần\s+)?(?:thông\s+tin\s+)?(?:vấn\s+đề\s+)?(?:herdr\s+ở\s+sidebar\s+)?(?:tôi\s+thấy\s+)?)`),
		regexp.MustCompile(`(?i)^(?:tôi\s+(?:thấy|nghĩ|muốn|cần)(?:\s+là|\s+rằng|\s+nên)?\s+)`),
		regexp.MustCompile(`(?i)^(?:hãy\s+)?(?:review|kiểm\s+tra|check|xem|đánh\s+giá)\s+(?:lại(?:\s+lần\s+nữa)?|giúp|hộ|thử)?(?:\s+(?:cho\s+)?(?:tôi|mình|em|bạn))?\s*,?\s*`),
		regexp.MustCompile(`(?i)^(?:hãy\s+)?(?:giúp\s+(?:tôi|mình|em)|cho\s+(?:tôi|mình|em)\s+hỏi|cho\s+hỏi|nhờ\s+(?:bạn|anh|em)(?:\s+xem)?)\s*,?\s*`),
		regexp.MustCompile(`(?i)^(?:làm\s+(?:thế\s+nào|sao)\s+để|cách\s+(?:nào\s+)?để|hướng\s+dẫn\s+(?:cách\s+)?)\s*`),
		regexp.MustCompile(`(?i)^(?:sao\s+chưa\s+thấy|tại\s+sao\s+chưa\s+thấy|tại\s+sao\s+không|sao\s+lại|sao\s+không)\s+`),
		regexp.MustCompile(`(?i)^(?:can\s+you\s+(?:please\s+)?(?:help\s+me\s+)?(?:to\s+)?|could\s+you\s+(?:please\s+)?(?:help\s+me\s+)?(?:to\s+)?)`),
		regexp.MustCompile(`(?i)^please\s+(?:help\s+me\s+)?(?:to\s+)?`),
		regexp.MustCompile(`(?i)^i\s+(?:want|need|would\s+like)\s+to\s+`),
		regexp.MustCompile(`(?i)^how\s+(?:do\s+i|can\s+i|to)\s+`),
	}
	secondaryClauseRegex   = regexp.MustCompile(`(?i),\s*(?:hiện\s+tại|bây\s+giờ|xem\s+sao|được\s+chưa|currently|so\s+that)\b.*$`)
	trailingParticlesRegex = regexp.MustCompile(`(?i)(?:[\s,]+(?:vậy|không|nhé|nhỉ|chưa|sao|được\s+không|đi|giúp|ạ|please|thanks|thank\s+you))+\s*\??$`)
	xmlTagRegex            = regexp.MustCompile(`<[^>]+>`)
)

// TruncateTitle trims text to maxRunes with ellipsis at word boundary if possible.
func TruncateTitle(s string, maxRunes int) string {
	runes := []rune(strings.TrimSpace(s))
	if len(runes) <= maxRunes {
		return string(runes)
	}
	cut := maxRunes - 3
	rCut := runes[:cut]
	lastSpace := -1
	for i := len(rCut) - 1; i >= 0; i-- {
		if unicode.IsSpace(rCut[i]) {
			lastSpace = i
			break
		}
	}
	if lastSpace > maxRunes/2 {
		return string(rCut[:lastSpace]) + "..."
	}
	return string(rCut) + "..."
}

// CleanPromptSummary normalizes a raw user prompt or conversation title into a concise display summary.
func CleanPromptSummary(raw string) string {
	for _, old := range []string{"\r\n", "\n", "\r", "\t", "\\n", "\\r", "\\t"} {
		raw = strings.ReplaceAll(raw, old, " ")
	}
	raw = strings.Join(strings.Fields(raw), " ")
	if raw == "" {
		return "(No prompt summary)"
	}

	// Reject internal automated prompts from becoming conversation titles
	if strings.HasPrefix(raw, "[AGYS_INTERNAL_") {
		return "(No prompt summary)"
	}

	// Remove leading slash commands (/ask, /goal, etc.)
	if strings.HasPrefix(raw, "/") {
		parts := strings.SplitN(raw, " ", 2)
		if len(parts) > 1 {
			raw = strings.TrimSpace(parts[1])
		} else {
			return "(No prompt summary)"
		}
	}

	// Remove XML tags like <USER_REQUEST>
	raw = xmlTagRegex.ReplaceAllString(raw, "")
	raw = strings.TrimSpace(raw)

	cleaned := raw
	for pass := 0; pass < 2; pass++ {
		orig := cleaned
		for _, re := range conversationalLeadInRegexes {
			cleaned = re.ReplaceAllString(cleaned, "")
			cleaned = strings.TrimSpace(cleaned)
		}
		if cleaned == orig {
			break
		}
	}

	cleaned = secondaryClauseRegex.ReplaceAllString(cleaned, "")
	cleaned = strings.TrimSpace(cleaned)

	cleaned = trailingParticlesRegex.ReplaceAllString(cleaned, "")
	cleaned = strings.TrimSpace(cleaned)
	cleaned = strings.TrimRight(cleaned, ".!?")

	if cleaned == "" {
		cleaned = raw
	}

	runes := []rune(cleaned)
	if len(runes) > 0 {
		runes[0] = unicode.ToUpper(runes[0])
		cleaned = string(runes)
	}

	return TruncateTitle(cleaned, 55)
}
