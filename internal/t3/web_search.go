package t3

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"time"

	"github.com/threads3/threads3/netguard"
	"github.com/threads3/threads3/tools/web"
)

// Pick one deployment provider. Never resend a failed (possibly private)
// query to another service. The workspace cannot add providers or keys.
func searchBackend(getenv func(string) string) (web.SearchBackend, string, error) {
	name := strings.ToLower(strings.TrimSpace(getenv("CODER_WEB_SEARCH")))
	if name == "" {
		switch {
		case getenv("THREADS3_SEARXNG_URL") != "":
			name = "searxng"
		case getenv("BRAVE_API_KEY") != "":
			name = "brave"
		default:
			name = "exa"
		}
	}
	// A configured SearXNG may be private. Only this fixed operator endpoint
	// can be reached. Neither its scheme nor a redirect is model-controlled.
	hc := netguard.Client(netguard.Options{AllowPrivate: name == "searxng", Timeout: 15 * time.Second})
	hc.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	var backend web.SearchBackend
	switch name {
	case "off":
		return nil, "", nil
	case "searxng":
		raw := getenv("THREADS3_SEARXNG_URL")
		u, err := url.Parse(raw)
		if err != nil || u.Hostname() == "" || u.Scheme != "http" && u.Scheme != "https" || u.User != nil || u.RawQuery != "" || u.Fragment != "" {
			return nil, "", errors.New("configure THREADS3_SEARXNG_URL with an HTTP(S) origin and optional path")
		}
		backend = web.SearXNG{Base: raw, Client: hc}
	case "brave":
		if getenv("BRAVE_API_KEY") == "" {
			return nil, "", errors.New("configure BRAVE_API_KEY for Brave search")
		}
		backend = web.Brave{Key: getenv("BRAVE_API_KEY"), Client: hc}
	case "exa":
		backend = exaSearch{hc}
	default:
		return nil, "", errors.New("CODER_WEB_SEARCH must be exa, searxng, brave or off")
	}
	return publicSearch{backend}, name, nil
}

type publicSearch struct{ backend web.SearchBackend }

func (s publicSearch) Search(ctx context.Context, query string, limit int) ([]web.Hit, error) {
	if strings.TrimSpace(query) == "" || sensitiveQuery(query) {
		return nil, errors.New("use a public search phrase without secrets")
	}
	hits, err := s.backend.Search(ctx, query, limit)
	if err != nil {
		// Transport errors may contain the URL, query or operator address.
		if errors.Is(err, context.DeadlineExceeded) {
			return nil, errors.New("search timed out")
		}
		var status webStatus
		if errors.As(err, &status) {
			return nil, status
		}
		return nil, errors.New("search provider unavailable; no other provider was contacted")
	}
	var out []web.Hit
	for _, h := range hits {
		if !publicURL(h.Locator) || slices.ContainsFunc(out, func(g web.Hit) bool { return h.Locator == g.Locator }) {
			continue
		}
		h.Title = compactLabel(h.Title, 180)
		h.Snippet = compactLabel(h.Snippet, 540)
		out = append(out, h)
		if len(out) >= limit {
			break
		}
	}
	return out, nil
}

// Exa's hosted endpoint supports one stateless JSON-RPC call. The remote
// server cannot inject tool definitions, session instructions or callbacks.
type exaSearch struct{ client *http.Client }

func (s exaSearch) Search(ctx context.Context, query string, limit int) ([]web.Hit, error) {
	body, err := json.Marshal(map[string]any{
		"jsonrpc": "2.0", "id": 1, "method": "tools/call", "params": map[string]any{
			"name": "web_search_exa", "arguments": map[string]any{
				"query": query, "numResults": limit, "type": "fast", "contextMaxCharacters": limit * 1200,
			},
		},
	})
	if err != nil {
		return nil, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, "https://mcp.exa.ai/mcp", bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json, text/event-stream")
	resp, err := s.client.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, webStatus(resp.StatusCode)
	}
	const limitBytes = 1 << 20
	data, err := io.ReadAll(io.LimitReader(resp.Body, limitBytes+1))
	if err != nil {
		return nil, err
	}
	if len(data) > limitBytes {
		return nil, errors.New("search response exceeds limit")
	}
	return exaResults(string(data))
}

func exaResults(data string) ([]web.Hit, error) {
	for event := range strings.SplitSeq(strings.ReplaceAll(data, "\r\n", "\n"), "\n\n") {
		var msg struct {
			ID     int
			Result *struct {
				IsError bool
				Content []struct{ Type, Text string }
			}
		}
		if !strings.HasPrefix(strings.TrimSpace(event), "{") {
			var lines []string
			for line := range strings.SplitSeq(event, "\n") {
				if value, ok := strings.CutPrefix(line, "data:"); ok {
					lines = append(lines, value)
				}
			}
			event = strings.Join(lines, "\n")
		}
		if json.Unmarshal([]byte(event), &msg) != nil || msg.ID != 1 || msg.Result == nil || msg.Result.IsError {
			continue
		}
		var hits []web.Hit
		for _, block := range msg.Result.Content {
			if block.Type != "text" {
				continue
			}
			for section := range strings.SplitSeq("\n"+block.Text, "\nTitle: ") {
				title, rest, ok := strings.Cut(section, "\nURL: ")
				if !ok {
					continue
				}
				locator, text, _ := strings.Cut(rest, "\n")
				if _, body, found := strings.Cut(text, "Highlights:\n"); found {
					text = body
				}
				hits = append(hits, web.Hit{Title: title, Locator: strings.TrimSpace(locator), Snippet: text})
			}
		}
		return hits, nil
	}
	return nil, fmt.Errorf("search did not return a usable result")
}
