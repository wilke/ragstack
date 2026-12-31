// Command ragstack-load measures latency and throughput of POST /v1/retrieve
// (optionally /v1/query) against one base URL. See docs/design/go-api-phase1.md
// section 6.4. Running it against a live tenant is an operator action.
package main

import (
	"os"

	"github.com/ragstack/ragstack/internal/loadtool"
)

func main() {
	os.Exit(loadtool.Main(os.Args[1:], os.Stdout, os.Stderr, os.Getenv))
}
