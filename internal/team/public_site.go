package team

import (
	"bytes"
	_ "embed"
	"html/template"
	"net/http"
	"strings"
)

// Only this explicitly public, plain-text subset is passed to the template.
// No configuration files, session state, team names or custom markup are served.
type publicSite struct {
	Name        string `json:"name"`
	Language    string `json:"language"`
	Description string `json:"description"`
	Contact     string `json:"contact"`
	Privacy     string `json:"privacy"`
	Terms       string `json:"terms"`
}

func (s publicSite) valid() bool {
	return label(s.Name) && (s.Language == "en" || s.Language == "zh-CN") &&
		validMailbox(s.Contact) && strings.TrimSpace(s.Description) != "" &&
		strings.TrimSpace(s.Privacy) != "" && strings.TrimSpace(s.Terms) != ""
}

//go:embed public_site.html
var siteHTML string

var sitePage = template.Must(template.New("site").Parse(siteHTML))

func (s publicSite) serve(w http.ResponseWriter, r *http.Request, page string) {
	view := struct {
		Site                                              publicSite
		Page, Nonce, About, Privacy, Terms, Open, Support string
	}{s, page, opaque(16), "About", "Privacy policy", "Terms of service", "Open Coder", "Contact"}
	if s.Language == "zh-CN" {
		view.About, view.Privacy, view.Terms, view.Open, view.Support = "产品介绍", "隐私政策", "服务条款", "打开 Coder", "联系邮箱"
	}
	var body bytes.Buffer
	if err := sitePage.Execute(&body, view); err != nil {
		failure(w, err)
		return
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Header().Set("Content-Language", s.Language)
	w.Header().Set("Content-Security-Policy", "default-src 'none'; style-src 'nonce-"+view.Nonce+"'; frame-ancestors 'none'; form-action 'none'; base-uri 'none'")
	if r.Method != http.MethodHead {
		_, _ = w.Write(body.Bytes())
	}
}
