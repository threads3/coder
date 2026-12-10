package safety

import (
	"path/filepath"
	"strings"
)

// SensitiveWorkspaceFile reports whether a slash- or platform-separated
// workspace-relative path names a file that commonly carries credentials.
// The matcher intentionally uses filenames rather than file contents: it must
// classify a path before any bytes are exposed to the model.
//
// This is a guardrail for common layouts, not proof that every secret in a
// repository has been found. User file rules remain the extension point for
// project-specific secret locations.
func SensitiveWorkspaceFile(rel string) bool {
	slash := filepath.ToSlash(rel)
	if slash == "" || strings.HasSuffix(slash, "/") {
		return false
	}
	base := slash
	if i := strings.LastIndexByte(slash, '/'); i >= 0 {
		base = slash[i+1:]
	}
	lowerBase := strings.ToLower(base)
	lowerPath := strings.ToLower(slash)

	// Environment files frequently contain service credentials. Only explicit
	// example/template files are exempted; .env.test and .env.local commonly
	// still contain real secrets and therefore remain protected.
	if lowerBase == ".env" || strings.HasPrefix(lowerBase, ".env.") {
		switch lowerBase {
		case ".env.example", ".env.sample", ".env.template":
			return false
		default:
			return true
		}
	}

	// Private-key and credential-store filenames. Public keys (.pub) and
	// certificates without private key material are intentionally not matched.
	switch lowerBase {
	case "id_rsa", "id_dsa", "id_ecdsa", "id_ed25519",
		".netrc", ".npmrc", ".pypirc", ".git-credentials":
		return true
	case "credentials":
		return strings.HasSuffix(lowerPath, "/.aws/credentials") || lowerPath == ".aws/credentials"
	case "config":
		return strings.HasSuffix(lowerPath, "/.kube/config") || lowerPath == ".kube/config"
	case "config.json":
		return strings.HasSuffix(lowerPath, "/.docker/config.json") || lowerPath == ".docker/config.json"
	}
	switch strings.ToLower(filepath.Ext(lowerBase)) {
	case ".pem", ".key", ".p12", ".pfx":
		return true
	}
	return false
}
