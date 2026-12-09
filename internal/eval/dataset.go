package eval

import (
	"bufio"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strings"
)

// Case is the slim, fixed slice of a SWE-bench Lite instance needed by coder.
// The gold Patch is evaluation metadata only. It is deliberately never placed
// in the checkout or prompt; the runner uses it after the run as a coarse
// reference for counting modifications outside the upstream fix.
type Case struct {
	InstanceID       string `json:"instance_id"`
	Repo             string `json:"repo"`
	BaseCommit       string `json:"base_commit"`
	CreatedAt        string `json:"created_at,omitempty"`
	Version          string `json:"version,omitempty"`
	Difficulty       string `json:"difficulty,omitempty"`
	ProblemStatement string `json:"problem_statement"`
	Patch            string `json:"patch"`
	// CloneURL is an optional test/mirror override. Public datasets omit it,
	// in which case the runner uses the canonical GitHub repository URL.
	CloneURL string `json:"clone_url,omitempty"`
}

// LoadDataset reads the line-delimited fixed dataset. Strict field decoding is
// intentional: a typo in a generated dataset row should stop the benchmark
// rather than silently dropping oracle information used by the metrics.
func LoadDataset(path string) ([]Case, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	return ParseDataset(path, f)
}

// ParseDataset decodes one JSONL stream. The name is used only in errors so
// embedded datasets and on-disk files produce equally actionable messages.
func ParseDataset(name string, r io.Reader) ([]Case, error) {
	var cases []Case
	scanner := bufio.NewScanner(r)
	// Problem statements and gold patches are small but not tiny; the default
	// 64 KiB scanner limit is too close to legitimate row sizes for comfort.
	scanner.Buffer(make([]byte, 64*1024), 4*1024*1024)
	line := 0
	for scanner.Scan() {
		line++
		if strings.TrimSpace(scanner.Text()) == "" {
			continue
		}
		var c Case
		dec := json.NewDecoder(strings.NewReader(scanner.Text()))
		dec.DisallowUnknownFields()
		if err := dec.Decode(&c); err != nil {
			return nil, fmt.Errorf("%s:%d: decode case: %w", name, line, err)
		}
		if c.InstanceID == "" || c.Repo == "" || c.BaseCommit == "" || c.ProblemStatement == "" || c.Patch == "" {
			return nil, fmt.Errorf("%s:%d: instance_id, repo, base_commit, problem_statement and patch are required", name, line)
		}
		if strings.ContainsAny(c.InstanceID, `/\\`) || filepath.IsAbs(c.InstanceID) || c.InstanceID == "." || c.InstanceID == ".." {
			return nil, fmt.Errorf("%s:%d: instance id %q is not a safe artifact name", name, line, c.InstanceID)
		}
		cases = append(cases, c)
	}
	if err := scanner.Err(); err != nil {
		return nil, err
	}
	if len(cases) == 0 {
		return nil, fmt.Errorf("%s contains no evaluation cases", name)
	}
	return cases, nil
}

// SelectCases filters a dataset while preserving dataset order. Evaluation
// summaries must be deterministic, so this function does not sort or otherwise
// depend on map iteration order.
func SelectCases(cases []Case, ids []string) ([]Case, error) {
	if len(ids) == 0 {
		return append([]Case(nil), cases...), nil
	}
	want := map[string]bool{}
	for _, id := range ids {
		want[id] = true
	}
	selected := make([]Case, 0, len(ids))
	for _, c := range cases {
		if want[c.InstanceID] {
			selected = append(selected, c)
			delete(want, c.InstanceID)
		}
	}
	if len(want) != 0 {
		missing := make([]string, 0, len(want))
		for id := range want {
			missing = append(missing, id)
		}
		sort.Strings(missing)
		return nil, fmt.Errorf("unknown instance ids: %s", strings.Join(missing, ", "))
	}
	return selected, nil
}
