package t3

import (
	"cmp"
	"regexp"
	"slices"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/threads3/threads3/memory"
)

func (s MemorySession) prioritizes(m MemoryItem) bool {
	return s.Priority != nil && s.Priority.ID == m.ID && s.Priority.Version == m.Version
}

func (s MemorySession) eligible(m MemoryItem, now time.Time) bool {
	return m.active(now) && (m.Project.Key == "" || m.Project.Key == s.Project.Key) &&
		!slices.ContainsFunc(s.Used, func(u MemoryUse) bool { return u.ID == m.ID && u.Version == m.Version && u.Feedback < 0 })
}

func (b MemoryBook) canPrioritize(m MemoryItem, s MemorySession, now time.Time) bool {
	if b.Paused || !s.Enabled || !s.eligible(m, now) {
		return false
	}
	// A selection must never accidentally replace a narrower project rule.
	return m.Project.Key != "" || !slices.ContainsFunc(b.Items, func(other MemoryItem) bool {
		return other.Project.Key != "" && other.Project.Key == s.Project.Key && other.active(now) && memorySubject(other.Title) == memorySubject(m.Title)
	})
}

// A weak signal for elliptic follow-ups, never a policy or an instruction
// to the agent. An explicit topic in the new turn always wins.
var memoryContinuation = regexp.MustCompile(`(?i)^(?:(?:请|麻烦|能否|以后|这次|还是|那就|那)?(?:继续|再|改成|改为|换成|调整为|上面|前面|之前|刚才|同样|更正|按这个|照这个|不对|上一|这个|这样|其余|其他不变)|(?:again|continue|instead|shorter|longer|same|that|this|revise|redo|change it|make it|make that|try again|go on)\b)`)

// Read at most three preceding operator turns, newest first. Stop after
// including the first non-elliptic request, even if no note matches it.
func continueMemoryTopic(query string, previous []string) bool {
	if len(previous) >= 3 {
		return false
	}
	if len(previous) != 0 {
		query = previous[len(previous)-1]
	}
	return utf8.RuneCountInString(query) <= 96 && memoryContinuation.MatchString(query)
}

// Discount boilerplate in a situation description, independently of the
// domain. This never affects explicit keywords or an exact description.
var situationFiller = regexp.MustCompile(`\b(?:the|and|for|when|to|of|in|on|from|with|using|generate|generating|create|creating|prepare|preparing|deliver|delivering)\b|(?:生成|使用|创建|准备|交付|根据|进行|需要|^从|的|并且|时$)`)

// Applicability always needs a match in the reviewed situation. On a
// partial match, distinct details in approved steps may corroborate it.
// Never use the verification text, source quote, transcript or tool output.
func procedureMatch(when, steps, query string) bool {
	when, query = strings.ToLower(when), strings.ToLower(query)
	if when == "" || query == "" {
		return false
	}
	if containsMemoryTerm(query, when) {
		return true
	}
	description := strings.TrimSpace(situationFiller.ReplaceAllString(when, " "))
	if description == "" {
		return false
	}
	if description != when && utf8.RuneCountInString(description) > 1 && containsMemoryTerm(query, description) {
		return true
	}
	matched, terms := procedureOverlap(description, query, "", 2)
	need := min(4, max(2, (terms+4)/5))
	if matched >= need {
		return true
	}
	if matched == 0 || steps == "" {
		return false
	}
	details := situationFiller.ReplaceAllString(strings.ToLower(steps), " ")
	support, _ := procedureOverlap(details, query, when, 3)
	return support >= max(2, need-matched)
}

// Count non-overlapping matches only once. Corroborating fragments must
// add information beyond the situation, not repeat the same words.
func procedureOverlap(text, query, exclude string, width int) (int, int) {
	terms := map[string]bool{}
	matched := 0
	check := func(term string) bool {
		if terms[term] || strings.Contains(exclude, term) {
			return false
		}
		terms[term] = true
		if containsMemoryTerm(query, term) {
			matched++
			return true
		}
		return false
	}
	isCJK := func(r rune) bool {
		return unicode.In(r, unicode.Han, unicode.Hiragana, unicode.Katakana, unicode.Hangul)
	}
	var run, word []rune
	flush := func() {
		if len(word) >= width && (exclude == "" || slices.ContainsFunc(word, unicode.IsLetter)) {
			check(string(word))
		}
		word = word[:0]
	}
	for _, r := range text {
		if isCJK(r) {
			flush()
			run = append(run, r)
			if len(run) == width {
				if check(string(run)) {
					run = run[:0]
				} else {
					copy(run, run[1:])
					run = run[:width-1]
				}
			}
			continue
		}
		run = run[:0]
		if unicode.IsLetter(r) || unicode.IsDigit(r) {
			word = append(word, r)
		} else {
			flush()
		}
	}
	flush()
	return matched, len(terms)
}

// MatchExample checks a single draft against a hypothetical first turn.
// It does not read a memory book, apply ranking or record use.
func (m MemoryText) MatchExample(sample string) (string, error) {
	sample = strings.TrimSpace(sample)
	if sample == "" || utf8.RuneCountInString(sample) > 500 {
		return "", ErrMemoryInvalid
	}
	if err := m.validateTopic(); err != nil {
		return "", err
	}
	if !safeMemoryText(m.When + "\n" + m.Text + "\n" + m.Keywords + "\n" + sample) {
		return "", ErrMemorySensitive
	}
	return m.matchTopic(sample), nil
}

func (m MemoryText) matchTopic(q string) string {
	if m.Keywords != "" {
		if memoryMatch(m.Keywords, q) {
			return "keywords"
		}
	} else if m.When != "" {
		if procedureMatch(m.When, m.Text, q) {
			return "situation"
		}
	} else {
		return "default"
	}
	return ""
}

func (b MemoryBook) recall(s MemorySession, query string, now time.Time) []MemoryItem {
	return b.selectMemories(s, query, nil, now)
}

// Keep recall bounded. Only approved fields of the selected version
// travel with the active guidance. An explicit selection is still subject
// to scope, pause, expiry, feedback, and version checks on every call.
func (b MemoryBook) selectMemories(s MemorySession, query string, previous []string, now time.Time) []MemoryItem {
	if b.Paused || !s.Enabled {
		return nil
	}
	query = strings.TrimSpace(query)
	type hit struct {
		item  MemoryItem
		score int
	}
	var candidates []MemoryItem
	var entries []memory.Entry
	hasTopic := false
	for _, m := range b.Items {
		if !s.eligible(m, now) {
			continue
		}
		m.match = m.matchTopic(query)
		if s.prioritizes(m) && b.canPrioritize(m, s, now) {
			m.match = "selected"
		}
		if m.match != "" && m.match != "default" {
			hasTopic = true
		}
		candidates = append(candidates, m)
	}
	// Stop on the closest matching topic for the entire set. Looking back
	// independently per item can resurrect a topic the user already left.
	for _, topic := range previous {
		if hasTopic {
			break
		}
		for i, m := range candidates {
			if m.match == "" && m.matchTopic(topic) != "" {
				candidates[i].match = "followup"
				hasTopic = true
			}
		}
	}
	var hits []hit
	for _, m := range candidates {
		if m.match == "" {
			continue
		}
		score := min(m.Positive, 4) - min(m.Negative*3, 10)
		if m.Project.Key != "" {
			score += 5
		}
		switch m.match {
		case "selected":
			score += 100
		case "keywords", "situation":
			score += 10
		case "followup":
			score += 6
		}
		hits = append(hits, hit{m, score})
		entries = append(entries, memory.Entry{ID: m.ID, Content: strings.Join([]string{m.Title, m.When, m.Keywords, m.Text}, " "), CreatedAt: time.UnixMilli(m.Updated)})
	}
	if query != "" {
		ranks := map[string]int{}
		for i, e := range memory.Search(entries, query, 0) {
			ranks[e.ID] = 8 + max(0, 4-i)
		}
		for i := range hits {
			hits[i].score += ranks[hits[i].item.ID]
		}
	}
	slices.SortStableFunc(hits, func(a, b hit) int {
		return cmp.Or(cmp.Compare(b.score, a.score), cmp.Compare(b.item.Updated, a.item.Updated), cmp.Compare(a.item.ID, b.item.ID))
	})
	projects := map[string]bool{}
	for _, h := range hits {
		if h.item.Project.Key != "" {
			projects[memorySubject(h.item.Title)] = true
		}
	}
	var result []MemoryItem
	left := 1000
	for _, h := range hits {
		m := h.item
		if m.Project.Key == "" && projects[memorySubject(m.Title)] {
			continue
		}
		cost := utf8.RuneCountInString(m.Title + m.When + m.Text + m.Verify)
		if cost > left || slices.ContainsFunc(result, func(v MemoryItem) bool { return v.Text == m.Text && v.Verify == m.Verify }) {
			continue
		}
		result = append(result, m)
		left -= cost
		if len(result) == recallLimit {
			break
		}
	}
	return result
}
