package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"regexp"
	"strings"
	"time"

	"github.com/sirupsen/logrus"
)

const (
	// telegramAPIBase is the Bot API endpoint. Only the token is sensitive and
	// comes from the config.
	telegramAPIBase = "https://api.telegram.org"
	// telegramMaxMessageLen is the Bot API hard limit per message, counted in
	// UTF-16 code units: astral characters (most emojis) count as two, so a
	// rune-based count would underestimate the real message length.
	telegramMaxMessageLen = 4096
	// telegramChunkLen is the target chunk size in UTF-16 code units, kept
	// below the limit.
	telegramChunkLen = 4000
	// tagSlackUnits is how far past maxLen a chunk may grow (in UTF-16 units)
	// to keep an HTML tag whole. It bounds the damage of an unclosed tag
	// (e.g. a stray "<b" with no ">"): without it the chunk could grow past
	// telegramMaxMessageLen and Telegram would reject it as too long. Any
	// legitimate tag (<pre>, </pre>, <b>, ...) is far shorter than this, and
	// the worst-case chunk stays at maxLen+tagSlackUnits+1 = 4091 < 4096 (an
	// astral rune can overshoot the bound by one unit).
	tagSlackUnits = 90
	// minPreBlockLines is the minimum number of text lines a <pre> block must
	// have to keep its tags. Telegram clients render <pre> blocks with their
	// own copy button, and on Android the copy controls reliably appear only
	// for blocks of a few lines (the 7-line weather table always works; short
	// 1-3 line blocks sometimes show no copy controls at all). Shorter blocks
	// are sent as plain lines instead, which every client copies via the
	// normal message menu.
	minPreBlockLines = 4
	// telegramMaxAttempts is the total number of send attempts per chunk for
	// retryable failures (HTTP 429 and 5xx).
	telegramMaxAttempts = 3
)

// TelegramSender delivers the brief to a Telegram chat, in the same style as
// hostmonitor's notification sender.
type TelegramSender struct {
	token      string
	chatID     string
	httpClient *http.Client
	// apiURL is the base ("https://api.telegram.org/bot<token>") and is a
	// field so tests can point it at an httptest server.
	apiURL string
	logger *logrus.Logger
	// backoffBase is the base delay for retries on 5xx responses
	// (attempt n waits n*backoffBase); 429 responses use the server-advised
	// retry_after instead. A field so tests can shrink it.
	backoffBase time.Duration
}

// NewTelegramSender creates a sender. A nil httpClient gets a default.
func NewTelegramSender(token, chatID string, httpClient *http.Client, logger *logrus.Logger) *TelegramSender {
	if httpClient == nil {
		httpClient = &http.Client{Timeout: 30 * time.Second}
	}
	if logger == nil {
		logger = logrus.New()
	}
	return &TelegramSender{
		token:       token,
		chatID:      chatID,
		httpClient:  httpClient,
		apiURL:      telegramAPIBase + "/bot" + token,
		logger:      logger,
		backoffBase: 2 * time.Second,
	}
}

// Send posts text to the configured chat, splitting it into chunks of at most
// telegramMaxMessageLen UTF-16 code units (Telegram counts the limit in UTF-16
// units, so astral characters like emojis count double; chunking is
// rune-safe so multi-byte characters are never split, prefers newline
// boundaries, never breaks inside an HTML tag and never splits a
// <pre>...</pre> block across two messages, so the monospace blocks stay
// copy-pasteable from the app). Before chunking, <pre> blocks shorter than
// minPreBlockLines lines are degraded to plain lines (short blocks can lose
// their copy controls on Android). Chunks are sent with parse_mode=HTML so
// the brief's <b> section headers render bold. If Telegram rejects the markup
// (HTTP 400 "can't parse entities", e.g. because the model emitted a stray <,
// > or &), the chunk is retried once as plain text with all tags stripped, so
// delivery never fails on formatting.
func (t *TelegramSender) Send(ctx context.Context, text string) error {
	chunks := splitTelegram(normalizePreBlocks(text), telegramChunkLen)
	if len(chunks) == 0 {
		t.logger.Warn("nothing to send: text is empty after normalization")
		return nil
	}
	for i, chunk := range chunks {
		err := t.sendChunk(ctx, chunk, "HTML")
		if isEntityParseError(err) {
			t.logger.WithError(err).Warn("Telegram rejected the HTML formatting, resending chunk as plain text")
			err = t.sendChunk(ctx, stripHTMLTags(chunk), "")
		}
		if err != nil {
			return fmt.Errorf("sending Telegram message %d/%d failed: %w", i+1, len(chunks), err)
		}
	}
	t.logger.WithFields(logrus.Fields{
		"chat_id": t.chatID,
		"chunks":  len(chunks),
	}).Info("brief delivered via Telegram")
	return nil
}

// utf16Units returns how many UTF-16 code units r encodes to (astral
// characters, e.g. most emojis, count as two).
func utf16Units(r rune) int {
	if r >= 0x10000 {
		return 2
	}
	return 1
}

// utf16Len returns the length of s in UTF-16 code units — the unit Telegram's
// message length limit (4096) is counted in.
func utf16Len(s string) int {
	n := 0
	for _, r := range s {
		n += utf16Units(r)
	}
	return n
}

// preSpan describes one <pre>...</pre> block in the message, as rune indices
// into the text being chunked.
type preSpan struct {
	open       int // '<' of the opening <pre...> tag
	openEnd    int // just past '>' of the opening tag
	closeStart int // '<' of the closing </pre...> tag; len(runes) when unclosed
	close      int // just past '>' of the closing tag; len(runes) when unclosed
	unit       int // first rune of the line directly above the block (== open when there is none); the block is kept together with that line, which is the section header in this brief's format
}

// scanTag parses the HTML tag starting at runes[i] (runes[i] must be '<').
// It returns the index just past the tag's '>', the lower-cased tag name and
// whether it is a closing tag. ok is false when no complete, bounded tag
// starts at i, so a stray "<" in the text is never mistaken for a tag.
func scanTag(runes []rune, i int) (end int, name string, closing bool, ok bool) {
	if i < 0 || i+1 >= len(runes) || runes[i] != '<' {
		return 0, "", false, false
	}
	j := i + 1
	if runes[j] == '/' {
		closing = true
		j++
		if j >= len(runes) {
			return 0, "", false, false
		}
	}
	nameStart := j
	for j < len(runes) && j-nameStart < 16 && isTagNameChar(runes[j]) {
		j++
	}
	if j == nameStart || j >= len(runes) {
		return 0, "", false, false
	}
	switch runes[j] {
	case '>', ' ', '\t':
	default:
		return 0, "", false, false // e.g. "<pre-x" is not a <pre> tag
	}
	name = strings.ToLower(string(runes[nameStart:j]))
	// The slack bound is counted in UTF-16 units, like the chunk limit:
	// '<', an optional '/' and the name are ASCII, the rest is counted.
	units := j - i
	for ; j < len(runes); j++ {
		units += utf16Units(runes[j])
		if units > tagSlackUnits {
			return 0, "", false, false
		}
		switch runes[j] {
		case '<':
			return 0, "", false, false
		case '>':
			return j + 1, name, closing, true
		}
	}
	return 0, "", false, false
}

// isTagNameChar reports whether r can appear in an HTML tag name.
func isTagNameChar(r rune) bool {
	return r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9'
}

// findPreSpans locates every <pre>...</pre> block in runes. An unclosed
// <pre> runs to the end of the text; blocks do not nest (a <pre> inside a
// block is treated as content).
func findPreSpans(runes []rune) []preSpan {
	var spans []preSpan
	for i := 0; i < len(runes); i++ {
		if runes[i] != '<' {
			continue
		}
		end, name, closing, ok := scanTag(runes, i)
		if !ok || closing || name != "pre" {
			continue
		}
		sp := preSpan{open: i, openEnd: end, closeStart: len(runes), close: len(runes), unit: i}
		for k := end; k < len(runes); k++ {
			if runes[k] != '<' {
				continue
			}
			e2, n2, c2, ok2 := scanTag(runes, k)
			if ok2 && c2 && n2 == "pre" {
				sp.closeStart = k
				sp.close = e2
				break
			}
		}
		// Keep the block together with the line directly above it (the
		// section header in this brief's format) when that line is non-empty.
		if i > 0 && runes[i-1] == '\n' {
			lineStart := i - 1
			for lineStart > 0 && runes[lineStart-1] != '\n' {
				lineStart--
			}
			if lineStart < i-1 {
				sp.unit = lineStart
			}
		}
		spans = append(spans, sp)
		i = sp.close - 1
	}
	return spans
}

// spanContaining returns the pre span whose protected region (the header
// line plus the block) strictly contains cut, or nil.
func spanContaining(spans []preSpan, cut int) *preSpan {
	for i := range spans {
		if cut > spans[i].unit && cut < spans[i].close {
			return &spans[i]
		}
	}
	return nil
}

// adjustCutForPre keeps <pre> blocks in one piece: a cut that would land
// inside a block (or the header line above it) is moved so the block stays
// whole — a block split across two Telegram messages cannot be copied as one
// piece from the app. start is the first rune of the current chunk, cut the
// preferred cut, hard the hard-limit cut and nlCut the preferred newline cut
// (the position after the newline, -1 when there is none). The returned cut
// is always > start so chunking progresses; a block that alone fills a whole
// message is split as a last resort.
func adjustCutForPre(spans []preSpan, start, cut, hard, nlCut int) int {
	sp := spanContaining(spans, cut)
	if sp == nil {
		return cut
	}
	// Prefer the other candidate when it lies outside every block.
	alt := hard
	if cut == hard {
		alt = nlCut
	}
	if alt > start && alt != cut && spanContaining(spans, alt) == nil {
		return alt
	}
	// Complete the block in the current chunk when it ends at or before the
	// hard cut — this also covers a hard cut that landed in a later block
	// while the preferred cut fell inside this one.
	if sp.close > start && sp.close <= hard {
		return sp.close
	}
	if sp.unit > start {
		return sp.unit
	}
	if sp.open > start && sp.open <= hard {
		return sp.open
	}
	return cut // last resort: the block alone exceeds a whole message
}

// splitTelegram splits text into chunks of at most maxLen UTF-16 code units
// (plus a small slack for HTML tags, see tagSlackUnits). It prefers to break
// at a newline; if none is found in the first half of the window it breaks at
// the hard limit. Chunking is rune-based so multi-byte characters are never
// split, and it never breaks inside an HTML tag that fits within the slack,
// so chunks stay well-formed when sent with parse_mode=HTML. A tag
// straddling the limit is kept whole, which can push that chunk a few units
// past maxLen — at most maxLen+tagSlackUnits+1 (an astral rune can overshoot
// the slack by one unit), still below Telegram's hard limit. A tag longer
// than the slack, or an unclosed one, is cut at the slack bound; the
// plain-text fallback then delivers that chunk. No character is dropped at a
// boundary: strings.Join(chunks, "") always reassembles the input. Empty
// input yields no chunks.
//
// <pre>...</pre> blocks are kept in one piece: a cut that would land inside
// a block is moved before the block, together with the line directly above
// it (the section header), so a block never ends up split across two
// messages. Only a block that alone exceeds a whole message is split, as a
// last resort.
func splitTelegram(text string, maxLen int) []string {
	runes := []rune(text)
	if len(runes) == 0 {
		return nil
	}
	if utf16Len(text) <= maxLen {
		return []string{text}
	}
	spans := findPreSpans(runes)

	var chunks []string
	start := 0       // first rune of the current chunk
	units := 0       // UTF-16 units in runes[start:i]
	lastNL := -1     // last newline outside a tag (absolute rune index)
	lastNLUnits := 0 // UTF-16 units before that newline, relative to start
	inTag := false
	for i := start; i < len(runes); {
		r := runes[i]
		if r == '<' && i+1 < len(runes) && isTagStart(runes[i+1]) {
			inTag = true
		}
		if !inTag && r == '\n' {
			lastNL = i
			lastNLUnits = units
		}
		units += utf16Units(r)
		i++
		if r == '>' {
			inTag = false
		}
		// Cut when the chunk reaches maxLen units. Inside a tag, allow up to
		// maxLen+tagSlackUnits so legitimate tags stay whole; past that, cut
		// anyway so an unclosed tag cannot grow the chunk unboundedly.
		if units < maxLen || (inTag && units < maxLen+tagSlackUnits) {
			continue
		}
		hard := i
		cut := hard
		nlCut := -1
		if lastNL > start && lastNLUnits >= maxLen/2 {
			// Break after the newline so no character is lost: the chunks
			// must reassemble the original message exactly.
			cut = lastNL + 1
			nlCut = lastNL + 1
		}
		// Keep <pre> blocks in one piece: a cut that would land inside a
		// block is moved before it (with the header line above).
		cut = adjustCutForPre(spans, start, cut, hard, nlCut)
		chunks = append(chunks, string(runes[start:cut]))
		start = cut
		i = start
		units = 0
		lastNL = -1
		if cut != hard {
			// Newline and pre-block cuts land on clean boundaries (after a
			// newline, at a line start or at a tag start), never mid-tag.
			// Only a hard cut can start mid-tag (unclosed-tag slack
			// overflow) and must carry inTag until the closing '>'.
			inTag = false
		}
	}
	if start < len(runes) {
		chunks = append(chunks, string(runes[start:]))
	}
	return chunks
}

// normalizePreBlocks strips the <pre>...</pre> tags of blocks with fewer
// than minPreBlockLines text lines, keeping their content as plain lines
// (unclosed blocks run to the end of the text and are stripped the same way).
// Telegram clients render <pre> blocks with their own copy button, and on
// Android the copy controls reliably show only for blocks of a few lines —
// short blocks sometimes get no copy controls at all. Plain lines can be
// copied via the normal message menu in every client, so short blocks are
// degraded to plain text rather than risk an uncopyable block.
func normalizePreBlocks(text string) string {
	runes := []rune(text)
	spans := findPreSpans(runes)
	var sb strings.Builder
	prev := 0
	changed := false
	for _, sp := range spans {
		lines := 1
		for _, r := range runes[sp.openEnd:sp.closeStart] {
			if r == '\n' {
				lines++
			}
		}
		if lines >= minPreBlockLines {
			continue
		}
		changed = true
		sb.WriteString(string(runes[prev:sp.open]))
		sb.WriteString(string(runes[sp.openEnd:sp.closeStart]))
		prev = sp.close
	}
	if !changed {
		return text
	}
	sb.WriteString(string(runes[prev:]))
	return sb.String()
}

// isTagStart reports whether r can follow '<' in an HTML tag: a letter for
// <b>, '/' for </b>. Digits are excluded so a heart like "<3" is not mistaken
// for a tag.
func isTagStart(r rune) bool {
	return r == '/' || (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z')
}

// sendChunk posts one message with the given parse mode ("" for plain text).
// Transient failures are retried up to telegramMaxAttempts times: HTTP 429
// after the server-advised retry_after delay, HTTP 5xx after a linear backoff
// (n*backoffBase). All other errors are returned immediately.
func (t *TelegramSender) sendChunk(ctx context.Context, text, parseMode string) error {
	form := url.Values{}
	form.Set("chat_id", t.chatID)
	form.Set("text", text)
	if parseMode != "" {
		form.Set("parse_mode", parseMode)
	}

	var lastErr error
	for attempt := 1; attempt <= telegramMaxAttempts; attempt++ {
		req, err := http.NewRequestWithContext(ctx, http.MethodPost, t.apiURL+"/sendMessage", strings.NewReader(form.Encode()))
		if err != nil {
			return fmt.Errorf("failed to build request: %w", err)
		}
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")

		resp, err := t.httpClient.Do(req)
		if err != nil {
			// Transient network failures are retried like 5xx responses;
			// the error is scrubbed of the bot token first (see scrubToken).
			lastErr = fmt.Errorf("Telegram API request failed: %w", t.scrubToken(err))
			if ctx.Err() != nil {
				return ctx.Err()
			}
			if attempt == telegramMaxAttempts {
				return lastErr
			}
			delay := time.Duration(attempt) * t.backoffBase
			t.logger.WithFields(logrus.Fields{
				"attempt": attempt,
				"delay":   delay,
				"err":     lastErr,
			}).Warn("Telegram request failed transiently, retrying")
			if !sleepCtx(ctx, delay) {
				return ctx.Err()
			}
			continue
		}

		if resp.StatusCode == http.StatusOK {
			_, _ = io.Copy(io.Discard, resp.Body)
			resp.Body.Close()
			return nil
		}

		if resp.StatusCode == http.StatusTooManyRequests {
			retryAfter := telegramRetryAfter(resp)
			_, _ = io.Copy(io.Discard, resp.Body)
			resp.Body.Close()
			lastErr = fmt.Errorf("Telegram rate limited (429)")
			t.logger.WithFields(logrus.Fields{
				"attempt":     attempt,
				"retry_after": retryAfter,
			}).Warn("rate limited by Telegram, backing off")
			if attempt == telegramMaxAttempts {
				return lastErr
			}
			if !sleepCtx(ctx, retryAfter) {
				return ctx.Err()
			}
			continue
		}

		snippet, _ := io.ReadAll(io.LimitReader(resp.Body, 512))
		_, _ = io.Copy(io.Discard, resp.Body)
		resp.Body.Close()
		lastErr = &telegramAPIError{statusCode: resp.StatusCode, body: string(snippet)}

		// Retry server-side errors (5xx); client errors (400/403/404/...) are
		// permanent and returned immediately.
		if resp.StatusCode < 500 || attempt == telegramMaxAttempts {
			return lastErr
		}
		delay := time.Duration(attempt) * t.backoffBase
		t.logger.WithFields(logrus.Fields{
			"attempt": attempt,
			"status":  resp.StatusCode,
			"delay":   delay,
		}).Warn("Telegram server error, backing off")
		if !sleepCtx(ctx, delay) {
			return ctx.Err()
		}
	}
	return lastErr
}

// scrubToken removes the bot token from an error before it is returned or
// logged: http.Client.Do fails with a *url.Error whose text embeds the full
// request URL — and apiURL contains the token (.../bot<token>/sendMessage).
func (t *TelegramSender) scrubToken(err error) error {
	var urlErr *url.Error
	if errors.As(err, &urlErr) {
		err = urlErr.Err
	}
	if strings.Contains(err.Error(), t.token) {
		return errors.New(strings.ReplaceAll(err.Error(), t.token, "***"))
	}
	return err
}

// sleepCtx waits for d or until ctx is done; it reports whether the full
// delay elapsed.
func sleepCtx(ctx context.Context, d time.Duration) bool {
	select {
	case <-ctx.Done():
		return false
	case <-time.After(d):
		return true
	}
}

// telegramAPIError is a non-200 response from the Bot API.
type telegramAPIError struct {
	statusCode int
	body       string
}

func (e *telegramAPIError) Error() string {
	return fmt.Sprintf("Telegram API returned status %d: %s", e.statusCode, strings.TrimSpace(e.body))
}

// isEntityParseError reports whether err is a 400 "can't parse entities"
// response, i.e. Telegram rejected the message's HTML markup.
func isEntityParseError(err error) bool {
	var apiErr *telegramAPIError
	return errors.As(err, &apiErr) &&
		apiErr.statusCode == http.StatusBadRequest &&
		strings.Contains(apiErr.body, "can't parse entities")
}

// htmlTagPattern matches only the HTML tags Telegram supports. The
// plain-text fallback must not eat legitimate angle-bracket text like
// "a < b > c" — which is exactly the kind of input that triggers the
// fallback in the first place.
var htmlTagPattern = regexp.MustCompile(`</?(?:b|strong|i|em|u|ins|s|strike|del|a|code|pre|blockquote|span|tg-spoiler)(?:\s[^>]*)?>`)

// stripHTMLTags removes HTML tags; used when Telegram rejects the markup.
func stripHTMLTags(s string) string {
	return htmlTagPattern.ReplaceAllString(s, "")
}

// telegramRetryAfter parses the retry_after parameter (seconds) from a 429
// response, falling back to a small fixed delay. The result is clamped so a
// absurd server value cannot stall the run (the run context bounds it too).
func telegramRetryAfter(resp *http.Response) time.Duration {
	const fallback = 2 * time.Second
	const maxRetryAfter = 5 * time.Minute
	var body struct {
		Parameters struct {
			RetryAfter int `json:"retry_after"`
		} `json:"parameters"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&body); err == nil && body.Parameters.RetryAfter > 0 {
		d := time.Duration(body.Parameters.RetryAfter) * time.Second
		if d > maxRetryAfter {
			d = maxRetryAfter
		}
		return d
	}
	return fallback
}
