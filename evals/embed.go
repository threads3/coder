// Package evals exposes coder's fixed evaluation datasets to the CLI without
// requiring the caller to run from the repository checkout.
package evals

import _ "embed"

// SWEBenchLite50JSONL is the fixed fifty-instance smoke slice documented in
// docs/eval-v0.md. It is embedded because the benchmark must remain available
// after the coder binary is installed outside its source repository.
//
//go:embed swebench_lite50.jsonl
var SWEBenchLite50JSONL []byte
