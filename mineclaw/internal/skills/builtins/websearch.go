package builtins

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"html"
	"io"
	"net"
	"net/http"
	"net/url"
	"regexp"
	"strings"
	"time"

	"mineclaw/internal/config"
	"mineclaw/internal/skills"
)

// SearchResult is a structured web search hit.
type SearchResult struct {
	Title   string `json:"title"`
	URL     string `json:"url"`
	Snippet string `json:"snippet"`
}

// WebSearchOptions allows tests to inject custom HTTP clients or disable SSRF blocking for local test servers.
type WebSearchOptions struct {
	HTTPClient    *http.Client
	AllowLoopback bool
	DDGBaseURL    string
}

var (
	reScriptStyle = regexp.MustCompile(`(?is)<(script|style|noscript)[^>]*>.*?</(script|style|noscript)>`)
	reHTMLTags    = regexp.MustCompile(`(?s)<[^>]+>`)
	reSpaces      = regexp.MustCompile(`[ \t\r\f]+`)
	reBlankLines  = regexp.MustCompile(`\n{3,}`)
	reDDGLink     = regexp.MustCompile(`(?is)<a[^>]+class="[^"]*result__a[^"]*"[^>]+href="([^"]+)"[^>]*>(.*?)</a>`)
	reDDGSnippet  = regexp.MustCompile(`(?is)<a[^>]+class="[^"]*result__snippet[^"]*"[^>]*>(.*?)</a>|<div[^>]+class="[^"]*result__snippet[^"]*"[^>]*>(.*?)</div>`)
)

// CheckSSRF blocks loopback, RFC1918 private, link-local (including 169.254.169.254), and non-HTTP(S) URLs.
func CheckSSRF(rawURL string, allowLoopback bool) error {
	u, err := url.Parse(strings.TrimSpace(rawURL))
	if err != nil {
		return fmt.Errorf("invalid URL: %w", err)
	}
	if u.Scheme != "http" && u.Scheme != "https" {
		return fmt.Errorf("blocked URL scheme %q (only http/https allowed)", u.Scheme)
	}
	host := u.Hostname()
	if host == "" {
		return errors.New("URL host is required")
	}
	if allowLoopback {
		return nil
	}
	lowerHost := strings.ToLower(host)
	if lowerHost == "localhost" || strings.HasSuffix(lowerHost, ".local") || strings.HasSuffix(lowerHost, ".internal") {
		return fmt.Errorf("SSRF blocked: private/local host %q", host)
	}
	if ip := net.ParseIP(host); ip != nil {
		if isBlockedIP(ip) {
			return fmt.Errorf("SSRF blocked: private/loopback/link-local IP %s", ip.String())
		}
		return nil
	}
	ips, err := net.LookupIP(host)
	if err != nil {
		return fmt.Errorf("DNS lookup failed for %q: %w", host, err)
	}
	for _, ip := range ips {
		if isBlockedIP(ip) {
			return fmt.Errorf("SSRF blocked: host %q resolved to blocked IP %s", host, ip.String())
		}
	}
	return nil
}

func isBlockedIP(ip net.IP) bool {
	if ip.IsLoopback() || ip.IsPrivate() || ip.IsLinkLocalUnicast() || ip.IsLinkLocalMulticast() || ip.IsUnspecified() || ip.IsMulticast() {
		return true
	}
	// Block CGNAT 100.64.0.0/10
	if v4 := ip.To4(); v4 != nil && v4[0] == 100 && v4[1] >= 64 && v4[1] <= 127 {
		return true
	}
	return false
}

// HTMLToText strips scripts/styles/tags and normalizes whitespace.
func HTMLToText(raw string) string {
	s := reScriptStyle.ReplaceAllString(raw, " ")
	s = strings.ReplaceAll(s, "</p>", "\n")
	s = strings.ReplaceAll(s, "<br>", "\n")
	s = strings.ReplaceAll(s, "<br/>", "\n")
	s = strings.ReplaceAll(s, "</div>", "\n")
	s = strings.ReplaceAll(s, "</li>", "\n")
	s = reHTMLTags.ReplaceAllString(s, " ")
	s = html.UnescapeString(s)
	s = reSpaces.ReplaceAllString(s, " ")
	s = reBlankLines.ReplaceAllString(s, "\n\n")
	return strings.TrimSpace(s)
}

// RegisterWebSearch registers web_search and web_fetch built-in tools.
func RegisterWebSearch(mgr *skills.Manager, cfgMgr *config.Manager, opts WebSearchOptions) error {
	if opts.HTTPClient == nil {
		opts.HTTPClient = &http.Client{
			Timeout: 20 * time.Second,
			CheckRedirect: func(req *http.Request, via []*http.Request) error {
				if len(via) >= 5 {
					return errors.New("stopped after 5 redirects")
				}
				return CheckSSRF(req.URL.String(), opts.AllowLoopback)
			},
		}
	}
	if opts.DDGBaseURL == "" {
		opts.DDGBaseURL = "https://html.duckduckgo.com/html/"
	}

	manifest := skills.Manifest{
		Name:        "web-search",
		Version:     "1.0.0",
		Description: "Search the web and fetch readable page text with SSRF protection.",
		Runtime:     "builtin",
		Permissions: skills.Permissions{Network: true, Filesystem: "none", TimeoutSec: 30},
		Tools: []skills.ToolManifest{
			{
				Name:        "web_search",
				Description: "Search the web for news, facts, lottery results, or documentation.",
				Parameters: map[string]any{
					"type": "object",
					"properties": map[string]any{
						"query":       map[string]any{"type": "string"},
						"max_results": map[string]any{"type": "integer", "default": 5},
					},
					"required": []string{"query"},
				},
			},
			{
				Name:        "web_fetch",
				Description: "Fetch an HTTP(S) webpage and extract clean readable text.",
				Parameters: map[string]any{
					"type": "object",
					"properties": map[string]any{
						"url":       map[string]any{"type": "string"},
						"max_chars": map[string]any{"type": "integer", "default": 12000},
					},
					"required": []string{"url"},
				},
			},
		},
	}

	execs := map[string]skills.BuiltinExecutor{
		"web_search": func(ctx context.Context, userID int64, args map[string]any) (any, error) {
			query, _ := args["query"].(string)
			query = strings.TrimSpace(query)
			if query == "" {
				return nil, errors.New("query is required")
			}
			maxResults := 5
			if f, ok := args["max_results"].(float64); ok && f > 0 {
				maxResults = int(f)
			}
			if maxResults > 20 {
				maxResults = 20
			}

			provider := "duckduckgo"
			apiKey := ""
			searxURL := ""
			if cfgMgr != nil {
				if p, err := cfgMgr.GetInternal(ctx, userID, "search.provider"); err == nil && p != "" {
					provider = strings.ToLower(p)
				}
				apiKey, _ = cfgMgr.GetInternal(ctx, userID, "search.api_key")
				searxURL, _ = cfgMgr.GetInternal(ctx, userID, "search.searxng_url")
			}

			results, err := doSearch(ctx, opts.HTTPClient, opts.DDGBaseURL, provider, apiKey, searxURL, query, maxResults)
			if err != nil {
				return nil, err
			}
			return map[string]any{"query": query, "provider": provider, "results": results}, nil
		},
		"web_fetch": func(ctx context.Context, _ int64, args map[string]any) (any, error) {
			rawURL, _ := args["url"].(string)
			if err := CheckSSRF(rawURL, opts.AllowLoopback); err != nil {
				return nil, err
			}
			maxChars := 12000
			if f, ok := args["max_chars"].(float64); ok && f > 0 {
				maxChars = int(f)
			}
			if maxChars > 50000 {
				maxChars = 50000
			}
			req, err := http.NewRequestWithContext(ctx, http.MethodGet, rawURL, nil)
			if err != nil {
				return nil, err
			}
			req.Header.Set("User-Agent", "MineclawBot/1.0")
			resp, err := opts.HTTPClient.Do(req)
			if err != nil {
				return nil, err
			}
			defer resp.Body.Close()
			if resp.StatusCode < 200 || resp.StatusCode >= 300 {
				return nil, fmt.Errorf("web_fetch HTTP %d", resp.StatusCode)
			}
			raw, err := io.ReadAll(io.LimitReader(resp.Body, 2<<20))
			if err != nil {
				return nil, err
			}
			text := HTMLToText(string(raw))
			truncated := false
			if len(text) > maxChars {
				text = text[:maxChars]
				truncated = true
			}
			return map[string]any{"url": rawURL, "text": text, "truncated": truncated}, nil
		},
	}
	return mgr.RegisterBuiltin(manifest, execs)
}

func doSearch(ctx context.Context, client *http.Client, ddgBase, provider, apiKey, searxURL, query string, maxResults int) ([]SearchResult, error) {
	switch provider {
	case "tavily":
		if apiKey == "" {
			return nil, errors.New("search.api_key is required for tavily provider")
		}
		payload, _ := json.Marshal(map[string]any{"api_key": apiKey, "query": query, "max_results": maxResults})
		req, _ := http.NewRequestWithContext(ctx, http.MethodPost, "https://api.tavily.com/search", strings.NewReader(string(payload)))
		req.Header.Set("Content-Type", "application/json")
		resp, err := client.Do(req)
		if err != nil {
			return nil, err
		}
		defer resp.Body.Close()
		var parsed struct {
			Results []struct {
				Title   string `json:"title"`
				URL     string `json:"url"`
				Content string `json:"content"`
			} `json:"results"`
		}
		if err := json.NewDecoder(resp.Body).Decode(&parsed); err != nil {
			return nil, err
		}
		out := make([]SearchResult, 0, len(parsed.Results))
		for _, r := range parsed.Results {
			out = append(out, SearchResult{Title: r.Title, URL: r.URL, Snippet: r.Content})
		}
		return out, nil

	case "brave":
		if apiKey == "" {
			return nil, errors.New("search.api_key is required for brave provider")
		}
		u := fmt.Sprintf("https://api.search.brave.com/res/v1/web/search?q=%s&count=%d", url.QueryEscape(query), maxResults)
		req, _ := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
		req.Header.Set("X-Subscription-Token", apiKey)
		resp, err := client.Do(req)
		if err != nil {
			return nil, err
		}
		defer resp.Body.Close()
		var parsed struct {
			Web struct {
				Results []struct {
					Title       string `json:"title"`
					URL         string `json:"url"`
					Description string `json:"description"`
				} `json:"results"`
			} `json:"web"`
		}
		if err := json.NewDecoder(resp.Body).Decode(&parsed); err != nil {
			return nil, err
		}
		out := make([]SearchResult, 0, len(parsed.Web.Results))
		for _, r := range parsed.Web.Results {
			out = append(out, SearchResult{Title: r.Title, URL: r.URL, Snippet: r.Description})
		}
		return out, nil

	case "searxng":
		if searxURL == "" {
			return nil, errors.New("search.searxng_url is required for searxng provider")
		}
		u := fmt.Sprintf("%s/search?q=%s&format=json", strings.TrimRight(searxURL, "/"), url.QueryEscape(query))
		req, _ := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
		resp, err := client.Do(req)
		if err != nil {
			return nil, err
		}
		defer resp.Body.Close()
		var parsed struct {
			Results []struct {
				Title   string `json:"title"`
				URL     string `json:"url"`
				Content string `json:"content"`
			} `json:"results"`
		}
		if err := json.NewDecoder(resp.Body).Decode(&parsed); err != nil {
			return nil, err
		}
		out := make([]SearchResult, 0, maxResults)
		for _, r := range parsed.Results {
			if len(out) >= maxResults {
				break
			}
			out = append(out, SearchResult{Title: r.Title, URL: r.URL, Snippet: r.Content})
		}
		return out, nil

	default:
		// DuckDuckGo HTML endpoint (no API key required)
		u := fmt.Sprintf("%s?q=%s", strings.TrimRight(ddgBase, "?"), url.QueryEscape(query))
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
		if err != nil {
			return nil, err
		}
		req.Header.Set("User-Agent", "Mozilla/5.0 (compatible; MineclawBot/1.0)")
		resp, err := client.Do(req)
		if err != nil {
			return nil, err
		}
		defer resp.Body.Close()
		raw, err := io.ReadAll(io.LimitReader(resp.Body, 2<<20))
		if err != nil {
			return nil, err
		}
		return parseDDGHTML(string(raw), maxResults), nil
	}
}

func parseDDGHTML(body string, maxResults int) []SearchResult {
	links := reDDGLink.FindAllStringSubmatch(body, maxResults)
	snippets := reDDGSnippet.FindAllStringSubmatch(body, maxResults)
	out := make([]SearchResult, 0, len(links))
	for i, m := range links {
		href := html.UnescapeString(strings.TrimSpace(m[1]))
		if parsed, err := url.Parse(href); err == nil {
			if uddg := parsed.Query().Get("uddg"); uddg != "" {
				href = uddg
			}
		}
		title := HTMLToText(m[2])
		snip := ""
		if i < len(snippets) {
			if snippets[i][1] != "" {
				snip = HTMLToText(snippets[i][1])
			} else {
				snip = HTMLToText(snippets[i][2])
			}
		}
		out = append(out, SearchResult{Title: title, URL: href, Snippet: snip})
	}
	return out
}
