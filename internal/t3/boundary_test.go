package t3

import (
	"bytes"
	"encoding/json"
	"io"
	"os/exec"
	"strings"
	"testing"
)

func TestExperimentalImportBoundary(t *testing.T) {
	cmd := exec.Command("go", "list", "-json", "./...")
	cmd.Dir = "../.."
	out, err := cmd.Output()
	if err != nil {
		t.Fatalf("go list: %v: %s", err, out)
	}
	type pkg struct {
		ImportPath                         string
		Imports, TestImports, XTestImports []string
	}
	dec := json.NewDecoder(bytes.NewReader(out))
	const adapter = "github.com/threads3/coder/internal/t3"
	const experimental = "github.com/threads3/threads3/x/"
	seenAdapter := false
	for {
		var p pkg
		if err := dec.Decode(&p); err != nil {
			if err == io.EOF {
				break
			}
			t.Fatal(err)
		}
		for _, imports := range [][]string{p.Imports, p.TestImports, p.XTestImports} {
			for _, i := range imports {
				if !strings.HasPrefix(i, experimental) {
					continue
				}
				if p.ImportPath != adapter {
					t.Errorf("%s imports %s; only %s may import threads3/x/*", p.ImportPath, i, adapter)
				} else {
					seenAdapter = true
				}
			}
		}
	}
	if !seenAdapter {
		t.Fatal("go list did not exercise the adapter boundary")
	}
}
