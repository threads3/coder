// Command fixture renders the handoff exercise with Coder's report template.
// It reads only the synthetic page data on stdin. Never load a submission here.
package main

import (
	"encoding/json"
	"log"
	"os"

	"github.com/threads3/coder/internal/report"
)

func main() {
	var page report.Page
	if err := json.NewDecoder(os.Stdin).Decode(&page); err != nil {
		log.Fatal(err)
	}
	data, err := report.Render(page)
	if err != nil {
		log.Fatal(err)
	}
	if _, err := os.Stdout.Write(data); err != nil {
		log.Fatal(err)
	}
}
