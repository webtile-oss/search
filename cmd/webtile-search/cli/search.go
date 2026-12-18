package cli

import (
	"bufio"
	"bytes"
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"strings"
	"time"
	"unicode/utf16"

	"github.com/webtile-oss/search/internal/brand"
	"github.com/webtile-oss/search/internal/daemon"
	"github.com/webtile-oss/search/internal/engine"
	"github.com/webtile-oss/search/internal/serr"
)

const maxBatchInputBytes = 1 << 20

func runSearch(ctx context.Context, args []string, stdin io.Reader, stdout, stderr io.Writer, rt Runtime) int {
	fs := flag.NewFlagSet(brand.BinaryName+" search", flag.ContinueOnError)
	fs.SetOutput(stderr)
	fs.Usage = func() { printSubcommandUsage(stderr, "search [flags] <query | ->", fs) }

	vertical := fs.String("vertical", string(engine.VerticalAuto), "search vertical (auto, web, code, packages, papers, discussions, reference, docs, news)")
	maxResults := fs.Int("max-results", 10, "maximum results to return (1..50)")
	timeRange := fs.String("time-range", string(engine.TimeRangeAny), "recency filter: any, day, week, month, year")
	var includeDomains csvStringList
	var excludeDomains csvStringList
	var includeEngines csvStringList
	var excludeEngines csvStringList
	fs.Var(&includeDomains, "include-domain", "restrict results to domain(s) (repeatable or comma-separated)")
	fs.Var(&excludeDomains, "exclude-domain", "exclude domain(s) from results (repeatable or comma-separated)")
	fs.Var(&includeEngines, "engine", "include only specific engine ID(s) (repeatable or comma-separated)")
	fs.Var(&excludeEngines, "exclude-engine", "exclude specific engine ID(s) (repeatable or comma-separated)")
	language := fs.String("language", "", "preferred language code")
	region := fs.String("region", "", "preferred region code")
	safeSearch := fs.String("safe-search", string(engine.SafeSearchModerate), "safe-search filter: off, moderate, strict")
	maxSnippet := fs.Int("max-snippet-chars", 320, "maximum characters per snippet (80..2000)")
	maxResponse := fs.Int("max-response-chars", 24000, "maximum total response characters (2000..100000)")
	var timeout msTimeoutFlag = 8000
	fs.Var(&timeout, "timeout", "request timeout in ms (e.g. 8000) or duration (e.g. 8s)")
	noCache := fs.Bool("no-cache", false, "bypass in-memory result cache")
	batchPath := fs.String("batch", "", "run batch queries from JSON/line file (or - for stdin)")
	spill := fs.Bool("spill", false, "spill large batch responses (>80k chars) to files")
	strict := fs.Bool("strict", false, "exit 3 when search returns partial results")
	asJSON := fs.Bool("json", false, "output structured JSON")
	standalone := fs.Bool("standalone", false, "run in-process without connecting to or starting a daemon")
	cfgFlags := bindCommonConfigFlags(fs, true)

	pos, err := parseArgs(fs, args)
	if err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return ExitOK
		}
		return ExitUsage
	}

	explicit := visitedFlags(fs)
	if err := validateMaxResultsFlag(explicit["max-results"], *maxResults); err != nil {
		_, _ = fmt.Fprintf(stderr, "%s: %v\n", brand.BinaryName, err)
		errorFailureJSON(stdout, *asJSON, serr.CodeInvalidRequest, err)
		return ExitUsage
	}
	cfg, err := cfgFlags.resolve(fs, *standalone)
	if err != nil {
		_, _ = fmt.Fprintf(stderr, "%s: %v\n", brand.BinaryName, err)
		errorFailureJSON(stdout, *asJSON, serr.CodeInternal, err)
		return ExitUsage
	}

	if explicit["batch"] && strings.TrimSpace(*batchPath) == "" {
		_, _ = fmt.Fprintf(stderr, "%s: --batch requires a file path or -\n", brand.BinaryName)
		writeFailureJSON(stdout, *asJSON, serr.CodeInvalidRequest, "--batch requires a file path or -")
		return ExitUsage
	}

	if strings.TrimSpace(*batchPath) != "" {
		if len(pos) > 0 {
			_, _ = fmt.Fprintf(stderr, "%s: --batch does not accept positional query arguments\n", brand.BinaryName)
			writeFailureJSON(stdout, *asJSON, serr.CodeInvalidRequest, "--batch does not accept positional query arguments")
			return ExitUsage
		}
		batchReq, err := readBatchInput(*batchPath, stdin)
		if err != nil {
			_, _ = fmt.Fprintf(stderr, "%s: %v\n", brand.BinaryName, err)
			errorFailureJSON(stdout, *asJSON, serr.CodeInvalidRequest, err)
			return ExitUsage
		}
		if explicit["vertical"] {
			batchReq.Vertical = engine.Vertical(strings.ToLower(strings.TrimSpace(*vertical)))
		}
		if explicit["max-results"] {
			batchReq.MaxResults = *maxResults
		}
		if explicit["time-range"] {
			batchReq.TimeRange = engine.TimeRange(strings.ToLower(strings.TrimSpace(*timeRange)))
		}
		if len(includeDomains) > 0 {
			batchReq.IncludeDomains = includeDomains
		}
		if len(excludeDomains) > 0 {
			batchReq.ExcludeDomains = excludeDomains
		}
		if len(includeEngines) > 0 {
			batchReq.IncludeEngines = includeEngines
		}
		if len(excludeEngines) > 0 {
			batchReq.ExcludeEngines = excludeEngines
		}
		if explicit["timeout"] {
			batchReq.TimeoutMs = int(timeout)
		}
		if explicit["no-cache"] {
			batchReq.NoCache = *noCache
		}
		if explicit["spill"] {
			v := *spill
			batchReq.SpillToFiles = &v
		}
		if err := batchReq.ApplyDefaults(*spill); err != nil {
			_, _ = fmt.Fprintf(stderr, "%s: %v\n", brand.BinaryName, err)
			errorFailureJSON(stdout, *asJSON, serr.CodeInternal, err)
			return ExitUsage
		}
		if err := validateBatchEngineLists(batchReq); err != nil {
			_, _ = fmt.Fprintf(stderr, "%s: %v\n", brand.BinaryName, err)
			errorFailureJSON(stdout, *asJSON, serr.CodeInternal, err)
			return ExitUsage
		}
		if rt == nil {
			_, _ = fmt.Fprintf(stderr, "%s: runtime is not configured\n", brand.BinaryName)
			writeFailureJSON(stdout, *asJSON, serr.CodeInternal, "runtime is not configured")
			return ExitFailure
		}
		svc, cleanup, err := rt.GetService(ctx, cfg, *standalone)
		if err != nil {
			_, _ = fmt.Fprintf(stderr, "%s: %v\n", brand.BinaryName, err)
			errorFailureJSON(stdout, *asJSON, serr.CodeInternal, err)
			return exitForError(ctx, err)
		}
		if cleanup != nil {
			defer cleanup()
		}
		res, err := svc.SearchBatch(ctx, batchReq)
		if err != nil {
			_, _ = fmt.Fprintf(stderr, "%s: %v\n", brand.BinaryName, err)
			errorFailureJSON(stdout, *asJSON, serr.CodeInternal, err)
			return exitForError(ctx, err)
		}
		if *asJSON {
			if err := writeJSON(stdout, res); err != nil {
				_, _ = fmt.Fprintf(stderr, "%s: encode json: %v\n", brand.BinaryName, err)
				return ExitFailure
			}
		} else {
			printBatchText(stdout, res)
		}
		if res.Succeeded == 0 && res.Partial == 0 && res.Failed > 0 {
			return ExitFailure
		}
		if res.Failed > 0 && (res.Succeeded > 0 || res.Partial > 0) {
			return ExitPartial
		}
		if *strict && res.Partial > 0 {
			return ExitPartial
		}
		return ExitOK
	}

	if len(pos) == 0 {
		_, _ = fmt.Fprintf(stderr, "%s: search requires a query (or - for stdin, or --batch)\n", brand.BinaryName)
		writeFailureJSON(stdout, *asJSON, serr.CodeInvalidRequest, "search requires a query (or - for stdin, or --batch)")
		return ExitUsage
	}
	var queryText string
	if len(pos) == 1 && pos[0] == "-" {
		var err error
		queryText, err = readStdinQuery(ctx, stdin)
		if err != nil {
			_, _ = fmt.Fprintf(stderr, "%s: read stdin query: %v\n", brand.BinaryName, err)
			errorFailureJSON(stdout, *asJSON, serr.CodeInternal, err)
			return exitForError(ctx, err)
		}
	} else {
		queryText = strings.TrimSpace(strings.Join(pos, " "))
	}

	q := engine.Query{
		Query:            queryText,
		Vertical:         engine.Vertical(strings.ToLower(strings.TrimSpace(*vertical))),
		MaxResults:       *maxResults,
		TimeRange:        engine.TimeRange(strings.ToLower(strings.TrimSpace(*timeRange))),
		IncludeDomains:   includeDomains,
		ExcludeDomains:   excludeDomains,
		IncludeEngines:   includeEngines,
		ExcludeEngines:   excludeEngines,
		Language:         strings.TrimSpace(*language),
		Region:           strings.TrimSpace(*region),
		SafeSearch:       engine.SafeSearch(strings.ToLower(strings.TrimSpace(*safeSearch))),
		MaxSnippetChars:  *maxSnippet,
		MaxResponseChars: *maxResponse,
		TimeoutMs:        int(timeout),
		NoCache:          *noCache,
	}
	if err := q.ApplyDefaults(); err != nil {
		_, _ = fmt.Fprintf(stderr, "%s: %v\n", brand.BinaryName, err)
		errorFailureJSON(stdout, *asJSON, serr.CodeInternal, err)
		return ExitUsage
	}
	if err := validateEngineLists(q.IncludeEngines, q.ExcludeEngines); err != nil {
		_, _ = fmt.Fprintf(stderr, "%s: %v\n", brand.BinaryName, err)
		errorFailureJSON(stdout, *asJSON, serr.CodeInternal, err)
		return ExitUsage
	}

	if rt == nil {
		_, _ = fmt.Fprintf(stderr, "%s: runtime is not configured\n", brand.BinaryName)
		writeFailureJSON(stdout, *asJSON, serr.CodeInternal, "runtime is not configured")
		return ExitFailure
	}
	svc, cleanup, err := rt.GetService(ctx, cfg, *standalone)
	if err != nil {
		_, _ = fmt.Fprintf(stderr, "%s: %v\n", brand.BinaryName, err)
		errorFailureJSON(stdout, *asJSON, serr.CodeInternal, err)
		return exitForError(ctx, err)
	}
	if cleanup != nil {
		defer cleanup()
	}

	res, err := svc.Search(ctx, q)
	if err != nil {
		_, _ = fmt.Fprintf(stderr, "%s: %v\n", brand.BinaryName, err)
		errorFailureJSON(stdout, *asJSON, serr.CodeInternal, err)
		return exitForError(ctx, err)
	}
	if *asJSON {
		if err := writeJSON(stdout, res); err != nil {
			_, _ = fmt.Fprintf(stderr, "%s: encode json: %v\n", brand.BinaryName, err)
			return ExitFailure
		}
	} else {
		printSearchText(stdout, res)
	}
	if res.Status == engine.VerdictUnavailable {
		return ExitFailure
	}
	if *strict && res.Status == engine.VerdictPartial {
		return ExitPartial
	}
	return ExitOK
}

// validateMaxResultsFlag rejects an explicit --max-results outside 1 to 50. The engine reads 0 as "not set" and substitutes its
// default, so a 0 given on the command line would otherwise be ignored without a word.
func validateMaxResultsFlag(explicit bool, maxResults int) error {
	if !explicit || (maxResults >= 1 && maxResults <= 50) {
		return nil
	}
	return serr.New(serr.CodeInvalidRequest, "maxResults must be between 1 and 50")
}

func readStdinQuery(ctx context.Context, stdin io.Reader) (string, error) {
	if err := ctx.Err(); err != nil {
		return "", err
	}
	type readResult struct {
		data []byte
		err  error
	}
	ch := make(chan readResult, 1)
	go func() {
		data, err := io.ReadAll(io.LimitReader(stdin, 4096))
		ch <- readResult{data: data, err: err}
	}()
	select {
	case <-ctx.Done():
		return "", ctx.Err()
	case res := <-ch:
		if res.err != nil {
			return "", res.err
		}
		return strings.TrimSpace(string(res.data)), nil
	}
}

func validateBatchEngineLists(req engine.BatchRequest) error {
	if err := validateEngineLists(req.IncludeEngines, req.ExcludeEngines); err != nil {
		return err
	}
	for _, item := range req.Queries {
		if err := validateEngineLists(item.IncludeEngines, item.ExcludeEngines); err != nil {
			return err
		}
	}
	return nil
}

func validateEngineLists(include, exclude []string) error {
	if len(include) == 0 || len(exclude) == 0 {
		return nil
	}
	inc := make(map[string]bool, len(include))
	for _, e := range include {
		inc[strings.ToLower(strings.TrimSpace(e))] = true
	}
	for _, e := range exclude {
		if inc[strings.ToLower(strings.TrimSpace(e))] {
			return serr.New(serr.CodeInvalidFilter, fmt.Sprintf("engine %q appears in both --engine and --exclude-engine", e))
		}
	}
	return nil
}

func readBatchInput(path string, stdin io.Reader) (engine.BatchRequest, error) {
	var raw []byte
	var err error
	if path == "-" {
		raw, err = io.ReadAll(io.LimitReader(stdin, maxBatchInputBytes+1))
	} else {
		// os.Open accepts a directory on Windows, and the read then fails with "Incorrect function.", so the check is first.
		if info, statErr := os.Stat(path); statErr == nil && info.IsDir() {
			return engine.BatchRequest{}, serr.New(serr.CodeInvalidRequest, path+" is a directory")
		}
		f, openErr := os.Open(path) //nolint:gosec // Caller-specified --batch file path.
		if openErr != nil {
			return engine.BatchRequest{}, fmt.Errorf("read batch input: %w", openErr)
		}
		defer func() { _ = f.Close() }()
		raw, err = io.ReadAll(io.LimitReader(f, maxBatchInputBytes+1))
	}
	if err != nil {
		return engine.BatchRequest{}, fmt.Errorf("read batch input: %w", err)
	}
	if len(raw) > maxBatchInputBytes {
		return engine.BatchRequest{}, serr.New(serr.CodeBodyTooLarge, "batch input exceeds 1 MiB")
	}
	text, err := decodeBatchText(raw)
	if err != nil {
		return engine.BatchRequest{}, err
	}
	trimmed := bytes.TrimSpace(text)
	if len(trimmed) == 0 {
		return engine.BatchRequest{}, serr.New(serr.CodeInvalidRequest, "batch input is empty")
	}
	if trimmed[0] == '{' {
		var req engine.BatchRequest
		dec := json.NewDecoder(bytes.NewReader(trimmed))
		dec.DisallowUnknownFields()
		if err := dec.Decode(&req); err != nil {
			return engine.BatchRequest{}, serr.Wrap(serr.CodeInvalidRequest, "invalid batch JSON object", err)
		}
		var trailing any
		if err := dec.Decode(&trailing); !errors.Is(err, io.EOF) {
			return engine.BatchRequest{}, serr.New(serr.CodeInvalidRequest, "batch input must contain a single JSON object")
		}
		return req, nil
	}
	if trimmed[0] == '[' {
		var items []engine.BatchQueryItem
		dec := json.NewDecoder(bytes.NewReader(trimmed))
		dec.DisallowUnknownFields()
		if err := dec.Decode(&items); err != nil {
			return engine.BatchRequest{}, serr.Wrap(serr.CodeInvalidRequest, "invalid batch JSON array", err)
		}
		var trailing any
		if err := dec.Decode(&trailing); !errors.Is(err, io.EOF) {
			return engine.BatchRequest{}, serr.New(serr.CodeInvalidRequest, "batch input must contain a single JSON array")
		}
		return engine.BatchRequest{Queries: items}, nil
	}
	var items []engine.BatchQueryItem
	sc := bufio.NewScanner(bytes.NewReader(trimmed))
	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		items = append(items, engine.BatchQueryItem{Query: line})
	}
	if err := sc.Err(); err != nil {
		return engine.BatchRequest{}, err
	}
	return engine.BatchRequest{Queries: items}, nil
}

// Byte order marks that a batch file may start with. Windows PowerShell 5.1 writes UTF-16LE with a BOM for ">" and for
// Out-File, and Notepad writes UTF-8 with one.
var (
	utf8BOM    = []byte{0xEF, 0xBB, 0xBF}
	utf16LEBOM = []byte{0xFF, 0xFE}
	utf16BEBOM = []byte{0xFE, 0xFF}
)

// decodeBatchText returns the UTF-8 text of a batch file. It strips a UTF-8 byte order mark, and decodes UTF-16 that starts
// with its byte order mark. Text that still holds NUL bytes is refused: it is UTF-16 without a byte order mark, and a query
// with NUL characters would be sent to the engines.
func decodeBatchText(raw []byte) ([]byte, error) {
	switch {
	case bytes.HasPrefix(raw, utf8BOM):
		raw = raw[len(utf8BOM):]
	case bytes.HasPrefix(raw, utf16LEBOM):
		return decodeUTF16(raw[len(utf16LEBOM):], binary.LittleEndian)
	case bytes.HasPrefix(raw, utf16BEBOM):
		return decodeUTF16(raw[len(utf16BEBOM):], binary.BigEndian)
	}
	if bytes.IndexByte(raw, 0) >= 0 {
		return nil, serr.New(serr.CodeInvalidRequest, "batch input looks like UTF-16 without a byte order mark; save it as UTF-8")
	}
	return raw, nil
}

// decodeUTF16 converts the UTF-16 code units of raw, in the given byte order, to UTF-8. Text that holds a NUL character
// is refused, as it is in a file without a byte order mark: the engines would receive it.
func decodeUTF16(raw []byte, order binary.ByteOrder) ([]byte, error) {
	if len(raw)%2 != 0 {
		return nil, serr.New(serr.CodeInvalidRequest, "batch input is UTF-16 with an odd number of bytes")
	}
	units := make([]uint16, len(raw)/2)
	for i := range units {
		units[i] = order.Uint16(raw[2*i:])
	}
	text := []byte(string(utf16.Decode(units)))
	if bytes.IndexByte(text, 0) >= 0 {
		return nil, serr.New(serr.CodeInvalidRequest, "batch input holds NUL characters after its UTF-16 byte order mark; save it as UTF-8")
	}
	return text, nil
}

func runLookup(ctx context.Context, args []string, _ io.Reader, stdout, stderr io.Writer, rt Runtime) int {
	fs := flag.NewFlagSet(brand.BinaryName+" lookup", flag.ContinueOnError)
	fs.SetOutput(stderr)
	fs.Usage = func() { printSubcommandUsage(stderr, "lookup [flags] <kind> <target>", fs) }

	ecosystem := fs.String("ecosystem", "", "package ecosystem: npm, pypi, cargo, or go")
	var timeout msTimeoutFlag = 8000
	fs.Var(&timeout, "timeout", "request timeout in ms (e.g. 8000) or duration (e.g. 8s)")
	maxChars := fs.Int("max-chars", 12000, "maximum response characters (1000..30000)")
	noCache := fs.Bool("no-cache", false, "bypass in-memory result cache")
	asJSON := fs.Bool("json", false, "output structured JSON")
	standalone := fs.Bool("standalone", false, "run in-process without connecting to or starting a daemon")
	cfgFlags := bindCommonConfigFlags(fs, true)

	pos, err := parseArgs(fs, args)
	if err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return ExitOK
		}
		return ExitUsage
	}
	if len(pos) != 2 {
		_, _ = fmt.Fprintf(stderr, "%s: lookup requires <kind> <target> (kinds: package, repo, paper, wiki, llms_txt)\n", brand.BinaryName)
		writeFailureJSON(stdout, *asJSON, serr.CodeInvalidRequest, "lookup requires <kind> <target> (kinds: package, repo, paper, wiki, llms_txt)")
		return ExitUsage
	}

	cfg, err := cfgFlags.resolve(fs, *standalone)
	if err != nil {
		_, _ = fmt.Fprintf(stderr, "%s: %v\n", brand.BinaryName, err)
		errorFailureJSON(stdout, *asJSON, serr.CodeInternal, err)
		return ExitUsage
	}

	req := engine.LookupRequest{
		Kind:      engine.LookupKind(strings.ToLower(strings.TrimSpace(pos[0]))),
		Target:    pos[1],
		Ecosystem: strings.TrimSpace(*ecosystem),
		TimeoutMs: int(timeout),
		MaxChars:  *maxChars,
		NoCache:   *noCache,
	}
	if err := req.ApplyDefaults(); err != nil {
		_, _ = fmt.Fprintf(stderr, "%s: %v\n", brand.BinaryName, err)
		errorFailureJSON(stdout, *asJSON, serr.CodeInternal, err)
		return ExitUsage
	}

	if rt == nil {
		_, _ = fmt.Fprintf(stderr, "%s: runtime is not configured\n", brand.BinaryName)
		writeFailureJSON(stdout, *asJSON, serr.CodeInternal, "runtime is not configured")
		return ExitFailure
	}
	svc, cleanup, err := rt.GetService(ctx, cfg, *standalone)
	if err != nil {
		_, _ = fmt.Fprintf(stderr, "%s: %v\n", brand.BinaryName, err)
		errorFailureJSON(stdout, *asJSON, serr.CodeInternal, err)
		return exitForError(ctx, err)
	}
	if cleanup != nil {
		defer cleanup()
	}

	res, err := svc.Lookup(ctx, req)
	if err != nil {
		_, _ = fmt.Fprintf(stderr, "%s: %v\n", brand.BinaryName, err)
		errorFailureJSON(stdout, *asJSON, serr.CodeInternal, err)
		return exitForError(ctx, err)
	}
	if *asJSON {
		if err := writeJSON(stdout, res); err != nil {
			_, _ = fmt.Fprintf(stderr, "%s: encode json: %v\n", brand.BinaryName, err)
			return ExitFailure
		}
	} else {
		printLookupText(stdout, res)
	}
	if res.Status == engine.LookupStatusUnavailable {
		return ExitFailure
	}
	return ExitOK
}

func runEngines(ctx context.Context, args []string, _ io.Reader, stdout, stderr io.Writer, rt Runtime) int {
	fs := flag.NewFlagSet(brand.BinaryName+" engines", flag.ContinueOnError)
	fs.SetOutput(stderr)
	fs.Usage = func() { printSubcommandUsage(stderr, "engines [flags]", fs) }

	vertical := fs.String("vertical", "", "filter by vertical (auto, web, code, packages, papers, discussions, reference, docs, news)")
	asJSON := fs.Bool("json", false, "output structured JSON")
	standalone := fs.Bool("standalone", false, "run in-process without connecting to or starting a daemon")
	cfgFlags := bindCommonConfigFlags(fs, false)

	pos, err := parseArgs(fs, args)
	if err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return ExitOK
		}
		return ExitUsage
	}
	if len(pos) > 0 {
		_, _ = fmt.Fprintf(stderr, "%s: engines takes no positional arguments\n", brand.BinaryName)
		writeFailureJSON(stdout, *asJSON, serr.CodeInvalidRequest, "engines takes no positional arguments")
		return ExitUsage
	}

	v := engine.Vertical(strings.ToLower(strings.TrimSpace(*vertical)))
	if v != "" && !engine.ValidVertical(v) {
		_, _ = fmt.Fprintf(stderr, "%s: invalid vertical %q\n", brand.BinaryName, *vertical)
		writeFailureJSON(stdout, *asJSON, serr.CodeInvalidRequest, fmt.Sprintf("invalid vertical %q", *vertical))
		return ExitUsage
	}
	cfg, err := cfgFlags.resolve(fs, *standalone)
	if err != nil {
		_, _ = fmt.Fprintf(stderr, "%s: %v\n", brand.BinaryName, err)
		errorFailureJSON(stdout, *asJSON, serr.CodeInternal, err)
		return ExitUsage
	}

	if rt == nil {
		_, _ = fmt.Fprintf(stderr, "%s: runtime is not configured\n", brand.BinaryName)
		writeFailureJSON(stdout, *asJSON, serr.CodeInternal, "runtime is not configured")
		return ExitFailure
	}
	svc, cleanup, err := rt.GetService(ctx, cfg, *standalone)
	if err != nil && !*standalone && daemon.IsSetupError(err) {
		// The static engine list needs no daemon, so it is answered in this process.
		_, _ = fmt.Fprintln(stderr, SetupFallbackNotice(err))
		local := cfg
		local.ListenAddr = "off"
		svc, cleanup, err = rt.GetService(ctx, local, true)
	}
	if err != nil {
		_, _ = fmt.Fprintf(stderr, "%s: %v\n", brand.BinaryName, err)
		errorFailureJSON(stdout, *asJSON, serr.CodeInternal, err)
		return exitForError(ctx, err)
	}
	if cleanup != nil {
		defer cleanup()
	}

	res, err := svc.Engines(ctx, v)
	if err != nil {
		_, _ = fmt.Fprintf(stderr, "%s: %v\n", brand.BinaryName, err)
		errorFailureJSON(stdout, *asJSON, serr.CodeInternal, err)
		return exitForError(ctx, err)
	}
	if *asJSON {
		if err := writeJSON(stdout, res); err != nil {
			_, _ = fmt.Fprintf(stderr, "%s: encode json: %v\n", brand.BinaryName, err)
			return ExitFailure
		}
		return ExitOK
	}
	printEnginesText(stdout, res)
	return ExitOK
}

func printSearchText(w io.Writer, res engine.SearchResult) {
	_, _ = fmt.Fprintf(w, "status: %s | vertical: %s | results: %d/%d | duration: %dms\n",
		res.Status, res.Routing.ResolvedVertical, len(res.Results), res.TotalCandidates, res.DurationMs)
	for _, r := range res.Results {
		_, _ = fmt.Fprintf(w, "\n%d. %s\n   %s\n", r.Rank, r.Title, r.URL)
		if r.Snippet != "" {
			_, _ = fmt.Fprintf(w, "   %s\n", r.Snippet)
		}
		if len(r.Sources) > 0 {
			var srcs []string
			for _, s := range r.Sources {
				srcs = append(srcs, fmt.Sprintf("%s#%d", s.Engine, s.Rank))
			}
			_, _ = fmt.Fprintf(w, "   sources: %s", strings.Join(srcs, ", "))
			if r.License != "" {
				_, _ = fmt.Fprintf(w, " | license: %s", r.License)
			}
			_, _ = fmt.Fprintln(w)
		}
	}
	if len(res.Engines) > 0 {
		var eng []string
		for _, e := range res.Engines {
			eng = append(eng, fmt.Sprintf("%s=%s(%d)", e.Engine, e.Status, e.ResultCount))
		}
		_, _ = fmt.Fprintf(w, "\nengines: %s\n", strings.Join(eng, ", "))
	}
}

func printBatchText(w io.Writer, res engine.BatchResult) {
	_, _ = fmt.Fprintf(w, "batch: succeeded=%d partial=%d failed=%d spilled=%t duration=%dms\n",
		res.Succeeded, res.Partial, res.Failed, res.SpilledToFiles, res.DurationMs)
	for _, item := range res.Items {
		_, _ = fmt.Fprintf(w, "\n[%d] %s — %s (%d results)\n", item.Index+1, item.Query, item.Status, item.TotalResults)
		if item.FullOutputPath != "" {
			_, _ = fmt.Fprintf(w, "    full output: %s\n", item.FullOutputPath)
		}
		if item.Error != "" {
			_, _ = fmt.Fprintf(w, "    error: %s\n", item.Error)
		}
		for _, r := range item.Results {
			_, _ = fmt.Fprintf(w, "    %d. %s — %s\n", r.Rank, r.Title, r.URL)
		}
	}
}

func printLookupText(w io.Writer, res engine.LookupResult) {
	_, _ = fmt.Fprintf(w, "status: %s | kind: %s | target: %s | engine: %s\n",
		res.Status, res.Kind, res.Target, res.SourceEngine)
	if res.Title != "" {
		_, _ = fmt.Fprintf(w, "title: %s\n", res.Title)
	}
	if res.CanonicalURL != "" {
		_, _ = fmt.Fprintf(w, "url: %s\n", res.CanonicalURL)
	}
	if res.Summary != "" {
		_, _ = fmt.Fprintf(w, "\n%s\n", res.Summary)
	}
	for _, l := range res.Links {
		_, _ = fmt.Fprintf(w, "- %s: %s\n", l.Label, l.URL)
	}
	if res.Hint != "" {
		_, _ = fmt.Fprintf(w, "hint: %s\n", res.Hint)
	}
}

const ddgSearXNGHint = `DuckDuckGo is in cooldown; run "webtile-search searxng init" and set WEBTILE_SEARCH_SEARXNG_URL for reliable self-hosted web search.`

func printEnginesText(w io.Writer, res engine.EnginesResult) {
	_, _ = fmt.Fprintf(w, "version: %s | egress: %s | cache: %t | siblings: scrape=%t focus=%t track=%t\n\n",
		res.Version, res.EgressMode, res.CacheEnabled, res.Siblings.ScrapeDetected, res.Siblings.FocusDetected, res.Siblings.TrackDetected)
	for _, e := range res.Engines {
		state := "disabled"
		if e.Enabled {
			state = "enabled"
		}
		cooldown := ""
		if e.CooldownRemainingMs > 0 {
			cooldown = " cooldown=" + formatCooldownMs(e.CooldownRemainingMs)
		}
		_, _ = fmt.Fprintf(w, "%-14s tier=%s state=%-8s circuit=%-10s%s verticals=%s\n",
			e.ID, e.Tier, state, e.CircuitState, cooldown, verticalListString(e.Verticals))
	}
	hints := collectEngineHints(res)
	if len(hints) > 0 {
		_, _ = fmt.Fprintln(w)
		for _, hint := range hints {
			_, _ = fmt.Fprintf(w, "hint: %s\n", hint)
		}
	}
}

func collectEngineHints(res engine.EnginesResult) []string {
	if len(res.Hints) > 0 {
		return res.Hints
	}
	ddgCooled := false
	searxngConfigured := false
	for _, e := range res.Engines {
		id := strings.ToLower(strings.TrimSpace(e.ID))
		if id == "ddg" && ((e.CircuitState != "" && !strings.EqualFold(e.CircuitState, "closed")) || e.CooldownRemainingMs > 0) {
			ddgCooled = true
		}
		if id == "searxng" && (e.Enabled || e.KeyConfigured) {
			searxngConfigured = true
		}
	}
	if ddgCooled && !searxngConfigured {
		return []string{ddgSearXNGHint}
	}
	return nil
}

func formatCooldownMs(ms int64) string {
	if ms <= 0 {
		return "0s"
	}
	secs := (ms + 999) / 1000
	return (time.Duration(secs) * time.Second).String()
}

func verticalListString(vs []engine.Vertical) string {
	out := make([]string, len(vs))
	for i, v := range vs {
		out[i] = string(v)
	}
	return strings.Join(out, ",")
}
