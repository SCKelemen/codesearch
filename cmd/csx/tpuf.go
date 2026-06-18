package main

import (
	"context"
	"fmt"
	"os"
	"strings"

	turbopuffer "github.com/turbopuffer/turbopuffer-go/v2"
	"github.com/turbopuffer/turbopuffer-go/v2/option"
)

const defaultTpufRegion = "gcp-us-central1"

// runTpufSearch executes a search against a turbopuffer namespace.
//
// When query is non-empty it uses BM25 ranking on the "content" field; --regex
// is applied as an additional Regex filter on top.
//
// When query is empty but --regex is set, it runs a filter-only search using a
// Regex filter on "content" and orders results by id ascending (no BM25 needed).
func runTpufSearch(ctx context.Context, namespace, region, query, regex string, limit int) (searchResponse, error) {
	apiKey := os.Getenv("TURBOPUFFER_API_KEY")
	if apiKey == "" {
		return searchResponse{}, fmt.Errorf("TURBOPUFFER_API_KEY environment variable is not set")
	}
	if strings.TrimSpace(namespace) == "" {
		return searchResponse{}, fmt.Errorf("--namespace is required when --tpuf is set")
	}
	query = strings.TrimSpace(query)
	regex = strings.TrimSpace(regex)
	if query == "" && regex == "" {
		return searchResponse{}, fmt.Errorf("provide a query argument or --regex when using --tpuf")
	}
	if region == "" {
		region = defaultTpufRegion
	}
	if limit <= 0 {
		limit = defaultSearchLimit
	}

	client := turbopuffer.NewClient(
		option.WithAPIKey(apiKey),
		option.WithRegion(region),
	)
	ns := client.Namespace(namespace)

	params := turbopuffer.NamespaceQueryParams{
		TopK: turbopuffer.Int(int64(limit)),
		IncludeAttributes: turbopuffer.IncludeAttributesParam{
			StringArray: []string{"repo", "path"},
		},
	}

	if query != "" {
		// BM25 ranking; optionally layer a regex filter.
		params.RankBy = turbopuffer.NewRankByTextBM25("content", query)
		if regex != "" {
			params.Filters = turbopuffer.NewFilterRegex("content", regex)
		}
	} else {
		// Regex-only: filter on content and order by id.
		params.Filters = turbopuffer.NewFilterRegex("content", regex)
		params.RankBy = turbopuffer.NewRankByAttribute("id", turbopuffer.RankByAttributeOrderAsc)
	}

	results, err := ns.Query(ctx, params)
	if err != nil {
		return searchResponse{}, fmt.Errorf("turbopuffer query failed: %w", err)
	}

	displayQuery := query
	if displayQuery == "" {
		displayQuery = regex
	}

	response := searchResponse{
		Query:   displayQuery,
		Limit:   limit,
		Mode:    "lexical",
		Source:  fmt.Sprintf("tpuf:%s/%s", region, namespace),
		Results: make([]searchResult, 0, len(results.Rows)),
	}
	for _, row := range results.Rows {
		entry := searchResult{}
		repo, _ := row["repo"].(string)
		path, _ := row["path"].(string)
		switch {
		case repo != "" && path != "":
			entry.Path = repo + "/" + path
		case path != "":
			entry.Path = path
		case repo != "":
			entry.Path = repo
		default:
			entry.Path = fmt.Sprintf("%v", row["id"])
		}
		if content, ok := row["content"].(string); ok {
			term := query
			if term == "" {
				term = regex
			}
			entry.Snippet = snippetFromContent(content, term)
			entry.Content = content
		}
		response.Results = append(response.Results, entry)
	}
	return response, nil
}

// snippetFromContent returns the first line of content that contains any query
// token, falling back to the first line if none match.
func snippetFromContent(content, query string) string {
	tokens := strings.Fields(strings.ToLower(query))
	lines := strings.Split(content, "\n")
	for _, line := range lines {
		lower := strings.ToLower(line)
		for _, token := range tokens {
			if strings.Contains(lower, token) {
				return strings.TrimSpace(line)
			}
		}
	}
	if len(lines) > 0 {
		return strings.TrimSpace(lines[0])
	}
	return content
}
