package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/PuerkitoBio/goquery"
	"github.com/sirupsen/logrus"
	"golang.org/x/net/html/charset"
)

const (
	// webFetchUserAgent mimics a desktop browser: several news sites block or
	// degrade the default Go user agent.
	webFetchUserAgent = "Mozilla/5.0 (X11; Linux x86_64) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/124.0.0.0 Safari/537.36 daily-brief/1.0"
	// webFetchMaxBodyBytes caps how much HTML is read from a page.
	webFetchMaxBodyBytes = 4 << 20
	// webFetchMaxArticles caps how many <article> blocks are extracted from a
	// front page so the tool result stays focused on the top stories.
	webFetchMaxArticles = 20
)

// webFetchArgs are the arguments of the fetch_webpage tool.
type webFetchArgs struct {
	URL string `json:"url"`
}

// newWebFetchTool creates the fetch_webpage tool: it downloads a web page and
// returns its readable text (headlines/article teasers), truncated. Only
// public https URLs are fetched (no plain http, no private/loopback addresses)
// — the URL comes from the LLM, so a prompt-injected page must not be able to
// make the tool probe the local network. The IP policy is enforced at dial
// time (publicOnlyDialContext), so a DNS answer cannot change between the
// check and the connection (rebinding); validateWebFetchURL additionally
// refuses bad URLs early with a clear error. Tests call fetchWebpage
// directly, below the policy.
func newWebFetchTool(maxChars, timeoutSeconds int, logger *logrus.Logger) Tool {
	client := newWebFetchHTTPClient(timeoutSeconds)
	return Tool{
		Name: "fetch_webpage",
		Description: "Fetch a web page and return its readable text content (headlines and article teasers), " +
			"truncated to a manageable length. Use this to read news sites and extract the most important headlines. " +
			"Only public https URLs can be fetched (no plain http, no local/private addresses).",
		Parameters: json.RawMessage(`{
			"type": "object",
			"properties": {
				"url": {"type": "string", "description": "URL of the web page to fetch, e.g. https://www.zeit.de/"}
			},
			"required": ["url"]
		}`),
		Run: func(ctx context.Context, args json.RawMessage) (string, error) {
			var a webFetchArgs
			if err := json.Unmarshal(args, &a); err != nil {
				return "", fmt.Errorf("invalid arguments: %w", err)
			}
			if a.URL == "" {
				return "", errors.New("url is required")
			}
			if err := validateWebFetchURL(ctx, a.URL); err != nil {
				return "", err
			}
			return fetchWebpage(ctx, client, a.URL, maxChars, logger)
		},
	}
}

// newWebFetchHTTPClient builds the tool's HTTP client: https-only redirects
// (every hop re-validated) and a dialer that only connects to public IPs.
func newWebFetchHTTPClient(timeoutSeconds int) *http.Client {
	transport := http.DefaultTransport.(*http.Transport).Clone()
	transport.DialContext = publicOnlyDialContext
	return &http.Client{
		Timeout:   time.Duration(timeoutSeconds) * time.Second,
		Transport: transport,
		CheckRedirect: func(req *http.Request, via []*http.Request) error {
			if len(via) >= 10 {
				return errors.New("stopped after 10 redirects")
			}
			// Every redirect hop must satisfy the same URL policy.
			return validateWebFetchURL(req.Context(), req.URL.String())
		},
	}
}

// publicOnlyDialContext resolves the target and dials only public addresses:
// private/loopback/link-local/non-public IPs are skipped, and when none
// remain the dial fails. Because the checked IP is the IP dialed, a DNS
// answer cannot change between check and connect (rebinding). Hosts with
// mixed public+private records dial their public addresses only.
func publicOnlyDialContext(ctx context.Context, network, addr string) (net.Conn, error) {
	host, port, err := net.SplitHostPort(addr)
	if err != nil {
		return nil, err
	}
	ips, err := net.DefaultResolver.LookupIPAddr(ctx, host)
	if err != nil {
		return nil, err
	}
	var dialErr error
	dialed := false
	for _, a := range ips {
		if isPrivateIP(a.IP) {
			continue
		}
		dialed = true
		var d net.Dialer
		conn, err := d.DialContext(ctx, network, net.JoinHostPort(a.IP.String(), port))
		if err == nil {
			return conn, nil
		}
		dialErr = err
	}
	if dialed {
		return nil, dialErr
	}
	return nil, fmt.Errorf("refusing to dial %s: no public address (all resolved IPs are private or non-public)", addr)
}

// validateWebFetchURL enforces the fetch policy for LLM-supplied URLs: https
// only, and no private/loopback addresses (IP literal or via DNS). This gives
// early, clear errors; the authoritative IP check happens at dial time in
// publicOnlyDialContext.
func validateWebFetchURL(ctx context.Context, rawurl string) error {
	u, err := url.Parse(rawurl)
	if err != nil {
		return fmt.Errorf("invalid url %q: %w", rawurl, err)
	}
	if u.Scheme != "https" {
		return fmt.Errorf("url %q: only https URLs can be fetched", rawurl)
	}
	host := u.Hostname()
	if host == "" {
		return fmt.Errorf("url %q: missing host", rawurl)
	}
	if ip := net.ParseIP(host); ip != nil {
		if isPrivateIP(ip) {
			return fmt.Errorf("url %q: refusing to fetch a private or loopback address", rawurl)
		}
		return nil
	}
	ips, err := net.DefaultResolver.LookupIPAddr(ctx, host)
	if err != nil {
		return fmt.Errorf("url %q: cannot resolve host: %w", rawurl, err)
	}
	for _, a := range ips {
		if isPrivateIP(a.IP) {
			return fmt.Errorf("url %q: host resolves to a private or loopback address", rawurl)
		}
	}
	return nil
}

// nonPublicCIDRs are additional non-public ranges the stdlib helpers do not
// cover: CGNAT (RFC 6598), benchmarking (RFC 2544), reserved (240/4) and
// "this network" (0/8).
var nonPublicCIDRs = func() []*net.IPNet {
	var out []*net.IPNet
	for _, c := range []string{"100.64.0.0/10", "198.18.0.0/15", "240.0.0.0/4", "0.0.0.0/8"} {
		_, n, err := net.ParseCIDR(c)
		if err != nil {
			panic(err) // constant, validated at init
		}
		out = append(out, n)
	}
	return out
}()

// isPrivateIP reports whether ip is not a public routable address.
func isPrivateIP(ip net.IP) bool {
	if ip.IsUnspecified() || ip.IsLoopback() || ip.IsPrivate() ||
		ip.IsLinkLocalUnicast() || ip.IsLinkLocalMulticast() || ip.IsMulticast() {
		return true
	}
	for _, n := range nonPublicCIDRs {
		if n.Contains(ip) {
			return true
		}
	}
	return false
}

// fetchWebpage downloads rawurl and returns "URL/Title/text" with the page's
// readable content truncated to maxChars characters.
func fetchWebpage(ctx context.Context, client *http.Client, rawurl string, maxChars int, logger *logrus.Logger) (string, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, rawurl, nil)
	if err != nil {
		return "", fmt.Errorf("failed to build request: %w", err)
	}
	req.Header.Set("User-Agent", webFetchUserAgent)
	req.Header.Set("Accept", "text/html,application/xhtml+xml,application/rss+xml,application/atom+xml,application/xml;q=0.9,text/xml;q=0.8,*/*;q=0.5")

	resp, err := client.Do(req)
	if err != nil {
		return "", fmt.Errorf("failed to fetch %s: %w", rawurl, err)
	}
	defer func() {
		_, _ = io.Copy(io.Discard, resp.Body)
		resp.Body.Close()
	}()

	if resp.StatusCode != http.StatusOK {
		return "", fmt.Errorf("fetching %s returned HTTP status %d", rawurl, resp.StatusCode)
	}

	// A JSON endpoint is not a web page or feed; parsing it as HTML would
	// return garbage text instead of a useful error. Content-Type is
	// case-insensitive (RFC 2045), so compare lowercased.
	if ct := resp.Header.Get("Content-Type"); strings.Contains(strings.ToLower(ct), "json") {
		return "", fmt.Errorf("fetching %s returned %s, not a web page or RSS/Atom feed — point the web source at the site's HTML page or its feed URL", rawurl, ct)
	}

	// charset.NewReader transcodes non-UTF-8 pages to UTF-8 based on the
	// Content-Type header (or an HTML meta tag).
	body := io.LimitReader(resp.Body, webFetchMaxBodyBytes)
	reader, err := charset.NewReader(body, resp.Header.Get("Content-Type"))
	if err != nil {
		return "", fmt.Errorf("failed to decode %s: %w", rawurl, err)
	}

	doc, err := goquery.NewDocumentFromReader(reader)
	if err != nil {
		return "", fmt.Errorf("failed to parse HTML from %s: %w", rawurl, err)
	}

	title := collapseSpace(doc.Find("title").First().Text())
	text := extractReadableText(doc)
	if cut, truncated := truncateRunes(text, maxChars); truncated {
		text = cut + "\n... (truncated)"
	}

	logger.WithFields(logrus.Fields{
		"url":      rawurl,
		"title":    title,
		"text_len": len(text),
	}).Debug("web page fetched")

	return fmt.Sprintf("URL: %s\nTitle: %s\n\n%s", rawurl, title, text), nil
}

// extractReadableText pulls the meaningful text out of a parsed HTML document:
// it drops boilerplate elements and, on front pages with many <article>
// teasers, keeps each article's heading plus text. RSS feeds (detected by
// <item> elements) and Atom feeds (detected by <entry> elements) are
// rendered as a simple headline list.
func extractReadableText(doc *goquery.Document) string {
	doc.Find("script, style, noscript, template, svg, nav, footer, aside, form, button, iframe").Remove()
	// Only the site-level header is boilerplate; a <header> inside an
	// <article> commonly carries the article's headline and must stay.
	doc.Find("body > header").Remove()

	// RSS feed: each <item> becomes one headline line.
	// Atom feed: each <entry> becomes one headline line.
	feedItems := doc.Find("item, entry")
	if feedItems.Length() > 0 {
		var sb strings.Builder
		feedItems.EachWithBreak(func(i int, s *goquery.Selection) bool {
			if i >= webFetchMaxArticles {
				return false
			}
			title := collapseSpace(s.Find("title").First().Text())
			if title != "" {
				sb.WriteString("- " + title + "\n")
			}
			return true
		})
		return strings.TrimSpace(sb.String())
	}

	var sb strings.Builder
	articles := doc.Find("article")
	if articles.Length() > 0 {
		articles.EachWithBreak(func(i int, s *goquery.Selection) bool {
			if i >= webFetchMaxArticles {
				return false
			}
			// The heading gets its own line; remove it from the article
			// before taking the body text so it is not duplicated.
			headingSel := s.Find("h1, h2, h3").First()
			if heading := collapseSpace(headingSel.Text()); heading != "" {
				sb.WriteString(heading + "\n")
			}
			headingSel.Remove()
			if body := collapseSpace(s.Text()); body != "" {
				sb.WriteString(body + "\n\n")
			}
			return true
		})
	} else {
		main := doc.Find("main").First()
		if main.Length() == 0 {
			main = doc.Find("body").First()
		}
		sb.WriteString(collapseSpace(main.Text()))
	}
	// Keep the line structure (one heading/body per line); only the inner
	// whitespace of each line was already collapsed above.
	return strings.TrimSpace(sb.String())
}

// collapseSpace reduces all runs of whitespace (including newlines) to single
// spaces and trims the result.
func collapseSpace(s string) string {
	return strings.Join(strings.Fields(s), " ")
}
