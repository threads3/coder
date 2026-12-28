package t3

import (
	"encoding/json"
	"regexp"
	"strings"
	"unicode/utf8"

	"github.com/threads3/threads3/schema"
)

const logHidden = "[redacted]"

// Defense in depth for accidental credentials in prompts, tool results and
// provider errors. Free-form project content should still be treated as private.
var (
	logSecret      = regexp.MustCompile(`(?i)\b(?:bearer[ \t]+[a-z0-9._\x7e+/=-]+|basic[ \t]+[a-z0-9+/]{12,}={0,2}|sk-[a-z0-9_-]{12,}|gh[pousr]_[a-z0-9]{12,}|github_pat_[a-z0-9_]{12,}|eyJ[a-z0-9_-]+\.[a-z0-9_-]+\.[a-z0-9_-]+)`)
	logCredential  = regexp.MustCompile(`(?i)(\b(?:[a-z0-9_-]*api[_-]?key|[a-z0-9_-]*(?:password|secret|[_-]token|secret[_-](?:access[_-])?key)|authorization|cookie|token|x-amz-signature|x-goog-signature|signature|sig|key)["']?\s*[:=]\s*)("[^"]*"|'[^']*'|[^\s&;,"']+)`)
	logURLAuth     = regexp.MustCompile(`(?i)(https?://)[^/\s@]+@`)
	logThinking    = regexp.MustCompile(`(?is)<(?:think|thinking|foreign-thinking)>.*?(?:</(?:think|thinking|foreign-thinking)>|$)`)
	logStreamEvent = regexp.MustCompile(`^(?:(?:event|id):\s*[a-zA-Z0-9_.-]+|retry:\s*[0-9]+|:\s*(?:keep-alive|ping|OPENROUTER PROCESSING)?)$`)
)

type logFilter struct {
	keys []string
}

// Keep untrusted model, tool and sub-agent names out of large index rows.
func (f logFilter) label(value string) string {
	if len(value) > 512 {
		return logHidden
	}
	return f.text(value)
}

func (f logFilter) text(value string) string {
	if strings.Contains(value, "-----BEGIN ") && strings.Contains(value, "PRIVATE KEY-----") ||
		strings.Contains(value, ";base64,") {
		return logHidden
	}
	for _, key := range f.keys {
		if key != "" && strings.Contains(value, key) {
			value = strings.ReplaceAll(value, key, logHidden)
		}
	}
	// Most SSE events contain short field names and a few ordinary words.
	// Avoid four regex scans and allocations per string on the hot path.
	lower := strings.ToLower(value)
	if strings.Contains(lower, "<think") || strings.Contains(lower, "<foreign-thinking>") {
		value = logThinking.ReplaceAllString(value, logHidden)
	}
	if strings.Contains(lower, "bearer") || strings.Contains(lower, "basic") ||
		strings.Contains(lower, "sk-") || strings.Contains(lower, "eyj") || strings.Contains(lower, "gh") {
		value = logSecret.ReplaceAllString(value, logHidden)
	}
	if strings.ContainsAny(lower, ":=") && (strings.Contains(lower, "key") || strings.Contains(lower, "password") ||
		strings.Contains(lower, "token") || strings.Contains(lower, "secret") || strings.Contains(lower, "sig") ||
		strings.Contains(lower, "authorization") || strings.Contains(lower, "cookie")) {
		value = logCredential.ReplaceAllString(value, "${1}"+logHidden)
	}
	if strings.Contains(value, "@") && strings.Contains(value, "://") {
		value = logURLAuth.ReplaceAllString(value, "${1}"+logHidden+"@")
	}
	return value
}

// Keep only recognized, non-text request options at the top level.
// A reasoning object in a response can itself contain private text.
func logThinkingOptions(item any) bool {
	options, ok := item.(map[string]any)
	if !ok {
		return false
	}
	for key, value := range options {
		switch key {
		case "effort", "type", "summary", "generate_summary":
			switch value {
			case "none", "minimal", "low", "medium", "high", "xhigh", "max", "enabled", "disabled", "adaptive", "auto", "concise", "detailed":
			default:
				return false
			}
		case "budget_tokens", "max_tokens":
			if _, ok := value.(json.Number); !ok {
				return false
			}
		default:
			return false
		}
	}
	return true
}

type logJSONScan struct {
	fields    int
	fragments *strings.Builder
}

// The standard decoder keeps only the last value of duplicate object keys.
// Only return the original bytes if every field was inspected. In valid JSON
// each colon outside a quoted string corresponds to exactly one field.
func (scan logJSONScan) covers(raw string) bool {
	if strings.Count(raw, ":") == scan.fields {
		return true
	}
	quoted := false
	for i := 0; i < len(raw); i++ {
		switch raw[i] {
		case '\\':
			i++ // An escape can only occur inside a valid string.
		case '"':
			quoted = !quoted
		case ':':
			if !quoted {
				scan.fields--
			}
		}
	}
	return scan.fields == 0
}

// Do not store hidden reasoning, provider replay signatures or binary media.
// Parse before filtering so JSON escapes cannot disguise field names. Leave
// the original bytes alone when nothing changed, including number precision.
func (f logFilter) clean(v any, scan *logJSONScan, depth int) (any, bool) {
	if depth > 80 {
		return logHidden, true
	}
	changed := false
	switch val := v.(type) {
	case string:
		masked := f.text(val)
		return masked, masked != val
	case []any:
		for i, item := range val {
			next, filtered := f.clean(item, scan, depth+1)
			val[i], changed = next, changed || filtered
		}
	case map[string]any:
		scan.fields += len(val)
		typ, _ := val["type"].(string)
		typ = strings.ToLower(typ)
		if val["thought"] == true || strings.Contains(typ, "thinking") || strings.Contains(typ, "reasoning") ||
			typ == "signature_delta" || typ == "redacted" {
			return logHidden, true
		}
		for key, item := range val {
			if f.text(key) != key {
				delete(val, key)
				changed = true
				continue
			}
			if item == nil {
				continue
			}
			k := strings.ToLower(strings.ReplaceAll(key, "-", "_"))
			if scan.fragments != nil {
				switch k {
				case "content", "text", "arguments", "delta", "partial_json":
					if str, ok := item.(string); ok {
						scan.fragments.WriteString(str)
					}
				}
			}
			if strings.HasSuffix(k, "_token") || strings.HasSuffix(k, "_password") ||
				strings.HasSuffix(k, "_api_key") || strings.HasSuffix(k, "_secret") ||
				strings.HasSuffix(k, "_secret_key") || strings.HasSuffix(k, "_secret_access_key") {
				val[key], changed = logHidden, true
				continue
			}
			switch k {
			case "privatekey", "accesstoken", "refreshtoken", "clientsecret", "authorization",
				"x_amz_signature", "x_goog_signature", "token_secret", "access_key", "secret_key",
				"secret_access_key", "auth_header", "proxy_authorization", "cookie", "set_cookie",
				"api_key", "apikey", "password", "secret", "token", "private_key",
				"signature", "thoughtsignature", "thought_signature", "reasoning_content", "reasoning_details",
				"encrypted_content", "redacted_thinking", "reasoningcontent", "reasoningtext", "redactedcontent",
				"thinking_signature", "reasoning_content_encrypted", "reasoning_text":
				val[key], changed = logHidden, true
				continue
			case "reasoning", "thinking":
				// Retain request settings such as the budget or effort level.
				if depth != 0 || !logThinkingOptions(item) {
					val[key], changed = logHidden, true
					continue
				}
			case "data", "bytes":
				if _, text := item.(string); text && (typ == "base64" || val["mimeType"] != nil || val["media_type"] != nil || val["format"] != nil || k == "bytes") {
					val[key], changed = logHidden, true
					continue
				}
			}
			next, filtered := f.clean(item, scan, depth+1)
			val[key], changed = next, changed || filtered
		}
	}
	return v, changed
}

func (f logFilter) json(raw string, fragments *strings.Builder) (string, bool) {
	if !json.Valid([]byte(raw)) {
		return logHidden, true
	}
	d := json.NewDecoder(strings.NewReader(raw))
	d.UseNumber()
	var value any
	if d.Decode(&value) != nil {
		return logHidden, true
	}
	scan := logJSONScan{fragments: fragments}
	safe, changed := f.clean(value, &scan, 0)
	if !changed && scan.covers(raw) {
		for _, key := range f.keys {
			if key != "" && strings.Contains(raw, key) {
				return logHidden, true
			}
		}
		return raw, false
	}
	out, err := json.Marshal(safe)
	if err != nil {
		return logHidden, true
	}
	return string(out), true
}

func (f logFilter) body(raw string) (string, bool) {
	if raw == "" {
		return "", false
	}
	if !utf8.ValidString(raw) || strings.IndexByte(raw, 0) >= 0 {
		return logHidden, true
	}
	trimmed := strings.TrimSpace(raw)
	if !strings.HasPrefix(trimmed, "data:") && !strings.HasPrefix(trimmed, "event:") &&
		!strings.HasPrefix(trimmed, "id:") && !strings.HasPrefix(trimmed, "retry:") && !strings.HasPrefix(trimmed, ":") {
		return f.json(raw, nil)
	}
	// Provider SSE is a sequence of JSON events, not one JSON document.
	// Keep framing verbatim. Unrecognizable or torn frames fail closed.
	var out, fragments strings.Builder
	filtered := false
	for line := range strings.SplitAfterSeq(raw, "\n") {
		part := strings.TrimSpace(line)
		switch {
		case part == "" || part == "data: [DONE]" || part == "data:[DONE]" || logStreamEvent.MatchString(part) && f.text(part) == part:
			out.WriteString(line)
		case strings.HasPrefix(part, "data:"):
			data := strings.TrimSpace(strings.TrimPrefix(part, "data:"))
			safe, changed := f.json(data, &fragments)
			if !changed {
				out.WriteString(line)
				continue
			}
			filtered = true
			if safe == logHidden {
				safe = `"[redacted]"`
			}
			out.WriteString("data: " + safe + "\n")
		default:
			filtered = true
		}
	}
	// A credential may span several otherwise harmless deltas.
	if s := fragments.String(); f.text(s) != s {
		return logHidden, true
	}
	return out.String(), filtered
}

func (f logFilter) final(msg *schema.Message) (string, bool) {
	if msg == nil {
		return "", false
	}
	var text strings.Builder
	changed := false
	for _, b := range msg.Content {
		switch b.Type {
		case schema.BlockText:
			text.WriteString(b.Text)
		case schema.BlockToolUse:
			if text.Len() != 0 {
				text.WriteByte('\n')
			}
			text.WriteString(b.ToolName)
			text.WriteByte(' ')
			input, masked := f.json(string(b.Input), nil)
			changed = changed || masked
			text.WriteString(input)
		}
	}
	s := text.String()
	safe := f.text(s)
	return safe, changed || safe != s
}
