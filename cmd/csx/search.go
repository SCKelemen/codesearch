package main

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"sort"
	"strings"

	"connectrpc.com/connect"
	"github.com/SCKelemen/clix"
	"github.com/SCKelemen/codesearch"
	codesearchpb "github.com/SCKelemen/codesearch/gen/codesearch/v1"
	codesearchv1connect "github.com/SCKelemen/codesearch/gen/codesearch/v1/codesearchv1connect"
)

func newSearchCommand() *clix.Command {
	cmd := clix.NewCommand("search")
	cmd.Short = "Search a local or remote index"
	cmd.Usage = "csx search [query] [--index ./index] [--limit 20] [--mode hybrid|lexical|semantic] [--json] [--remote <addr>]"
	cmd.Arguments = []*clix.Argument{{
		Name:     "query",
		Prompt:   "Search query",
		Required: false,
		Validate: func(value string) error {
			return requireQuery(value)
		},
	}}

	var indexDir string
	var remote string
	var mode string
	var limit int
	var jsonOutput bool
	var filter string
	var contextLines int
	var useTpuf bool
	var tpufNamespace string
	var tpufRegion string
	var tpufRegex string

	cmd.Flags.StringVar(clix.StringVarOptions{
		FlagOptions: clix.FlagOptions{Name: "index", Short: "i", Usage: "Path to the local index directory"},
		Default:     defaultIndexDir,
		Value:       &indexDir,
	})
	cmd.Flags.IntVar(clix.IntVarOptions{
		FlagOptions: clix.FlagOptions{Name: "limit", Short: "n", Usage: "Maximum number of results to return"},
		Default:     "20",
		Value:       &limit,
	})
	cmd.Flags.StringVar(clix.StringVarOptions{
		FlagOptions: clix.FlagOptions{Name: "mode", Short: "m", Usage: "Search mode: hybrid, lexical, or semantic"},
		Default:     "hybrid",
		Value:       &mode,
	})
	cmd.Flags.BoolVar(clix.BoolVarOptions{
		FlagOptions: clix.FlagOptions{Name: "json", Usage: "Emit machine-readable JSON"},
		Value:       &jsonOutput,
	})
	cmd.Flags.StringVar(clix.StringVarOptions{
		FlagOptions: clix.FlagOptions{Name: "filter", Short: "f", Usage: `CEL filter expression (e.g. 'language == "go"' or 'file_size < 10000')`},
		Value:       &filter,
	})
	cmd.Flags.IntVar(clix.IntVarOptions{
		FlagOptions: clix.FlagOptions{Name: "context", Short: "C", Usage: "Number of context lines before and after the match (default 2)"},
		Default:     "2",
		Value:       &contextLines,
	})
	cmd.Flags.StringVar(clix.StringVarOptions{
		FlagOptions: clix.FlagOptions{Name: "remote", Short: "r", Usage: "Remote server address, for example 127.0.0.1:8080"},
		Value:       &remote,
	})
	cmd.Flags.BoolVar(clix.BoolVarOptions{
		FlagOptions: clix.FlagOptions{Name: "tpuf", Usage: "Search a turbopuffer namespace instead of the local index"},
		Value:       &useTpuf,
	})
	cmd.Flags.StringVar(clix.StringVarOptions{
		FlagOptions: clix.FlagOptions{Name: "namespace", Usage: "Turbopuffer namespace to search (required with --tpuf)"},
		Value:       &tpufNamespace,
	})
	cmd.Flags.StringVar(clix.StringVarOptions{
		FlagOptions: clix.FlagOptions{Name: "region", Usage: "Turbopuffer region (default: gcp-us-central1)"},
		Value:       &tpufRegion,
	})
	cmd.Flags.StringVar(clix.StringVarOptions{
		FlagOptions: clix.FlagOptions{Name: "regex", Usage: "Token filter applied to turbopuffer results (contains-all-tokens on the content field)"},
		Value:       &tpufRegex,
	})

	cmd.Run = func(ctx *clix.Context) error {
		// --tpuf with only --regex (no positional query) is valid — let runTpufSearch validate.
		if useTpuf && len(ctx.Args) == 0 {
			response, err := runTpufSearch(ctx, tpufNamespace, tpufRegion, "", tpufRegex, limit)
			if err != nil {
				return err
			}
			if jsonOutput {
				return renderSearchJSON(ctx.App.Out, response)
			}
			return renderSearchText(ctx.App.Out, response, contextLines)
		}

		if len(ctx.Args) == 0 {
			if jsonOutput {
				return fmt.Errorf("interactive mode does not support --json")
			}
			if strings.TrimSpace(remote) != "" {
				return fmt.Errorf("interactive mode does not support --remote")
			}
			searchMode, err := normalizeMode(mode)
			if err != nil {
				return err
			}
			return runInteractive(ctx.App.Out, indexDir, limit, searchMode)
		}

		if useTpuf {
			response, err := runTpufSearch(ctx, tpufNamespace, tpufRegion, ctx.Args[0], tpufRegex, limit)
			if err != nil {
				return err
			}
			if jsonOutput {
				return renderSearchJSON(ctx.App.Out, response)
			}
			return renderSearchText(ctx.App.Out, response, contextLines)
		}

		response, err := runSearch(ctx, indexDir, remote, searchRequest{Query: ctx.Args[0], Limit: limit, Mode: mode, Filter: filter})
		if err != nil {
			return err
		}
		if jsonOutput {
			return renderSearchJSON(ctx.App.Out, response)
		}
		return renderSearchText(ctx.App.Out, response, contextLines)
	}
	return cmd
}

func runSearch(ctx *clix.Context, indexDir, remote string, request searchRequest) (searchResponse, error) {
	mode, err := normalizeMode(request.Mode)
	if err != nil {
		return searchResponse{}, err
	}
	limit := request.Limit
	if limit <= 0 {
		limit = defaultSearchLimit
	}
	if strings.TrimSpace(remote) != "" {
		remoteRequest := searchRequest{Query: request.Query, Limit: limit, Mode: modeLabel(mode), Filter: request.Filter}
		response, err := httpConnectSearch(ctx, http.DefaultClient, remote, remoteRequest)
		if err == nil {
			return response, nil
		}
		fallbackResponse, fallbackErr := httpSearch(ctx, http.DefaultClient, remote, remoteRequest)
		if fallbackErr == nil {
			return fallbackResponse, nil
		}
		return searchResponse{}, fmt.Errorf("remote connect search failed: %w; fallback JSON search failed: %v", err, fallbackErr)
	}
	engine, err := openEngine(indexDir)
	if err != nil {
		return searchResponse{}, fmt.Errorf("open index: %w", err)
	}
	defer func() {
		_ = engine.Close()
	}()
	searchOpts := []codesearch.SearchOption{codesearch.WithLimit(limit), codesearch.WithMode(mode)}
	if request.Filter != "" {
		searchOpts = append(searchOpts, codesearch.WithFilter(request.Filter))
	}
	results, err := engine.Search(ctx, request.Query, searchOpts...)
	if err != nil {
		return searchResponse{}, err
	}
	return buildSearchResponse(request.Query, limit, mode, "local", request.Filter, results), nil
}

func renderSearchJSON(out io.Writer, response searchResponse) error {
	encoder := json.NewEncoder(out)
	encoder.SetIndent("", "  ")
	return encoder.Encode(response)
}

func renderSearchText(out io.Writer, response searchResponse, contextLines int) error {
	ui := newCLIUI(out)
	ui.section("Search results")
	ui.kv("query", fmt.Sprintf("%q", response.Query))
	if response.Filter != "" {
		ui.kv("filter", response.Filter)
	}
	ui.kv("mode", response.Mode)
	if response.Source != "" {
		ui.kv("source", response.Source)
	}
	ui.kv("results", fmt.Sprintf("%d", len(response.Results)))
	if len(response.Results) == 0 {
		ui.warnf("no matches found")
		return nil
	}

	results := append([]searchResult(nil), response.Results...)
	sort.SliceStable(results, func(i, j int) bool {
		if results[i].Score != results[j].Score {
			return results[i].Score > results[j].Score
		}
		if results[i].Path != results[j].Path {
			return results[i].Path < results[j].Path
		}
		return results[i].Line < results[j].Line
	})
	for i, result := range results {
		location := ""
		if result.Line > 0 {
			location = ui.label(fmt.Sprintf(":%d", result.Line))
		}
		scoreLabel := ""
		if result.Score > 0 {
			scoreLabel = " " + ui.label(fmt.Sprintf("%.3f", result.Score))
		}
		ui.println(fmt.Sprintf("%2d. %s%s%s", i+1, ui.path(result.Path, 72), location, scoreLabel))
		if result.Content != "" && result.Line > 0 && contextLines >= 0 {
			renderContextSnippet(ui, result, contextLines)
		} else if result.Snippet != "" {
			ui.println("    " + highlightSnippet(ui, result.Snippet, result.Matches))
		}
	}
	return nil
}

func highlightSnippet(ui *cliUI, rawSnippet string, matches []matchRange) string {
	// Clean the snippet the same way ui.snippet does, then re-locate matches
	// in the cleaned text. The engine computes Match offsets against the raw
	// line, but ui.snippet applies TrimSpace + tab replacement which shifts
	// byte positions.
	cleaned := strings.TrimSpace(strings.ReplaceAll(rawSnippet, "	", "    "))
	text := ui.text.ElideEnd(cleaned, 110)
	if len(matches) == 0 || len(text) == 0 {
		return text
	}

	// Build a mapping from raw byte offset to cleaned byte offset.
	// The raw snippet may have leading whitespace that was trimmed.
	rawCleaned := strings.TrimSpace(rawSnippet)
	leadingTrimmed := strings.Index(rawSnippet, rawCleaned)
	if leadingTrimmed < 0 {
		leadingTrimmed = 0
	}

	// Remap each match from raw-snippet space to cleaned-text space.
	type remapped struct{ start, end int }
	var adjusted []remapped
	for _, m := range matches {
		// Shift for leading whitespace trim
		rawStart := m.Start - leadingTrimmed
		rawEnd := m.End - leadingTrimmed
		if rawEnd <= 0 || rawStart >= len(rawCleaned) {
			continue
		}
		if rawStart < 0 {
			rawStart = 0
		}
		if rawEnd > len(rawCleaned) {
			rawEnd = len(rawCleaned)
		}

		// Account for tab expansion: count tabs before start and end
		// in the raw trimmed string, each tab becomes 4 chars (+3 bytes)
		cleanStart := rawStart
		cleanEnd := rawEnd
		for i := 0; i < rawEnd && i < len(rawCleaned); i++ {
			if rawCleaned[i] == '	' {
				if i < rawStart {
					cleanStart += 3
				}
				cleanEnd += 3
			}
		}

		// Clamp to the elided text length
		cleanStart = clamp(cleanStart, 0, len(text))
		cleanEnd = clamp(cleanEnd, 0, len(text))
		if cleanStart < cleanEnd {
			adjusted = append(adjusted, remapped{cleanStart, cleanEnd})
		}
	}

	if len(adjusted) == 0 {
		return text
	}

	var builder strings.Builder
	position := 0
	for _, m := range adjusted {
		if m.start < position {
			continue
		}
		builder.WriteString(text[position:m.start])
		builder.WriteString(ui.paint(ui.accent, text[m.start:m.end]))
		position = m.end
	}
	builder.WriteString(text[position:])
	return builder.String()
}

func clamp(value, lower, upper int) int {
	if value < lower {
		return lower
	}
	if value > upper {
		return upper
	}
	return value
}

func httpConnectSearch(ctx context.Context, client *http.Client, address string, request searchRequest) (searchResponse, error) {
	mode, err := normalizeMode(request.Mode)
	if err != nil {
		return searchResponse{}, err
	}
	limit := request.Limit
	if limit <= 0 {
		limit = defaultSearchLimit
	}

	service := codesearchv1connect.NewCodeSearchServiceClient(client, normalizeAddress(address))
	searchReq := &codesearchpb.SearchRequest{
		Query: request.Query,
		Limit: int32(limit),
		Mode:  modeLabel(mode),
	}
	if request.Filter != "" {
		searchReq.Filter = request.Filter
	}
	response, err := service.Search(ctx, connect.NewRequest(searchReq))
	if err != nil {
		return searchResponse{}, err
	}
	return searchResponseFromProto(response.Msg), nil
}

func searchResponseFromProto(response *codesearchpb.SearchResponse) searchResponse {
	if response == nil {
		return searchResponse{Source: "remote"}
	}

	converted := searchResponse{
		Query:   response.GetQuery(),
		Limit:   int(response.GetLimit()),
		Mode:    response.GetMode(),
		Source:  "remote",
		Results: make([]searchResult, 0, len(response.GetResults())),
	}
	for _, result := range response.GetResults() {
		entry := searchResult{
			Path:    result.GetPath(),
			Line:    int(result.GetLine()),
			Score:   result.GetScore(),
			Snippet: result.GetSnippet(),
		}
		if len(result.GetMatches()) != 0 {
			entry.Matches = make([]matchRange, 0, len(result.GetMatches()))
			for _, match := range result.GetMatches() {
				entry.Matches = append(entry.Matches, matchRange{Start: int(match.GetStart()), End: int(match.GetEnd())})
			}
		}
		converted.Results = append(converted.Results, entry)
	}
	return converted
}

func readRemoteError(body io.Reader) string {
	data, err := io.ReadAll(io.LimitReader(body, 4096))
	if err != nil {
		return ""
	}
	trimmed := strings.TrimSpace(string(data))
	if trimmed == "" {
		return ""
	}

	var payload struct {
		Error   string `json:"error"`
		Message string `json:"message"`
	}
	if json.Unmarshal(data, &payload) == nil {
		if payload.Message != "" {
			return payload.Message
		}
		if payload.Error != "" {
			return payload.Error
		}
	}
	return trimmed
}

// renderContextSnippet renders the match line with surrounding context lines.
// Context lines are shown with their line numbers, and the match line is
// highlighted with the accent color.
func renderContextSnippet(ui *cliUI, result searchResult, contextLines int) {
	lines := strings.Split(result.Content, "\n")
	matchIdx := result.Line - 1 // 0-based index
	if matchIdx < 0 || matchIdx >= len(lines) {
		if result.Snippet != "" {
			ui.println("    " + highlightSnippet(ui, result.Snippet, result.Matches))
		}
		return
	}

	startLine := matchIdx - contextLines
	if startLine < 0 {
		startLine = 0
	}
	endLine := matchIdx + contextLines
	if endLine >= len(lines) {
		endLine = len(lines) - 1
	}

	// Compute the widest line number for alignment
	maxLineNo := endLine + 1
	lineNoWidth := len(fmt.Sprintf("%d", maxLineNo))
	lineNoFmt := fmt.Sprintf("%%%dd", lineNoWidth)

	for idx := startLine; idx <= endLine; idx++ {
		lineNo := fmt.Sprintf(lineNoFmt, idx+1)
		lineContent := strings.ReplaceAll(lines[idx], "\t", "    ")
		truncated := ui.text.ElideEnd(lineContent, ui.width-float64(lineNoWidth)-8)

		if idx == matchIdx {
			// Match line: highlight with accent color and apply match ranges
			highlighted := highlightSnippet(ui, lines[idx], result.Matches)
			ui.println(fmt.Sprintf("    %s %s %s", ui.paint(ui.accent, lineNo), ui.paint(ui.accent, "│"), highlighted))
		} else {
			// Context line: muted
			ui.println(fmt.Sprintf("    %s %s %s", ui.paint(ui.muted, lineNo), ui.paint(ui.muted, "│"), ui.paint(ui.muted, truncated)))
		}
	}
}
