package tools

import (
	"errors"
	"fmt"
	"net/http"
	"testing"
)

func TestHTMLExtractionDiagnostics(t *testing.T) {
	converted, err := convertHTML([]byte("<p>Full page content</p>"), nil, errors.New("extraction error"))
	if err != nil {
		t.Fatal(err)
	}
	requireText(t, converted, "extraction error", "full HTML page", "Full page content")
	_, err = convertHTML([]byte("<body></body>"), nil, nil)
	failure := requireCategory(t, err, "upstream_error")
	requireText(t, failure.Message, "no readable article", "HTML to Markdown", "no readable text")
	if failure.Retryable || failure.Hint == "" {
		t.Fatalf("unexpected conversion failure: %+v", failure)
	}
}

func TestWebSearchRejectsMalformedResults(t *testing.T) {
	server := newHTTPTestServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Query().Get("q") {
		case "missing":
			fmt.Fprint(w, `{"error":"bad request"}`)
		case "invalid":
			fmt.Fprint(w, `{"results":[{"url":"file:///invalid"}]}`)
		default:
			fmt.Fprint(w, `{"results":[]}`)
		}
	}))
	defer server.Close()
	tool := NewWebSearch(WebSearchOptions{Network: testNetwork(t, server), Provider: "searxng", Endpoint: "http://public.example/search"})
	for query, detail := range map[string]string{"missing": "missing results array", "invalid": "invalid URLs"} {
		_, err := invoke(t.Context(), tool, map[string]any{"query": query})
		failure := requireCategory(t, err, "upstream_error")
		requireText(t, failure.Message, "searxng", detail)
		if failure.Retryable {
			t.Fatal("malformed results were marked retryable")
		}
	}
	requireText(t, execute(t, t.Context(), tool, map[string]any{"query": "empty"}).Text, "No search results.")
}
