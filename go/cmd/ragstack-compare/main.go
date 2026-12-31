// ragstack-compare runs the same read requests against a tenant's Python API
// and a Go API on the same stores and reports where they differ
// (docs/design/go-api-phase1.md section 6.3, step P24).
//
//	ragstack-compare run --python-url URL --go-url URL --key-file FILE --queries FILE.jsonl [flags]
//	ragstack-compare generate --texts FILE --collections a,b --principals admin,owner [flags] > queries.jsonl
//
// Exit status: 0 every request equal under the rule; 1 gate failed; 2 usage,
// input or precondition refusal. Keys come only from --key-file and are never
// printed; the report carries fingerprints.
package main

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/ragstack/ragstack/internal/tenantapi/compare"
)

const (
	exitOK    = 0
	exitFail  = 1
	exitUsage = 2
)

func main() { os.Exit(realMain(os.Args[1:], os.Stdout, os.Stderr)) }

func realMain(args []string, stdout, stderr io.Writer) int {
	if len(args) > 0 && args[0] == "generate" {
		return generate(args[1:], stdout, stderr)
	}
	if len(args) > 0 && args[0] == "run" {
		args = args[1:]
	}
	return run(args, stdout, stderr)
}

func run(args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("run", flag.ContinueOnError)
	fs.SetOutput(stderr)
	pyURL := fs.String("python-url", "", "base URL of the Python API (side A, the baseline)")
	goURL := fs.String("go-url", "", "base URL of the Go API (side B)")
	keyFile := fs.String("key-file", "", "0600 file of name=key lines (keys are never accepted on the command line)")
	queries := fs.String("queries", "", "JSONL request file: {id, op, principal, body} per line")
	out := fs.String("out", "results.jsonl", "per-request results (JSONL)")
	summaryOut := fs.String("summary-json", "", "also write the summary as JSON to this file")
	admin := fs.String("admin-principal", "admin", "key-file name used for the Go side's GET /v1/config check")
	conc := fs.Int("concurrency", 1, "requests in flight (each request's calls stay sequential)")
	repeat := fs.Int("repeat", 2, "rounds per request; >= 2 enables the Python self-consistency pass")
	eps := fs.Float64("score-epsilon", compare.DefaultEpsilons.Fused, "tie/score tolerance for fused (RRF) scores")
	reps := fs.Float64("rerank-score-epsilon", compare.DefaultEpsilons.Rerank, "tie/score tolerance when a reranker scored the response")
	skipGen := fs.Bool("skip-generation", true, "send query ops to /v1/retrieve (false: /v1/query, sources compared, answer ignored)")
	maxTopK := fs.Int("max-top-k", 100, "largest top_k the cutoff re-request may use (the tenant's MAX_TOP_K)")
	maxUnstable := fs.Float64("max-unstable", 0.01, "largest tolerated fraction of unstable_baseline requests")
	timeout := fs.Duration("timeout", 120*time.Second, "per-call HTTP timeout")
	if err := fs.Parse(args); err != nil {
		return exitUsage
	}
	if fs.NArg() > 0 {
		// Never echo them: a mistyped invocation may carry a key.
		fmt.Fprintf(stderr, "%d unexpected positional argument(s); keys are read from --key-file only\n", fs.NArg())
		return exitUsage
	}
	if *pyURL == "" || *goURL == "" || *keyFile == "" || *queries == "" {
		fmt.Fprintln(stderr, "--python-url, --go-url, --key-file and --queries are required")
		fs.Usage()
		return exitUsage
	}
	keys, err := compare.LoadKeyFile(*keyFile)
	if err != nil {
		fmt.Fprintln(stderr, err)
		return exitUsage
	}
	qf, err := os.Open(*queries)
	if err != nil {
		fmt.Fprintln(stderr, err)
		return exitUsage
	}
	reqs, err := compare.LoadQueries(qf)
	qf.Close()
	if err != nil {
		fmt.Fprintln(stderr, err)
		return exitUsage
	}
	if len(reqs) == 0 {
		fmt.Fprintln(stderr, "the query file holds no requests")
		return exitUsage
	}
	r, err := compare.NewRunner(compare.Config{
		PythonURL: *pyURL, GoURL: *goURL, Keys: keys, AdminPrincipal: *admin,
		Concurrency: *conc, Repeat: *repeat,
		Epsilons:       compare.Epsilons{Fused: *eps, Rerank: *reps},
		SkipGeneration: *skipGen, MaxTopK: *maxTopK, MaxUnstable: *maxUnstable, Timeout: *timeout,
	})
	if err != nil {
		fmt.Fprintln(stderr, err)
		return exitUsage
	}
	ctx := context.Background()
	pf, err := r.Preflight(ctx, compare.Principals(reqs, keys))
	if err != nil {
		fmt.Fprintln(stderr, "refused:", err)
		return exitUsage
	}
	recs := r.Run(ctx, reqs)
	sum := r.Summarize(reqs, recs, pf)
	if err := writeFile(*out, func(w io.Writer) error { return compare.WriteRecords(w, recs) }); err != nil {
		fmt.Fprintln(stderr, err)
		return exitFail
	}
	if *summaryOut != "" {
		if err := writeFile(*summaryOut, func(w io.Writer) error {
			enc := json.NewEncoder(w)
			enc.SetIndent("", "  ")
			return enc.Encode(sum)
		}); err != nil {
			fmt.Fprintln(stderr, err)
			return exitFail
		}
	}
	fmt.Fprint(stdout, compare.FormatSummary(sum))
	fmt.Fprintf(stdout, "results: %s\n", *out)
	if !sum.Pass {
		return exitFail
	}
	return exitOK
}

func writeFile(path string, fn func(io.Writer) error) error {
	f, err := os.OpenFile(path, os.O_CREATE|os.O_TRUNC|os.O_WRONLY, 0o644)
	if err != nil {
		return err
	}
	w := bufio.NewWriter(f)
	if err := fn(w); err != nil {
		f.Close()
		return err
	}
	if err := w.Flush(); err != nil {
		f.Close()
		return err
	}
	return f.Close()
}

type listFlag []string

func (l *listFlag) String() string     { return strings.Join(*l, ";") }
func (l *listFlag) Set(v string) error { *l = append(*l, v); return nil }

func generate(args []string, stdout, stderr io.Writer) int {
	spec := compare.DefaultGenSpec()
	fs := flag.NewFlagSet("generate", flag.ContinueOnError)
	fs.SetOutput(stderr)
	texts := fs.String("texts", "", "file with one query text per line (a gate run needs at least 200)")
	colls := fs.String("collections", "", "comma-separated collections, each queried alone")
	var multi listFlag
	fs.Var(&multi, "multi", "comma-separated multi-collection set (repeat the flag; the plan asks for two)")
	principals := fs.String("principals", "", "comma-separated key-file names, one per principal class")
	filters := fs.String("filters", "", "JSON file holding an array of filter objects (default: [{}], no filter)")
	modes := fs.String("modes", strings.Join(spec.Modes, ","), "retrieval modes")
	topKs := fs.String("top-k", "5,20,100", "top_k values")
	windows := fs.String("context-window", "0,1", "context_window values")
	rerank := fs.Bool("rerank", false, "add rerank true and false (tenants with a reranker); otherwise rerank stays null")
	op := fs.String("op", compare.OpRetrieve, "retrieve or query")
	if err := fs.Parse(args); err != nil {
		return exitUsage
	}
	var err error
	if spec.Texts, err = readLines(*texts); err != nil {
		fmt.Fprintln(stderr, err)
		return exitUsage
	}
	spec.Op, spec.Rerank = *op, *rerank
	spec.Collections = splitList(*colls)
	for _, m := range multi {
		spec.MultiSets = append(spec.MultiSets, splitList(m))
	}
	spec.Principals = splitList(*principals)
	spec.Modes = splitList(*modes)
	if spec.TopKs, err = splitInts(*topKs); err == nil {
		spec.ContextWindows, err = splitInts(*windows)
	}
	if err != nil {
		fmt.Fprintln(stderr, err)
		return exitUsage
	}
	if *filters != "" {
		b, err := os.ReadFile(*filters)
		if err == nil {
			spec.Filters = nil
			err = json.Unmarshal(b, &spec.Filters)
		}
		if err != nil {
			fmt.Fprintln(stderr, "filters:", err)
			return exitUsage
		}
	}
	if len(spec.Texts) < 200 {
		fmt.Fprintf(stderr, "warning: %d query texts; a switch-gate run needs at least 200\n", len(spec.Texts))
	}
	w := bufio.NewWriter(stdout)
	n, err := compare.Generate(spec, w)
	if ferr := w.Flush(); err == nil {
		err = ferr
	}
	if err != nil {
		fmt.Fprintln(stderr, err)
		if errors.Is(err, io.ErrShortWrite) {
			return exitFail
		}
		return exitUsage
	}
	fmt.Fprintf(stderr, "generated %d requests\n", n)
	return exitOK
}

func readLines(path string) ([]string, error) {
	if path == "" {
		return nil, fmt.Errorf("--texts is required")
	}
	b, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	var out []string
	for _, l := range strings.Split(string(b), "\n") {
		if l = strings.TrimSpace(l); l != "" {
			out = append(out, l)
		}
	}
	return out, nil
}

func splitList(s string) []string {
	var out []string
	for _, p := range strings.Split(s, ",") {
		if p = strings.TrimSpace(p); p != "" {
			out = append(out, p)
		}
	}
	return out
}

func splitInts(s string) ([]int, error) {
	var out []int
	for _, p := range splitList(s) {
		n, err := strconv.Atoi(p)
		if err != nil {
			return nil, fmt.Errorf("not an integer: %q", p)
		}
		out = append(out, n)
	}
	return out, nil
}
