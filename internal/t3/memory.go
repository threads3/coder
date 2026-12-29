package t3

import (
	"crypto/rand"
	"errors"
	"regexp"
	"slices"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"
)

// A memory is advice approved by an operator. No executable skills, permission
// grants, agent configuration or historical success flags belong to this book.
type MemoryBook struct {
	// Clear revokes all earlier task bindings even if recall is later resumed.
	Generation      int64              `json:"generation,omitempty"`
	Revision        int64              `json:"revision"`
	Paused          bool               `json:"paused"`
	Automatic       bool               `json:"automatic"`
	Items           []MemoryItem       `json:"items"`
	Suggestions     []MemorySuggestion `json:"suggestions"`
	activityChanged bool               // usage telemetry must not invalidate an editor or pending reflection
}

type MemoryProject struct {
	Key  string `json:"key,omitempty"`
	Name string `json:"name,omitempty"`
}

type MemorySource struct {
	Task    string `json:"task,omitempty"`
	Message string `json:"message,omitempty"`
	Quote   string `json:"quote,omitempty"`
	Method  string `json:"method,omitempty"`
	Check   string `json:"check,omitempty"`
	Retried bool   `json:"retried,omitempty"`
}

type MemoryText struct {
	Title    string `json:"title"`
	Text     string `json:"text"`
	Keywords string `json:"keywords,omitempty"`
	// A procedure has both fields. Its text is the steps, never a script.
	When   string `json:"when,omitempty"`
	Verify string `json:"verify,omitempty"`
}

type MemoryVersion struct {
	MemoryText
	Version  int64        `json:"version"`
	Updated  int64        `json:"updated"`
	Expires  int64        `json:"expires,omitempty"`
	Source   MemorySource `json:"source"`
	Sessions int          `json:"sessions,omitempty"`
	LastUsed int64        `json:"last_used,omitempty"`
}

type MemoryItem struct {
	MemoryVersion
	ID       string          `json:"id"`
	Project  MemoryProject   `json:"project"`
	Disabled bool            `json:"disabled,omitempty"`
	Positive int             `json:"positive,omitempty"`
	Negative int             `json:"negative,omitempty"`
	History  []MemoryVersion `json:"history,omitempty"`
	match    string          // request-local explanation, persisted only in the use receipt
}

type MemorySuggestion struct {
	MemoryText
	ID       string        `json:"id"`
	Source   MemorySource  `json:"source"`
	Project  MemoryProject `json:"project"`
	Replaces string        `json:"replaces,omitempty"`
	Base     int64         `json:"base,omitempty"`
	Created  int64         `json:"created"`
	// Distinct, bounded support. One source per task, never extra prompt text.
	AlsoSeen []string `json:"also_seen,omitempty"`
}

type MemoryUse struct {
	ID       string `json:"id"`
	Version  int64  `json:"version"`
	At       int64  `json:"at"`
	Reason   string `json:"reason,omitempty"`
	Feedback int    `json:"feedback,omitempty"`
}

type MemoryReference struct {
	ID      string `json:"id"`
	Version int64  `json:"version"`
}

type MemorySession struct {
	Priority            *MemoryReference `json:"priority,omitempty"`
	ReviewedWithContext bool             `json:"reviewed_with_context,omitempty"`
	Enabled             bool             `json:"enabled"`
	Learn               bool             `json:"learn"`
	Project             MemoryProject    `json:"project"`
	Used                []MemoryUse      `json:"used,omitempty"`
	Reflection          string           `json:"reflection,omitempty"`
	ReflectedMessage    string           `json:"reflected_message,omitempty"`
	ReflectedAt         int64            `json:"reflected_at,omitempty"`
}

// An HTTP client may select its current project, but cannot provide a scope
// key, provenance, usage counts or evidence. Those are resolved by the host.
type MemoryChange struct {
	MemoryText
	Action     string           `json:"action"`
	Base       *int64           `json:"base_revision"`
	Earlier    []string         `json:"earlier,omitempty"`
	Improve    *MemoryReference `json:"improve,omitempty"`
	ID         string           `json:"id,omitempty"`
	Suggestion string           `json:"suggestion,omitempty"`
	Message    string           `json:"message,omitempty"`
	Version    int64            `json:"version,omitempty"`
	Days       *int             `json:"days,omitempty"`
	Project    bool             `json:"project,omitempty"`
	Enabled    *bool            `json:"enabled,omitempty"`
	Automatic  *bool            `json:"automatic,omitempty"`
	Feedback   int              `json:"feedback,omitempty"`
}

var (
	ErrMemoryChanged     = errors.New("memory changed, reload before editing")
	ErrMemoryInvalid     = errors.New("check the memory fields and scope")
	ErrMemoryKeywords    = errors.New("check keyword separators and paired double quotes")
	ErrMemorySensitive   = errors.New("remove sensitive information before saving")
	ErrMemoryFull        = errors.New("memory limit reached")
	ErrMemoryConflict    = errors.New("review the existing memory before replacing it")
	ErrMemoryUnavailable = errors.New("memory unavailable for this session")
	memorySensitive      = regexp.MustCompile(`(?i)(?:\b(?:[\w.-]*(?:password|passwd|token|secret|api[_-]?key|access[_-]?key|authorization|cookie)|验证码|密码|密钥|令牌)["']?\s*(?:[:=：]|是)\s*\S+|(?:验证码|密码|密钥|令牌)\s*(?:[:=：]|是)?\s*[a-z0-9_-]{4,}|\b(?:github_pat_|gh[pousr]_|sk-|AKIA)[a-z0-9_-]{8,}|\b[a-f0-9]{48,}\b|[a-z][a-z0-9+.-]*://[^\s/]+@|-----BEGIN |/(?:Users|home|root|private/tmp)/|[a-z]:[\\/]Users[\\/])`)
)

const (
	memoryLimit     = 80
	memoryHistory   = 4
	suggestionLimit = 20
	recallLimit     = 6
)

func safeMemoryText(v string) bool {
	return utf8.ValidString(v) && !strings.Contains(v, logHidden) && !memorySensitive.MatchString(v) &&
		(logFilter{}).text(v) == v && strings.IndexFunc(v, func(r rune) bool {
		return unicode.Is(unicode.Cf, r) || (unicode.IsControl(r) && r != '\n' && r != '\t')
	}) < 0
}

func (v *MemoryText) validateTopic() error {
	v.When, v.Text, v.Keywords = strings.TrimSpace(v.When), strings.TrimSpace(v.Text), strings.TrimSpace(v.Keywords)
	if utf8.RuneCountInString(v.When) > 120 || utf8.RuneCountInString(v.Text) > 400 || utf8.RuneCountInString(v.Keywords) > 100 ||
		strings.ContainsAny(v.When+v.Keywords, "\n\t") {
		return ErrMemoryInvalid
	}
	if v.Keywords != "" && len(memoryTopics(v.Keywords)) == 0 {
		if strings.ContainsAny(v.Keywords, "\"“”") {
			return ErrMemoryKeywords
		}
		return ErrMemoryInvalid
	}
	return nil
}

func (v *MemoryText) validate() error {
	if err := v.validateTopic(); err != nil {
		return err
	}
	v.Title, v.Verify = strings.TrimSpace(v.Title), strings.TrimSpace(v.Verify)
	if (v.When == "") != (v.Verify == "") || utf8.RuneCountInString(v.Verify) > 180 ||
		v.Title == "" || v.Text == "" || utf8.RuneCountInString(v.Title) > 60 || strings.ContainsAny(v.Title, "\n\t") {
		return ErrMemoryInvalid
	}
	if !safeMemoryText(v.Title + "\n" + v.Text + "\n" + v.Keywords + "\n" + v.When + "\n" + v.Verify) {
		return ErrMemorySensitive
	}
	return nil
}

func memorySubject(v string) string {
	return strings.ToLower(strings.Join(strings.Fields(v), ""))
}

func (b *MemoryBook) find(id string) *MemoryItem {
	for i := range b.Items {
		if b.Items[i].ID == id {
			return &b.Items[i]
		}
	}
	return nil
}

func (b *MemoryBook) conflict(t MemoryText, project MemoryProject, except string) *MemoryItem {
	for i := range b.Items {
		item := &b.Items[i]
		if item.ID != except && item.Project.Key == project.Key && (memorySubject(item.Title) == memorySubject(t.Title) || strings.EqualFold(item.Text, t.Text)) {
			return item
		}
	}
	return nil
}

func (b *MemoryBook) discard(id string) {
	b.Suggestions = slices.DeleteFunc(b.Suggestions, func(s MemorySuggestion) bool { return s.ID == id })
}

func (b *MemoryBook) apply(c MemoryChange, task string, session *MemorySession, now time.Time) error {
	if c.Base == nil || *c.Base != b.Revision {
		return ErrMemoryChanged
	}
	item := b.find(c.ID)
	if c.ID != "" && item == nil {
		return ErrMemoryChanged
	}
	switch c.Action {
	case "settings":
		if c.Enabled == nil && c.Automatic == nil {
			return ErrMemoryInvalid
		}
		if c.Enabled != nil {
			b.Paused = !*c.Enabled
		}
		if c.Automatic != nil {
			b.Automatic = *c.Automatic
		}
	case "clear":
		*b = MemoryBook{Revision: b.Revision, Generation: b.Generation + 1, Paused: true}
	case "session":
		if session == nil || c.Enabled == nil {
			return ErrMemoryInvalid
		}
		session.Enabled = *c.Enabled
		session.Learn = b.Automatic && c.Automatic != nil && *c.Automatic
		if !session.Enabled {
			session.Priority = nil
		}
	case "priority":
		if session == nil || c.Enabled == nil {
			return ErrMemoryInvalid
		}
		if !*c.Enabled {
			session.Priority = nil
		} else {
			if item == nil || item.Version != c.Version || !b.canPrioritize(*item, *session, now) {
				return ErrMemoryChanged
			}
			session.Priority = &MemoryReference{ID: item.ID, Version: item.Version}
		}
	case "dismiss":
		if !slices.ContainsFunc(b.Suggestions, func(d MemorySuggestion) bool { return d.ID == c.Suggestion }) {
			return ErrMemoryChanged
		}
		b.discard(c.Suggestion)
	case "save":
		if err := b.save(c, item, task, session, now); err != nil {
			return err
		}
	case "forget", "activate", "restore", "feedback":
		if item == nil {
			return ErrMemoryInvalid
		}
		switch c.Action {
		case "forget":
			forgotten := *item
			b.Items = slices.DeleteFunc(b.Items, func(m MemoryItem) bool { return m.ID == c.ID })
			b.Suggestions = slices.DeleteFunc(b.Suggestions, func(s MemorySuggestion) bool {
				return s.Replaces == c.ID || s.Project.Key == forgotten.Project.Key && (memorySubject(s.Title) == memorySubject(forgotten.Title) || strings.EqualFold(s.Text, forgotten.Text))
			})
		case "activate":
			if c.Enabled == nil {
				return ErrMemoryInvalid
			}
			item.Disabled = !*c.Enabled
		case "restore":
			idx := slices.IndexFunc(item.History, func(v MemoryVersion) bool { return v.Version == c.Version })
			if idx < 0 {
				return ErrMemoryChanged
			}
			v := item.History[idx]
			if b.conflict(v.MemoryText, item.Project, item.ID) != nil {
				return ErrMemoryConflict
			}
			item.replace(v, now)
		case "feedback":
			if session == nil || c.Feedback < -1 || c.Feedback > 1 || c.Version != item.Version {
				return ErrMemoryInvalid
			}
			idx := slices.IndexFunc(session.Used, func(u MemoryUse) bool { return u.ID == item.ID && u.Version == c.Version })
			if idx < 0 {
				return ErrMemoryChanged
			}
			u := &session.Used[idx]
			// One vote per task and version, even across tabs and retries.
			item.Positive += max(0, c.Feedback) - max(0, u.Feedback)
			item.Negative += max(0, -c.Feedback) - max(0, -u.Feedback)
			u.Feedback = c.Feedback
			if c.Feedback < 0 && session.prioritizes(*item) {
				session.Priority = nil
			}
		}
	default:
		return ErrMemoryInvalid
	}
	b.Revision++
	return nil
}

func (b *MemoryBook) save(c MemoryChange, item *MemoryItem, task string, session *MemorySession, now time.Time) error {
	if err := c.MemoryText.validate(); err != nil {
		return err
	}
	v := MemoryVersion{MemoryText: c.MemoryText, Updated: now.UnixMilli(), Version: 1}
	var project MemoryProject
	if session != nil {
		project = session.Project
		v.Source.Task = task
		v.Source.Message = c.Message
	}
	if item != nil {
		project = item.Project
		v.Expires = item.Expires
	}
	if c.Suggestion != "" {
		idx := slices.IndexFunc(b.Suggestions, func(d MemorySuggestion) bool { return d.ID == c.Suggestion })
		if idx < 0 {
			return ErrMemoryChanged
		}
		d := b.Suggestions[idx]
		project = d.Project
		v.Source = d.Source
		if d.Replaces != "" {
			previous := b.find(d.Replaces)
			if previous == nil || previous.Version != d.Base {
				return ErrMemoryChanged
			}
			// Prefer a narrower override rather than changing every project.
			override := item == nil && previous.Project.Key == "" && project.Key != "" && c.Project
			if !override && item != previous {
				return ErrMemoryConflict
			}
		} else if item != nil {
			return ErrMemoryConflict
		}
	}
	if item == nil {
		if !c.Project {
			project = MemoryProject{}
		}
		if c.Project && project.Key == "" {
			return ErrMemoryInvalid
		}
	} else {
		project = item.Project
	}
	if c.Days != nil {
		if *c.Days < 0 || *c.Days > 3650 {
			return ErrMemoryInvalid
		}
		v.Expires = 0
		if *c.Days > 0 {
			v.Expires = now.AddDate(0, 0, *c.Days).UnixMilli()
		}
	}
	if b.conflict(v.MemoryText, project, c.ID) != nil {
		return ErrMemoryConflict
	}
	if item == nil {
		if len(b.Items) >= memoryLimit {
			return ErrMemoryFull
		}
		b.Items = append(b.Items, MemoryItem{ID: rand.Text(), MemoryVersion: v, Project: project})
	} else if item.MemoryText != v.MemoryText || item.Expires != v.Expires {
		item.replace(v, now)
	}
	if c.Suggestion != "" {
		b.discard(c.Suggestion)
	}
	return nil
}

func (m *MemoryItem) replace(v MemoryVersion, now time.Time) {
	m.History = append([]MemoryVersion{m.MemoryVersion}, m.History[:min(len(m.History), memoryHistory-1)]...)
	v.Version, v.Updated = m.Version+1, now.UnixMilli()
	v.Sessions, v.LastUsed = 0, 0
	m.MemoryVersion = v
	m.Positive, m.Negative = 0, 0
}

func (m MemoryItem) active(now time.Time) bool {
	return !m.Disabled && (m.Expires == 0 || m.Expires > now.UnixMilli())
}

// Quoting is opt-in. An unquoted space keeps separating legacy topics.
// Reject malformed lists as a whole rather than silently widening a rule.
func memoryTopics(keywords string) []string {
	separator := func(r rune) bool { return unicode.IsSpace(r) || strings.ContainsRune(",;，、；", r) }
	var topics []string
	rest := strings.ToLower(keywords)
	for {
		rest = strings.TrimLeftFunc(rest, separator)
		if rest == "" {
			return topics
		}
		first, n := utf8.DecodeRuneInString(rest)
		if first == '"' || first == '“' {
			end := `"`
			if first == '“' {
				end = "”"
			}
			phrase, tail, ok := strings.Cut(rest[n:], end)
			next, _ := utf8.DecodeRuneInString(tail)
			phrase = strings.Join(strings.Fields(phrase), " ")
			if !ok || (tail != "" && !separator(next)) || strings.TrimFunc(phrase, separator) == "" {
				return nil
			}
			topics = append(topics, phrase)
			rest = tail
			continue
		}
		i := strings.IndexFunc(rest, separator)
		if i < 0 {
			i = len(rest)
		}
		if strings.ContainsAny(rest[:i], "\"“”") {
			return nil
		}
		topics = append(topics, rest[:i])
		rest = rest[i:]
	}
}

func memoryMatch(keywords, query string) bool {
	lower := strings.ToLower(query)
	if strings.ContainsAny(keywords, "\"“") {
		lower = strings.Join(strings.Fields(lower), " ")
	}
	return slices.ContainsFunc(memoryTopics(keywords), func(word string) bool { return containsMemoryTerm(lower, word) })
}

// A short keyword such as "go" must not match "MongoDB". CJK phrases
// do not require spaces, including those next to an English identifier.
func containsMemoryTerm(query, word string) bool {
	if word == "" {
		return false
	}
	edge := func(c byte) bool { return c >= 'a' && c <= 'z' || c >= '0' && c <= '9' || c == '_' }
	for off := 0; off < len(query); {
		idx := strings.Index(query[off:], word)
		if idx < 0 {
			return false
		}
		start := off + idx
		end := start + len(word)
		if (start == 0 || !edge(word[0]) || !edge(query[start-1])) && (end == len(query) || !edge(word[len(word)-1]) || !edge(query[end])) {
			return true
		}
		off = end
	}
	return false
}
