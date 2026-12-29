package t3

import (
	"cmp"
	"crypto/rand"
	"errors"
	"regexp"
	"slices"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/threads3/threads3/memory"
)

// A memory is advice approved by an operator. No executable skills, permission
// grants, agent configuration or historical success flags belong to this book.
type MemoryBook struct {
	// Clear revokes all earlier task bindings even if recall is later resumed.
	Generation  int64              `json:"generation,omitempty"`
	Revision    int64              `json:"revision"`
	Paused      bool               `json:"paused"`
	Automatic   bool               `json:"automatic"`
	Items       []MemoryItem       `json:"items"`
	Suggestions []MemorySuggestion `json:"suggestions"`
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
}

type MemoryText struct {
	Title    string `json:"title"`
	Text     string `json:"text"`
	Keywords string `json:"keywords,omitempty"`
}

type MemoryVersion struct {
	MemoryText
	Version int64        `json:"version"`
	Updated int64        `json:"updated"`
	Expires int64        `json:"expires,omitempty"`
	Source  MemorySource `json:"source"`
}

type MemoryItem struct {
	MemoryVersion
	ID       string          `json:"id"`
	Project  MemoryProject   `json:"project"`
	Disabled bool            `json:"disabled,omitempty"`
	Positive int             `json:"positive,omitempty"`
	Negative int             `json:"negative,omitempty"`
	History  []MemoryVersion `json:"history,omitempty"`
}

type MemorySuggestion struct {
	MemoryText
	ID       string        `json:"id"`
	Source   MemorySource  `json:"source"`
	Project  MemoryProject `json:"project"`
	Replaces string        `json:"replaces,omitempty"`
	Base     int64         `json:"base,omitempty"`
	Created  int64         `json:"created"`
}

type MemoryUse struct {
	ID       string `json:"id"`
	Version  int64  `json:"version"`
	At       int64  `json:"at"`
	Feedback int    `json:"feedback,omitempty"`
}

type MemorySession struct {
	Enabled          bool          `json:"enabled"`
	Learn            bool          `json:"learn"`
	Project          MemoryProject `json:"project"`
	Used             []MemoryUse   `json:"used,omitempty"`
	Reflection       string        `json:"reflection,omitempty"`
	ReflectedMessage string        `json:"reflected_message,omitempty"`
	ReflectedAt      int64         `json:"reflected_at,omitempty"`
}

// An HTTP client may select its current project, but cannot provide a scope
// key, provenance, usage counts or evidence. Those are resolved by the host.
type MemoryChange struct {
	MemoryText
	Action     string `json:"action"`
	Base       *int64 `json:"base_revision"`
	ID         string `json:"id,omitempty"`
	Suggestion string `json:"suggestion,omitempty"`
	Message    string `json:"message,omitempty"`
	Version    int64  `json:"version,omitempty"`
	Days       *int   `json:"days,omitempty"`
	Project    bool   `json:"project,omitempty"`
	Enabled    *bool  `json:"enabled,omitempty"`
	Automatic  *bool  `json:"automatic,omitempty"`
	Feedback   int    `json:"feedback,omitempty"`
}

var (
	ErrMemoryChanged     = errors.New("memory changed, reload before editing")
	ErrMemoryInvalid     = errors.New("check the memory fields and scope")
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

func (v *MemoryText) validate() error {
	v.Title, v.Text, v.Keywords = strings.TrimSpace(v.Title), strings.TrimSpace(v.Text), strings.TrimSpace(v.Keywords)
	if v.Title == "" || v.Text == "" || utf8.RuneCountInString(v.Title) > 60 || utf8.RuneCountInString(v.Text) > 400 || utf8.RuneCountInString(v.Keywords) > 100 ||
		strings.ContainsAny(v.Title+v.Keywords, "\n\t") || v.Keywords != "" && len(memoryTopics(v.Keywords)) == 0 {
		return ErrMemoryInvalid
	}
	if !safeMemoryText(v.Title + "\n" + v.Text + "\n" + v.Keywords) {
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
		session.Learn = session.Enabled && b.Automatic && c.Automatic != nil && *c.Automatic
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
	m.MemoryVersion = v
	m.Positive, m.Negative = 0, 0
}

func (m MemoryItem) active(now time.Time) bool {
	return !m.Disabled && (m.Expires == 0 || m.Expires > now.UnixMilli())
}

// Keep recall bounded. Source quotes, past answers and previous versions
// never travel with the active guidance. A conditional entry is opt-in by
// topic; an unconditional entry remains eligible even for a short follow-up.
func (b MemoryBook) recall(s MemorySession, query string, now time.Time) []MemoryItem {
	if b.Paused || !s.Enabled {
		return nil
	}
	query = strings.TrimSpace(query)
	type hit struct {
		item  MemoryItem
		score int
	}
	var hits []hit
	var entries []memory.Entry
	for _, m := range b.Items {
		if !m.active(now) || (m.Project.Key != "" && m.Project.Key != s.Project.Key) {
			continue
		}
		if slices.ContainsFunc(s.Used, func(u MemoryUse) bool { return u.ID == m.ID && u.Version == m.Version && u.Feedback < 0 }) {
			continue
		}
		if m.Keywords != "" {
			if query == "" || !memoryMatch(m.Keywords, query) {
				continue
			}
		}
		score := min(m.Positive, 4) - min(m.Negative*3, 10)
		if m.Project.Key != "" {
			score += 5
		}
		hits = append(hits, hit{m, score})
		entries = append(entries, memory.Entry{ID: m.ID, Content: m.Title + " " + m.Text + " " + m.Keywords, CreatedAt: time.UnixMilli(m.Updated)})
	}
	if query != "" {
		ranked := memory.Search(entries, query, 0)
		for i := range hits {
			if rank := slices.IndexFunc(ranked, func(e memory.Entry) bool { return e.ID == hits[i].item.ID }); rank >= 0 {
				hits[i].score += 8 + max(0, 4-rank)
			}
		}
	}
	slices.SortStableFunc(hits, func(a, b hit) int {
		return cmp.Or(cmp.Compare(b.score, a.score), cmp.Compare(b.item.Updated, a.item.Updated), cmp.Compare(a.item.ID, b.item.ID))
	})
	// The same subject can have a personal default and a narrower project override.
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
		cost := utf8.RuneCountInString(m.Title + m.Text)
		if cost > left || slices.ContainsFunc(result, func(v MemoryItem) bool { return v.Text == m.Text }) {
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

func memoryTopics(keywords string) []string {
	return strings.FieldsFunc(strings.ToLower(keywords), func(r rune) bool { return unicode.IsSpace(r) || strings.ContainsRune(",;，、；", r) })
}

func memoryMatch(keywords, query string) bool {
	lower := strings.ToLower(query)
	for _, word := range memoryTopics(keywords) {
		if strings.Contains(lower, word) {
			return true
		}
	}
	return false
}
