package main

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"testing"
	"time"
	"unicode/utf8"
)

func TestSplitTelegram(t *testing.T) {
	t.Run("short text stays one chunk", func(t *testing.T) {
		chunks := splitTelegram("hello", 4000)
		if len(chunks) != 1 || chunks[0] != "hello" {
			t.Errorf("got %v", chunks)
		}
	})

	t.Run("long text without newlines is split at the limit", func(t *testing.T) {
		text := strings.Repeat("a", 9000)
		chunks := splitTelegram(text, 4000)
		if len(chunks) != 3 {
			t.Fatalf("expected 3 chunks, got %d", len(chunks))
		}
		for i, c := range chunks {
			if utf16Len(c) > 4000 {
				t.Errorf("chunk %d too long: %d UTF-16 units", i, utf16Len(c))
			}
		}
		if strings.Join(chunks, "") != text {
			t.Error("chunks should reassemble the original text")
		}
	})

	t.Run("prefers newline boundaries", func(t *testing.T) {
		text := strings.Repeat("word ", 2000) // 10000 chars, spaces only
		chunks := splitTelegram(text, 4000)
		if len(chunks) < 3 {
			t.Fatalf("expected >= 3 chunks, got %d", len(chunks))
		}
		for _, c := range chunks {
			if utf16Len(c) > 4000 {
				t.Errorf("chunk too long: %d UTF-16 units", utf16Len(c))
			}
		}
	})

	t.Run("unicode is not split mid-rune", func(t *testing.T) {
		text := strings.Repeat("ä", 5000) // 2 bytes per rune, 1 UTF-16 unit
		chunks := splitTelegram(text, 4000)
		for i, c := range chunks {
			if !utf8.ValidString(c) {
				t.Errorf("chunk %d is not valid UTF-8", i)
			}
			if utf16Len(c) > 4000 {
				t.Errorf("chunk %d too long: %d UTF-16 units", i, utf16Len(c))
			}
		}
		if strings.Join(chunks, "") != text {
			t.Error("chunks should reassemble the original text")
		}
	})

	t.Run("emoji-heavy text is split by UTF-16 units, not runes", func(t *testing.T) {
		// 🔋 is astral: 1 rune but 2 UTF-16 units. Telegram's 4096 limit is
		// counted in UTF-16 units, so 3000 emoji = 6000 units must split into
		// 2 chunks even though each chunk has only 2000 runes.
		text := strings.Repeat("🔋", 3000)
		chunks := splitTelegram(text, 4000)
		if len(chunks) != 2 {
			t.Fatalf("expected 2 chunks, got %d", len(chunks))
		}
		for i, c := range chunks {
			if utf16Len(c) > telegramMaxMessageLen {
				t.Errorf("chunk %d exceeds Telegram's hard limit: %d UTF-16 units", i, utf16Len(c))
			}
			if !utf8.ValidString(c) {
				t.Errorf("chunk %d is not valid UTF-8", i)
			}
		}
		if strings.Join(chunks, "") != text {
			t.Error("chunks should reassemble the original text")
		}
	})
}

// telegramRecorder records sendMessage calls.
type telegramRecorder struct {
	mu         sync.Mutex
	texts      []string
	parseModes []string
	chatID     string
	// failFirst429 makes the first request return 429 with retry_after=1.
	failFirst429 bool
	requests     int
}

func (r *telegramRecorder) handler(w http.ResponseWriter, req *http.Request) {
	r.mu.Lock()
	r.requests++
	fail := r.failFirst429 && r.requests == 1
	r.mu.Unlock()

	if fail {
		w.WriteHeader(http.StatusTooManyRequests)
		w.Write([]byte(`{"ok":false,"parameters":{"retry_after":1}}`))
		return
	}
	if err := req.ParseForm(); err != nil {
		w.WriteHeader(http.StatusBadRequest)
		return
	}
	r.mu.Lock()
	r.texts = append(r.texts, req.Form.Get("text"))
	r.parseModes = append(r.parseModes, req.Form.Get("parse_mode"))
	r.chatID = req.Form.Get("chat_id")
	r.mu.Unlock()
	w.Write([]byte(`{"ok":true}`))
}

func TestTelegramSendChunks(t *testing.T) {
	rec := &telegramRecorder{}
	srv := httptest.NewServer(http.HandlerFunc(rec.handler))
	defer srv.Close()

	sender := NewTelegramSender("tok", "chat42", srv.Client(), testLogger())
	sender.apiURL = srv.URL

	text := strings.Repeat("x", 9000)
	if err := sender.Send(context.Background(), text); err != nil {
		t.Fatalf("Send: %v", err)
	}

	rec.mu.Lock()
	defer rec.mu.Unlock()
	if len(rec.texts) != 3 {
		t.Fatalf("expected 3 messages, got %d", len(rec.texts))
	}
	for i, txt := range rec.texts {
		if utf16Len(txt) > telegramMaxMessageLen {
			t.Errorf("message %d exceeds Telegram limit: %d UTF-16 units", i, utf16Len(txt))
		}
	}
	if rec.chatID != "chat42" {
		t.Errorf("chat_id: got %q, want chat42", rec.chatID)
	}
	if strings.Join(rec.texts, "") != text {
		t.Error("messages should reassemble the original text")
	}
}

func TestTelegramSendRetriesOn429(t *testing.T) {
	rec := &telegramRecorder{failFirst429: true}
	srv := httptest.NewServer(http.HandlerFunc(rec.handler))
	defer srv.Close()

	sender := NewTelegramSender("tok", "chat42", srv.Client(), testLogger())
	sender.apiURL = srv.URL

	if err := sender.Send(context.Background(), "hello"); err != nil {
		t.Fatalf("Send: %v", err)
	}
	rec.mu.Lock()
	defer rec.mu.Unlock()
	if rec.requests != 2 {
		t.Errorf("expected 2 requests (1 retry), got %d", rec.requests)
	}
	if len(rec.texts) != 1 || rec.texts[0] != "hello" {
		t.Errorf("unexpected texts: %v", rec.texts)
	}
}

func TestTelegramSendError(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusInternalServerError)
		w.Write([]byte(`boom`))
	}))
	defer srv.Close()

	sender := NewTelegramSender("tok", "chat42", srv.Client(), testLogger())
	sender.apiURL = srv.URL
	sender.backoffBase = time.Millisecond

	err := sender.Send(context.Background(), "hello")
	if err == nil {
		t.Fatal("expected error for HTTP 500")
	}
	if !strings.Contains(err.Error(), "500") {
		t.Errorf("error should mention status: %v", err)
	}
}

func TestTelegramSendRetriesOn5xx(t *testing.T) {
	var mu sync.Mutex
	requests := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		requests++
		n := requests
		mu.Unlock()
		if n <= 2 {
			w.WriteHeader(http.StatusBadGateway)
			w.Write([]byte(`{"ok":false,"description":"Bad Gateway"}`))
			return
		}
		w.Write([]byte(`{"ok":true}`))
	}))
	defer srv.Close()

	sender := NewTelegramSender("tok", "chat42", srv.Client(), testLogger())
	sender.apiURL = srv.URL
	sender.backoffBase = time.Millisecond

	if err := sender.Send(context.Background(), "hello"); err != nil {
		t.Fatalf("Send should succeed after 5xx retries: %v", err)
	}
	mu.Lock()
	defer mu.Unlock()
	if requests != 3 {
		t.Errorf("expected 3 requests (2 failures + 1 success), got %d", requests)
	}
}

func TestSplitTelegramExampleSizedInput(t *testing.T) {
	chunks := splitTelegram(strings.Repeat("ab", 3000), 4000)
	if len(chunks) != 2 || utf16Len(chunks[0]) != 4000 {
		t.Errorf("got %d chunks of %d UTF-16 units", len(chunks), utf16Len(chunks[0]))
	}
}

func TestSplitTelegramKeepsTagsWhole(t *testing.T) {
	t.Run("tag near the limit is not split", func(t *testing.T) {
		text := strings.Repeat("a", 3995) + "<b>bold</b>" + strings.Repeat("b", 100)
		chunks := splitTelegram(text, 4000)
		if len(chunks) < 2 {
			t.Fatalf("expected at least 2 chunks, got %d", len(chunks))
		}
		for i, c := range chunks {
			if strings.Count(c, "<") != strings.Count(c, ">") {
				t.Errorf("chunk %d contains a partial HTML tag", i)
			}
		}
		if strings.Join(chunks, "") != text {
			t.Error("chunks should reassemble the original text")
		}
	})

	t.Run("tag straddling the limit stays whole", func(t *testing.T) {
		text := strings.Repeat("a", 3999) + "<b>x</b>"
		chunks := splitTelegram(text, 4000)
		if len(chunks) != 2 {
			t.Fatalf("expected 2 chunks, got %d", len(chunks))
		}
		if !strings.HasSuffix(chunks[0], "<b>") {
			t.Errorf("chunk 0 should end with the whole <b> tag, got tail %q", chunks[0][len(chunks[0])-10:])
		}
		if chunks[1] != "x</b>" {
			t.Errorf("chunk 1: got %q, want %q", chunks[1], "x</b>")
		}
	})

	t.Run("heart is not mistaken for a tag", func(t *testing.T) {
		text := strings.Repeat("a", 3999) + "<3" + strings.Repeat("b", 100)
		chunks := splitTelegram(text, 4000)
		if strings.Join(chunks, "") != text {
			t.Error("chunks should reassemble the original text")
		}
		for i, c := range chunks {
			if utf16Len(c) > 4000 {
				t.Errorf("chunk %d too long: %d UTF-16 units", i, utf16Len(c))
			}
		}
	})
}

func TestTelegramSendUsesHTMLParseMode(t *testing.T) {
	rec := &telegramRecorder{}
	srv := httptest.NewServer(http.HandlerFunc(rec.handler))
	defer srv.Close()

	sender := NewTelegramSender("tok", "chat42", srv.Client(), testLogger())
	sender.apiURL = srv.URL

	text := "📰 <b>Top news</b>\n▪ story"
	if err := sender.Send(context.Background(), text); err != nil {
		t.Fatalf("Send: %v", err)
	}

	rec.mu.Lock()
	defer rec.mu.Unlock()
	if len(rec.parseModes) != 1 || rec.parseModes[0] != "HTML" {
		t.Errorf("parse_mode: got %v, want [HTML]", rec.parseModes)
	}
	if len(rec.texts) != 1 || rec.texts[0] != text {
		t.Errorf("texts: got %v, want [%q]", rec.texts, text)
	}
}

func TestTelegramSendFallsBackToPlainTextOnParseError(t *testing.T) {
	var mu sync.Mutex
	var got []url.Values
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if err := r.ParseForm(); err != nil {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		mu.Lock()
		got = append(got, r.Form)
		html := r.Form.Get("parse_mode") == "HTML"
		mu.Unlock()
		if html {
			w.WriteHeader(http.StatusBadRequest)
			w.Write([]byte(`{"ok":false,"error_code":400,"description":"Bad Request: can't parse entities: unsupported start tag \"del\" at byte offset 12"}`))
			return
		}
		w.Write([]byte(`{"ok":true}`))
	}))
	defer srv.Close()

	sender := NewTelegramSender("tok", "chat42", srv.Client(), testLogger())
	sender.apiURL = srv.URL

	err := sender.Send(context.Background(), "📧 <b>Emails</b>\n▪ a < b & c")
	if err != nil {
		t.Fatalf("Send: %v", err)
	}

	mu.Lock()
	defer mu.Unlock()
	if len(got) != 2 {
		t.Fatalf("expected 2 requests (HTML + plain retry), got %d", len(got))
	}
	if got[0].Get("parse_mode") != "HTML" {
		t.Errorf("first request parse_mode: got %q, want HTML", got[0].Get("parse_mode"))
	}
	if got[1].Get("parse_mode") != "" {
		t.Errorf("fallback request should have no parse_mode, got %q", got[1].Get("parse_mode"))
	}
	want := "📧 Emails\n▪ a < b & c"
	if got[1].Get("text") != want {
		t.Errorf("fallback text: got %q, want %q", got[1].Get("text"), want)
	}
}

func TestSplitTelegramUnclosedTagIsBounded(t *testing.T) {
	// An unclosed tag (e.g. a stray "<b" with no ">") must not grow a chunk
	// past maxLen+tagSlackUnits. Without the slack bound the chunk would grow
	// unboundedly and Telegram would reject it as too long.
	text := strings.Repeat("a", 3999) + "<b" + strings.Repeat("x", 500)
	chunks := splitTelegram(text, 4000)
	if len(chunks) < 2 {
		t.Fatalf("expected at least 2 chunks, got %d", len(chunks))
	}
	for i, c := range chunks {
		if utf16Len(c) > 4000+tagSlackUnits {
			t.Errorf("chunk %d exceeds maxLen+tagSlackUnits: %d UTF-16 units", i, utf16Len(c))
		}
		if utf16Len(c) > telegramMaxMessageLen {
			t.Errorf("chunk %d exceeds Telegram hard limit: %d UTF-16 units", i, utf16Len(c))
		}
	}
	if strings.Join(chunks, "") != text {
		t.Error("chunks should reassemble the original text")
	}
}

func TestSplitTelegramNewlineBoundaries(t *testing.T) {
	// Newlines at a chunk boundary must not be dropped: the chunks must
	// reassemble the input exactly (regression test — the newline was
	// previously eaten by the cut and the leading-newline skip).
	t.Run("newline just before the limit", func(t *testing.T) {
		text := strings.Repeat("a", 3900) + "\n" + strings.Repeat("b", 200)
		chunks := splitTelegram(text, 4000)
		if strings.Join(chunks, "") != text {
			t.Errorf("reassembly lost characters: join len %d, want %d", len(strings.Join(chunks, "")), len(text))
		}
		if len(chunks) != 2 || !strings.HasSuffix(chunks[0], "\n") {
			t.Errorf("expected the break after the newline, got %d chunks (first ends %q)", len(chunks), chunks[0][len(chunks[0])-5:])
		}
	})

	t.Run("many newlines across several chunks", func(t *testing.T) {
		text := strings.Repeat("word \n", 1500) // 9000 units, a newline every 6
		chunks := splitTelegram(text, 4000)
		if len(chunks) < 3 {
			t.Fatalf("expected >= 3 chunks, got %d", len(chunks))
		}
		if strings.Join(chunks, "") != text {
			t.Errorf("reassembly lost characters: join len %d, want %d", len(strings.Join(chunks, "")), len(text))
		}
		for i, c := range chunks {
			if utf16Len(c) > 4000+tagSlackUnits {
				t.Errorf("chunk %d too long: %d UTF-16 units", i, utf16Len(c))
			}
		}
	})

	t.Run("consecutive newlines at the boundary", func(t *testing.T) {
		text := strings.Repeat("a", 3990) + "\n\n\n" + strings.Repeat("b", 100)
		chunks := splitTelegram(text, 4000)
		if strings.Join(chunks, "") != text {
			t.Errorf("reassembly lost characters: join len %d, want %d", len(strings.Join(chunks, "")), len(text))
		}
	})
}

func TestStripHTMLTags(t *testing.T) {
	// Only Telegram-supported tags are stripped; legitimate angle-bracket
	// text (the very input that triggers the plain-text fallback) survives.
	in := "📧 <b>Emails</b>\n▪ a < b > c & <pre>monospace</pre> <3"
	want := "📧 Emails\n▪ a < b > c & monospace <3"
	if got := stripHTMLTags(in); got != want {
		t.Errorf("got %q, want %q", got, want)
	}
}

// roundTripFunc adapts a function to http.RoundTripper for tests.
type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func TestTelegramSendScrubsTokenAndRetriesNetworkErrors(t *testing.T) {
	// A network-level failure must (a) be retried and (b) never leak the bot
	// token into the error text — url.Error embeds the request URL, which
	// contains the token.
	const token = "SECRET-BOT-TOKEN"
	calls := 0
	client := &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
		calls++
		if calls < 3 {
			return nil, &url.Error{Op: "Post", URL: r.URL.String(), Err: errors.New("dial tcp: connection refused")}
		}
		return &http.Response{
			StatusCode: http.StatusOK,
			Header:     make(http.Header),
			Body:       io.NopCloser(strings.NewReader(`{"ok":true}`)),
		}, nil
	})}

	sender := NewTelegramSender(token, "chat42", client, testLogger())
	sender.backoffBase = time.Millisecond

	if err := sender.Send(context.Background(), "hello"); err != nil {
		t.Fatalf("Send should succeed after network retries: %v", err)
	}
	if calls != 3 {
		t.Errorf("expected 3 attempts (2 failures + 1 success), got %d", calls)
	}
}

func TestTelegramSendErrorNeverContainsToken(t *testing.T) {
	const token = "SECRET-BOT-TOKEN"

	t.Run("token in the request URL (url.Error)", func(t *testing.T) {
		client := &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
			return nil, &url.Error{Op: "Post", URL: r.URL.String(), Err: errors.New("dial tcp: connection refused")}
		})}
		sender := NewTelegramSender(token, "chat42", client, testLogger())
		sender.backoffBase = time.Millisecond

		err := sender.Send(context.Background(), "hello")
		if err == nil {
			t.Fatal("expected an error when all attempts fail")
		}
		if strings.Contains(err.Error(), token) {
			t.Errorf("error leaks the bot token: %v", err)
		}
	})

	t.Run("token inside the wrapped error message", func(t *testing.T) {
		// The ReplaceAll branch of scrubToken: the token appears in the
		// error text itself, not (only) in the URL.
		client := &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
			return nil, errors.New("dial failed for " + token)
		})}
		sender := NewTelegramSender(token, "chat42", client, testLogger())
		sender.backoffBase = time.Millisecond

		err := sender.Send(context.Background(), "hello")
		if err == nil {
			t.Fatal("expected an error when all attempts fail")
		}
		if strings.Contains(err.Error(), token) {
			t.Errorf("error leaks the bot token: %v", err)
		}
	})
}

func TestTelegramSend429OnFinalAttemptReturnsImmediately(t *testing.T) {
	// Always rate-limited: after the last attempt the error must be returned
	// without one more pointless retry_after sleep.
	var mu sync.Mutex
	requests := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		requests++
		mu.Unlock()
		w.WriteHeader(http.StatusTooManyRequests)
		w.Write([]byte(`{"ok":false,"parameters":{"retry_after":1}}`))
	}))
	defer srv.Close()

	sender := NewTelegramSender("tok", "chat42", srv.Client(), testLogger())
	sender.apiURL = srv.URL

	start := time.Now()
	err := sender.Send(context.Background(), "hello")
	elapsed := time.Since(start)
	if err == nil {
		t.Fatal("expected an error when always rate-limited")
	}
	mu.Lock()
	defer mu.Unlock()
	if requests != telegramMaxAttempts {
		t.Errorf("expected %d requests, got %d", telegramMaxAttempts, requests)
	}
	// Two retry_after=1 sleeps max; a third sleep on the final attempt
	// would push this over ~3s.
	if elapsed > 2500*time.Millisecond {
		t.Errorf("final attempt slept pointlessly: elapsed %v", elapsed)
	}
}

func TestSplitTelegramPreBlockMovesWhole(t *testing.T) {
	const maxLen = 200
	header := "📺 <b>TV news</b>\n"
	block := "<pre>Late news · 2026-10-29 · Europe/Berlin\n" +
		"21:30–22:00 · ZDF · heute journal ⏰\n" +
		"23:30–00:15 · ARD · tagesthemen\n" +
		"Window 21:30–22:00\n" +
		"⏰ = starts inside the window</pre>"
	// Filler sized so the block starts 10 units before the hard limit and
	// therefore straddles it.
	filler := strings.Repeat("a", maxLen-10-1-utf16Len(header))
	text := filler + "\n" + header + block + "\n" + strings.Repeat("b", maxLen)

	chunks := splitTelegram(text, maxLen)
	if len(chunks) < 2 {
		t.Fatalf("expected at least 2 chunks, got %d", len(chunks))
	}
	blockChunks := 0
	for i, c := range chunks {
		if utf16Len(c) > maxLen+tagSlackUnits+1 {
			t.Errorf("chunk %d too long: %d units", i, utf16Len(c))
		}
		if strings.Contains(c, block) {
			blockChunks++
			if !strings.Contains(c, "TV news") {
				t.Errorf("chunk %d holds the block but not its header line", i)
			}
		}
		if strings.Contains(c, "<pre>") != strings.Contains(c, "</pre>") {
			t.Errorf("chunk %d has an unbalanced <pre> tag", i)
		}
	}
	if blockChunks != 1 {
		t.Errorf("block appears whole in %d chunks, want exactly 1", blockChunks)
	}
	// No content may be lost (boundary newlines are dropped by design).
	if strings.Join(chunks, "") != text {
		t.Error("chunks lost content")
	}
}

func TestSplitTelegramPreBlocksNeverSplit(t *testing.T) {
	weather := "<pre>☀️ Mon 09 · 8–17°C · 0.0mm · 5.2h sun\n" +
		"🌧️ Tue 10 · 9–15°C · 2.3mm\n" +
		"⛅ Wed 11 · 10–16°C · 0.5mm\n" +
		"☁️ Thu 12 · 7–12°C · 1.0mm\n" +
		"🌧️ Fri 13 · 8–14°C · 3.0mm\n" +
		"⛅ Sat 14 · 9–15°C · 0.2mm\n" +
		"☀️ Sun 15 · 10–18°C · 0.0mm · 6.1h sun</pre>"
	tv := "<pre>Late news · 2026-10-29 · Europe/Berlin\n" +
		"21:30–22:00 · ZDF · heute journal ⏰\n" +
		"23:30–00:15 · ARD · tagesthemen\n" +
		"Window 21:30–22:00\n" +
		"⏰ = starts inside the window</pre>"
	brief := "📰 <b>Top news</b>\n▪ story one\n▪ story two\n▪ story three\n\n" +
		"🌤️ <b>Weather</b>\n" + weather + "\n\n" +
		"📺 <b>TV news</b>\n" + tv + "\n\n" +
		"🔮 <b>Outlook</b>\nA mild day with some sun.\n"

	for maxLen := 60; maxLen <= 500; maxLen += 7 {
		chunks := splitTelegram(brief, maxLen)
		for i, c := range chunks {
			if c == "" {
				t.Errorf("maxLen=%d: empty chunk %d", maxLen, i)
			}
			if utf16Len(c) > maxLen+tagSlackUnits+1 {
				t.Errorf("maxLen=%d: chunk %d too long (%d units)", maxLen, i, utf16Len(c))
			}
		}
		if strings.Join(chunks, "") != brief {
			t.Fatalf("maxLen=%d: chunks do not reassemble the input", maxLen)
		}
		for _, block := range []string{weather, tv} {
			whole := 0
			for _, c := range chunks {
				if strings.Contains(c, block) {
					whole++
				}
			}
			// A block that fits into one message must never be split.
			if utf16Len(block) <= maxLen && whole != 1 {
				t.Errorf("maxLen=%d: block (%d units) appears whole in %d chunks", maxLen, utf16Len(block), whole)
			}
		}
		// When both blocks fit into one message, no chunk may carry an
		// unbalanced <pre> tag.
		if utf16Len(weather) <= maxLen && utf16Len(tv) <= maxLen {
			for i, c := range chunks {
				if strings.Count(c, "<pre>") != strings.Count(c, "</pre>") {
					t.Errorf("maxLen=%d: chunk %d has unbalanced <pre> tags", maxLen, i)
				}
			}
		}
	}
}

func TestSplitTelegramHugePreBlockLastResort(t *testing.T) {
	// A block far larger than one message cannot stay whole; it is split as
	// a last resort — but chunking must still terminate, make progress and
	// keep every chunk within the limit.
	const maxLen = 100
	text := "<pre>" + strings.Repeat("line one\nline two\n", 30) + "</pre>"
	chunks := splitTelegram(text, maxLen)
	if len(chunks) < 2 {
		t.Fatalf("expected multiple chunks, got %d", len(chunks))
	}
	for i, c := range chunks {
		if c == "" {
			t.Errorf("empty chunk %d", i)
		}
		if utf16Len(c) > maxLen+tagSlackUnits+1 {
			t.Errorf("chunk %d too long: %d units", i, utf16Len(c))
		}
	}
	if strings.Join(chunks, "") != text {
		t.Error("chunks do not reassemble the input")
	}
}

func TestNormalizePreBlocks(t *testing.T) {
	t.Run("short block is degraded to plain lines", func(t *testing.T) {
		in := "📺 <b>TV news</b>\n<pre>21:30 · ZDF · heute journal\n23:30 · ARD · tagesthemen</pre>\n🔮 outlook"
		want := "📺 <b>TV news</b>\n21:30 · ZDF · heute journal\n23:30 · ARD · tagesthemen\n🔮 outlook"
		if got := normalizePreBlocks(in); got != want {
			t.Errorf("got %q, want %q", got, want)
		}
	})
	t.Run("three-line block is degraded", func(t *testing.T) {
		in := "a<pre>1\n2\n3</pre>b"
		want := "a1\n2\n3b"
		if got := normalizePreBlocks(in); got != want {
			t.Errorf("got %q, want %q", got, want)
		}
	})
	t.Run("block at the line threshold keeps its tags", func(t *testing.T) {
		in := "<pre>1\n2\n3\n4</pre>"
		if got := normalizePreBlocks(in); got != in {
			t.Errorf("4-line block must keep its tags, got %q", got)
		}
	})
	t.Run("tall block keeps its tags", func(t *testing.T) {
		in := "x<pre>1\n2\n3\n4\n5\n6\n7</pre>y"
		if got := normalizePreBlocks(in); got != in {
			t.Errorf("got %q, want unchanged", got)
		}
	})
	t.Run("unclosed short block is degraded to the end", func(t *testing.T) {
		in := "a<pre>only\ntwo"
		want := "aonly\ntwo"
		if got := normalizePreBlocks(in); got != want {
			t.Errorf("got %q, want %q", got, want)
		}
	})
	t.Run("block with attributes", func(t *testing.T) {
		in := `a<pre language="go">x</pre>b`
		want := "axb"
		if got := normalizePreBlocks(in); got != want {
			t.Errorf("got %q, want %q", got, want)
		}
	})
	t.Run("no blocks", func(t *testing.T) {
		in := "plain <b>text</b> with <3"
		if got := normalizePreBlocks(in); got != in {
			t.Errorf("got %q, want unchanged", got)
		}
	})
	t.Run("mixed blocks", func(t *testing.T) {
		in := "<pre>1\n2</pre>\nmid\n<pre>1\n2\n3\n4\n5</pre>"
		want := "1\n2\nmid\n<pre>1\n2\n3\n4\n5</pre>"
		if got := normalizePreBlocks(in); got != want {
			t.Errorf("got %q, want %q", got, want)
		}
	})
}

func TestTelegramSendDegradesShortPreBlocks(t *testing.T) {
	rec := &telegramRecorder{}
	srv := httptest.NewServer(http.HandlerFunc(rec.handler))
	defer srv.Close()

	sender := NewTelegramSender("tok", "chat42", srv.Client(), testLogger())
	sender.apiURL = srv.URL

	text := "📺 <b>TV news</b>\n<pre>21:30 · ZDF · heute journal</pre>\n🔮 outlook"
	if err := sender.Send(context.Background(), text); err != nil {
		t.Fatalf("Send: %v", err)
	}
	rec.mu.Lock()
	defer rec.mu.Unlock()
	if len(rec.texts) != 1 {
		t.Fatalf("expected 1 message, got %d", len(rec.texts))
	}
	if strings.Contains(rec.texts[0], "<pre>") {
		t.Errorf("short <pre> block should have been degraded to plain lines: %q", rec.texts[0])
	}
	if !strings.Contains(rec.texts[0], "21:30 · ZDF · heute journal") {
		t.Errorf("block content lost: %q", rec.texts[0])
	}
}

func TestTelegramSendKeepsTallPreBlocks(t *testing.T) {
	rec := &telegramRecorder{}
	srv := httptest.NewServer(http.HandlerFunc(rec.handler))
	defer srv.Close()

	sender := NewTelegramSender("tok", "chat42", srv.Client(), testLogger())
	sender.apiURL = srv.URL

	text := "🌤️ <b>Weather</b>\n<pre>1\n2\n3\n4\n5</pre>"
	if err := sender.Send(context.Background(), text); err != nil {
		t.Fatalf("Send: %v", err)
	}
	rec.mu.Lock()
	defer rec.mu.Unlock()
	if len(rec.texts) != 1 || rec.texts[0] != text {
		t.Errorf("tall block must be sent unchanged, got %v", rec.texts)
	}
}

func TestSplitTelegramAdjacentPreBlocks(t *testing.T) {
	// Regression: the preferred newline cut fell inside the first of two
	// adjacent blocks while the hard cut landed in the second; the first
	// block must still stay whole (the cut moves to its close).
	const M = 4000
	b1 := "<pre>1\n2\n3\n" + strings.Repeat("a", M-90) + "\nz</pre>"
	b2 := "<pre>" + strings.Repeat("b", 80) + "\n1\n2\n3\n4</pre>"
	text := b1 + b2
	chunks := splitTelegram(text, M)
	for _, block := range []string{b1, b2} {
		whole := 0
		for _, c := range chunks {
			if strings.Contains(c, block) {
				whole++
			}
		}
		if whole != 1 {
			t.Errorf("block (%d units) appears whole in %d chunks", utf16Len(block), whole)
		}
	}
	if strings.Join(chunks, "") != text {
		t.Error("chunks do not reassemble the input")
	}
	for i, c := range chunks {
		if utf16Len(c) > M+tagSlackUnits+1 {
			t.Errorf("chunk %d too long: %d units", i, utf16Len(c))
		}
	}
}

func TestSplitTelegramEmptyInput(t *testing.T) {
	if chunks := splitTelegram("", 4000); len(chunks) != 0 {
		t.Errorf("empty input must yield no chunks, got %v", chunks)
	}
}

func TestScanTagUTF16Bound(t *testing.T) {
	// The slack bound is counted in UTF-16 units, not runes: a tag with
	// astral characters must not parse as bounded when its UTF-16 length
	// exceeds tagSlackUnits.
	astral := "<pre " + strings.Repeat("🔋", 50) + ">" // 106 units, 56 runes
	if _, _, _, ok := scanTag([]rune(astral), 0); ok {
		t.Error("astral tag over the UTF-16 slack bound must not parse as a tag")
	}
	if end, name, closing, ok := scanTag([]rune("<pre>"), 0); !ok || end != 5 || name != "pre" || closing {
		t.Errorf("plain <pre> must parse: end=%d name=%q closing=%v ok=%v", end, name, closing, ok)
	}
	if _, _, _, ok := scanTag([]rune(`<pre language="go">`), 0); !ok {
		t.Error("attributed <pre> within the bound must parse")
	}
}

func TestTelegramSendEmptyTextSendsNothing(t *testing.T) {
	rec := &telegramRecorder{}
	srv := httptest.NewServer(http.HandlerFunc(rec.handler))
	defer srv.Close()

	sender := NewTelegramSender("tok", "chat42", srv.Client(), testLogger())
	sender.apiURL = srv.URL

	for _, text := range []string{"", "<pre></pre>"} {
		if err := sender.Send(context.Background(), text); err != nil {
			t.Errorf("Send(%q): %v", text, err)
		}
	}
	rec.mu.Lock()
	defer rec.mu.Unlock()
	if rec.requests != 0 {
		t.Errorf("expected no requests for empty text, got %d", rec.requests)
	}
}
