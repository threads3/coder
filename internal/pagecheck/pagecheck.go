// Package pagecheck drives a fresh, operator-provided browser on a finite
// snapshot of a local page. It never starts a server or exposes a shell.
package pagecheck

import (
	"bytes"
	"context"
	_ "embed"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"
)

//go:embed driver.cjs
var driver string

const MaxBytes = 2 << 20

type Step struct {
	Action   string `json:"action" desc:"One of select, fill, check, uncheck, click, inspect, download, resize"`
	Selector string `json:"selector,omitempty" desc:"Required CSS selector except for resize. Use a single control for actions or a region for inspect."`
	Width    int    `json:"width,omitempty" desc:"For resize only, new viewport width in CSS pixels (320 to 1920). Keep the same page and filters."`
	Value    string `json:"value,omitempty" desc:"Option value or label for select, text for fill"`
}

type Input struct {
	Path   string   `json:"path" desc:"Workspace-root .html file to load"`
	Assets []string `json:"assets,omitempty" desc:"List EVERY required local .js or .css file by workspace-root name. No directories or URLs."`
	Width  int      `json:"width,omitempty" desc:"Initial viewport width from 320 to 1920 CSS pixels (default 1280)"`
	Steps  []Step   `json:"steps,omitempty" desc:"At most 16 UI steps. Use download instead of click on export controls. Inspect may match multiple elements."`
}

// Validate bounds the driver request before opening any files.
func (in Input) Validate() error {
	if len(in.Assets) > 12 || len(in.Steps) > 16 || (in.Width != 0 && (in.Width < 320 || in.Width > 1920)) {
		return errors.New("use at most 12 assets and 16 steps at a width of 320–1920")
	}
	seen := make(map[string]bool)
	for i, name := range append([]string{in.Path}, in.Assets...) {
		if seen[name] {
			return errors.New("supply distinct filenames")
		}
		seen[name] = true
		ext := strings.ToLower(filepath.Ext(name))
		if name == "" || len(name) > 255 || filepath.Base(name) != name || !filepath.IsLocal(name) ||
			strings.HasPrefix(name, ".") || strings.ContainsAny(name, "/\\:\r\n\x00?#%") ||
			(i == 0 && ext != ".html" && ext != ".htm") || (i > 0 && ext != ".js" && ext != ".css") {
			return errors.New("supply a workspace-root HTML file and explicit JS or CSS assets only")
		}
	}
	downloads := 0
	for i, s := range in.Steps {
		if s.Action == "resize" {
			if s.Width < 320 || s.Width > 1920 || s.Selector != "" || s.Value != "" {
				return fmt.Errorf("step %d: resize takes only a width of 320–1920 CSS pixels", i+1)
			}
			continue
		}
		if s.Width != 0 {
			return fmt.Errorf("step %d: only resize takes a width", i+1)
		}
		if len(s.Selector) > 240 || strings.TrimSpace(s.Selector) == "" || strings.Contains(s.Selector, ">>") || len(s.Value) > 512 {
			return fmt.Errorf("step %d needs a short CSS selector and optional short value", i+1)
		}
		switch s.Action {
		case "select", "fill", "check", "uncheck", "click", "inspect":
		case "download":
			downloads++
		default:
			return fmt.Errorf("unsupported browser action at step %d", i+1)
		}
	}
	if downloads > 5 {
		return errors.New("use at most five download actions per check")
	}
	return nil
}

// Runner contains trusted host configuration only. Never resolve Node packages
// against the project or let a model select a browser binary.
type Runner struct {
	node, module, browser string
}

// FromEnvironment is explicitly opt-in. Installing Playwright in a checkout
// or setting a task-local PATH cannot enable the helper.
func FromEnvironment(workdir string) (Runner, bool) {
	module := os.Getenv("CODER_BROWSER_PLAYWRIGHT")
	browser := os.Getenv("CODER_BROWSER_EXECUTABLE")
	if module == "" || browser == "" {
		return Runner{}, false
	}
	node, err := exec.LookPath("node")
	if err != nil {
		return Runner{}, false
	}
	root, err := filepath.EvalSymlinks(workdir)
	if err != nil {
		return Runner{}, false
	}
	resolve := func(name string, dir bool) (string, bool) {
		if !filepath.IsAbs(name) {
			return "", false
		}
		path, err := filepath.EvalSymlinks(name)
		if err != nil {
			return "", false
		}
		if rel, err := filepath.Rel(root, path); err == nil && filepath.IsLocal(rel) {
			return "", false
		}
		st, err := os.Stat(path)
		return path, err == nil && ((dir && st.IsDir()) || (!dir && st.Mode().IsRegular()))
	}
	node, ok := resolve(node, false)
	if !ok {
		return Runner{}, false
	}
	module, ok = resolve(module, true)
	if !ok {
		return Runner{}, false
	}
	browser, ok = resolve(browser, false)
	if !ok {
		return Runner{}, false
	}
	return Runner{node: node, module: module, browser: browser}, true
}

type request struct {
	Input
	Files map[string][]byte `json:"files"`
}

// Run sends bytes over stdin. The driver has no workspace paths, service
// token, model credentials, user browser profile or inherited Node settings.
func (r Runner) Run(ctx context.Context, in Input, files map[string][]byte) (string, error) {
	if err := in.Validate(); err != nil {
		return "", err
	}
	remaining := MaxBytes
	for _, name := range append([]string{in.Path}, in.Assets...) {
		body, ok := files[name]
		if !ok {
			return "", errors.New("a declared file is missing")
		}
		remaining -= len(body)
	}
	if len(files) != 1+len(in.Assets) || remaining < 0 {
		return "", errors.New("provide distinct files totaling at most 2 MiB")
	}
	if err := ctx.Err(); err != nil {
		return "", err
	}
	if r.node == "" || r.module == "" || r.browser == "" {
		return "", errors.New("no browser configured")
	}
	raw, err := json.Marshal(request{Input: in, Files: files})
	if err != nil {
		return "", err
	}
	tmp, err := os.MkdirTemp("", "coder-check-")
	if err != nil {
		return "", errors.New("cannot create browser scratch directory")
	}
	defer os.RemoveAll(tmp)
	ctx, cancel := context.WithTimeout(ctx, 35*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, r.node, "--no-addons", "-e", driver, r.module, r.browser)
	cmd.Dir = tmp
	cmd.Env = []string{"HOME=" + tmp, "TMPDIR=" + tmp, "TMP=" + tmp, "TEMP=" + tmp, "USERPROFILE=" + tmp,
		"XDG_CACHE_HOME=" + tmp, "XDG_CONFIG_HOME=" + tmp, "LANG=en_US.UTF-8", "PATH=/usr/bin:/bin"}
	cmd.Stdin = bytes.NewReader(raw)
	cmd.WaitDelay = 2 * time.Second
	var out bytes.Buffer
	cmd.Stdout = &out
	if err := cmd.Run(); err != nil {
		if ctx.Err() != nil {
			return "", ctx.Err()
		}
		return "", errors.New("offline browser unavailable. Check the configured Node, Playwright and Chromium installation and sandbox support")
	}
	var status struct {
		OK bool `json:"ok"`
	}
	if out.Len() > 64<<10 || json.Unmarshal(out.Bytes(), &status) != nil {
		return "", errors.New("browser returned an invalid or oversized observation")
	}
	if !status.OK {
		return "", errors.New(out.String())
	}
	return out.String(), nil
}
