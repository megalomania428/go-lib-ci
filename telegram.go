// Package ci is documented in doc.go.
package ci

// cspell:ignore apihttp apos QUOT

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/go-telegram/bot"
	"github.com/go-telegram/bot/models"
)

// telegramResponseLimit bounds a Bot API reply. A longer one is not parsed in part,
// because the cut could hide that the post was delivered.
const telegramResponseLimit = 1 << 20

// telegramTokenChars are the bytes allowed in a bot token, which travels in the path.
const telegramTokenChars = "ABCDEFGHIJKLMNOPQRSTUVWXYZ" +
	"abcdefghijklmnopqrstuvwxyz0123456789:_-"

// telegramSpace is the whitespace allowed between JSON tokens, plus form feed.
const telegramSpace = " \t\n\f\r"

// telegramQuotes turns the quote spellings of HTML pages and script literals into JSON
// quotes, so damaged replies show the same keys.
var telegramQuotes = strings.NewReplacer(
	"'", `"`, "&quot;", `"`, "&QUOT;", `"`, "&apos;", `"`, "&#34;", `"`, "&#39;", `"`,
	"&#x22;", `"`, "&#x27;", `"`, "&#X22;", `"`, "&#X27;", `"`, `\u0022`, `"`,
	`\u0027`, `"`, `\x22`, `"`, `\x27`, `"`,
)

// TelegramAPIError represents an unsuccessful Telegram API response or a redirect,
// which is never followed.
type TelegramAPIError struct {
	// Code is the 3xx status of a redirect, or Telegram's error_code or the unsuccessful
	// HTTP status. Other codes below 400 become 500, and codes beyond int saturate.
	Code int
	// Description is the diagnostic supplied by the Bot API, the start of the reply or
	// a note on a redirect, with the bot token redacted and control characters escaped,
	// at most 8192 bytes.
	Description string
	retryAfter  time.Duration
	// rateLimited marks an unambiguous rate limit. A reply that may report a delivered
	// post never leads to another POST.
	rateLimited bool
}

// Error returns the API code and description.
func (e *TelegramAPIError) Error() string {
	return fmt.Sprintf("Telegram API %d: %s", e.Code, e.Description)
}

// TelegramClient sends rich posts without polling or an initialization request.
type TelegramClient struct {
	token, server string
	http          *http.Client
	backoff       BackoffOptions
	stderr        io.Writer
	bot           *bot.Bot
}

// TelegramOption configures NewTelegramClient.
type TelegramOption func(*TelegramClient)

// WithTelegramToken sets the required bot token. Surrounding whitespace is trimmed.
func WithTelegramToken(token string) TelegramOption {
	return func(c *TelegramClient) { c.token = token }
}

// WithTelegramServerURL overrides the trusted HTTP(S) Bot API base URL, which may have
// a path prefix. The server receives the token in the request path.
func WithTelegramServerURL(u string) TelegramOption {
	return func(c *TelegramClient) { c.server = strings.TrimRight(u, "/") }
}

// WithTelegramHTTPClient overrides the HTTP client. Its CheckRedirect is not used:
// Telegram requests never follow a redirect, unless the Transport follows it itself.
func WithTelegramHTTPClient(h *http.Client) TelegramOption {
	return func(c *TelegramClient) { c.http = h }
}

// WithTelegramBackoff overrides the retry schedule.
func WithTelegramBackoff(b BackoffOptions) TelegramOption {
	return func(c *TelegramClient) { c.backoff = b }
}

// WithTelegramStderr sets diagnostic output.
func WithTelegramStderr(w io.Writer) TelegramOption {
	return func(c *TelegramClient) { c.stderr = w }
}

// NewTelegramClient validates configuration and skips getMe. The token may hold only
// ASCII letters, digits, ':', '_' and '-'. The server URL needs http or https and a
// host, and no userinfo, query or fragment.
func NewTelegramClient(opts ...TelegramOption) (*TelegramClient, error) {
	c := &TelegramClient{server: "https://api.telegram.org",
		http: newAPIHTTPClient(), stderr: os.Stderr}
	for _, opt := range opts {
		opt(c)
	}
	c.token = strings.TrimSpace(c.token)
	if c.token == "" {
		return nil, fmt.Errorf("NewTelegramClient: token: %w", ErrMissingOption)
	}
	// Neither error quotes the value: the token is a secret and a URL may hold one.
	if strings.Trim(c.token, telegramTokenChars) != "" {
		return nil, errors.New("NewTelegramClient: invalid bot token")
	}
	if !validTelegramServer(c.server) {
		return nil, errors.New("NewTelegramClient: invalid server URL")
	}
	if c.http == nil {
		c.http = newAPIHTTPClient()
	}
	if c.stderr == nil {
		c.stderr = os.Stderr
	}
	// A followed redirect could resend the POST elsewhere or let a GET reply stand in
	// for the post. The copy leaves the caller's client as it is.
	h := *c.http
	h.CheckRedirect = func(*http.Request, []*http.Request) error {
		return http.ErrUseLastResponse
	}
	// http.Client parses Location before CheckRedirect, so a malformed one would fail
	// the request instead of returning the redirect.
	base := h.Transport
	if base == nil {
		base = http.DefaultTransport
	}
	h.Transport = telegramRedirectTransport{base}
	// New fails only for an empty token, rejected above, or for getMe, which is skipped.
	c.bot, _ = bot.New(c.token, bot.WithSkipGetMe(), bot.WithServerURL(c.server),
		bot.WithHTTPClient(0, &telegramHTTP{client: &h, token: c.token}))
	return c, nil
}

// validTelegramServer takes the authority after the first scheme separator, so a URL
// nested in the path of a proxy base cannot hide userinfo.
func validTelegramServer(base string) bool {
	_, rest, _ := strings.Cut(base, ":")
	rest, nested := strings.CutPrefix(rest, "//")
	authority, _, _ := strings.Cut(rest, "/")
	unsafe := func(r rune) bool { return unicode.IsControl(r) || unicode.IsSpace(r) }
	if !nested || authority == "" || strings.Contains(authority, "@") ||
		strings.Contains(base, `\`) || strings.IndexFunc(base, unsafe) >= 0 {
		return false
	}
	return validGitHubBase(base)
}

type postConfig struct {
	chat, markdown string
	documents      []string
	silent         bool
}

// PostOption configures SendRichPost.
type PostOption func(*postConfig)

// WithPostChat sets the required @username or numeric chat ID.
func WithPostChat(chat string) PostOption {
	return func(c *postConfig) { c.chat = chat }
}

// WithPostMarkdown sets the required Rich Markdown text.
func WithPostMarkdown(md string) PostOption {
	return func(c *postConfig) { c.markdown = md }
}

// WithPostDocuments sets ordered files embedded at the end of the post. Each must be a
// regular file whose base name is valid UTF-8 without control characters.
func WithPostDocuments(paths ...string) PostOption {
	return func(c *postConfig) { c.documents = paths }
}

// WithPostSilent disables notification sound.
func WithPostSilent(on bool) PostOption { return func(c *postConfig) { c.silent = on } }

// SendRichPost sends one Rich Message, reopening every document for each retry. The
// chat is trimmed, the Markdown is sent as given. A document is sent with the size it
// had when opened and is held in memory with the whole form.
//
// Only connection failures and unambiguous rate limits retry. retry_after adds to the
// backoff and counts toward its budget. Success needs a 2xx reply of at most 1 MiB
// with ok true and a result object.
//
// Errors and retry lines redact the bot token. errors.Is sees the whole chain, while
// errors.As reaches only the redacted *TelegramAPIError.
func (c *TelegramClient) SendRichPost(ctx context.Context, opts ...PostOption) error {
	p := &postConfig{}
	for _, opt := range opts {
		opt(p)
	}
	chat := strings.TrimSpace(p.chat)
	if chat == "" {
		return fmt.Errorf("SendRichPost: chat: %w", ErrMissingOption)
	}
	if strings.TrimSpace(p.markdown) == "" {
		return fmt.Errorf("SendRichPost: markdown: %w", ErrMissingOption)
	}
	err := Retry(ctx, RetryOptions{Name: "Telegram rich post", BackoffOptions: c.backoff,
		Stderr: c.stderr, IdleCloser: transportIdleCloser(c.http)},
		func(ctx context.Context) error {
			err := c.sendPost(ctx, chat, p)
			if err == nil {
				return nil
			}
			// The raw chain decides, while the log and the caller get the redacted one.
			safe := &telegramError{cause: err, token: c.token}
			// A reply that began proves the request was sent, whatever its read error holds.
			var read telegramReadError
			if errors.As(err, &read) {
				return &stopRetry{safe}
			}
			var api *TelegramAPIError
			if errors.As(err, &api) && api.rateLimited {
				return &retryPause{safe, api.retryAfter}
			}
			// A lost response may hide a delivered post, so only unsent posts are retried.
			if !requestUnsent(err) {
				return &stopRetry{safe}
			}
			return safe
		})
	if err != nil {
		// Retry may wrap the last failure, as after a canceled wait, in a type without
		// Format, so the result is redacted once more.
		return &telegramError{cause: err, token: c.token}
	}
	return nil
}
func (c *TelegramClient) sendPost(ctx context.Context, chat string, p *postConfig) error {
	rich := models.InputRichMessage{Markdown: p.markdown}
	for i, path := range p.documents {
		name := filepath.Base(path)
		if !validSegment(name) {
			return fmt.Errorf("%s: invalid Telegram document name", path)
		}
		file, size, err := telegramOpen(path)
		if err != nil {
			return fmt.Errorf("open Telegram document: %w", err)
		}
		defer func() { _ = file.Close() }()
		id := fmt.Sprintf("doc%d", i)
		// Unique part names avoid collisions even when base names repeat.
		part := id + "-" + name
		document := &models.InputMediaDocument{
			Media:           "attach://" + part,
			MediaAttachment: &exactReader{file: file, left: size, path: path},
		}
		rich.Media = append(rich.Media, models.InputRichMessageMedia{ID: id, Media: document})
		label := escapeRichLabel(name)
		rich.Markdown += "\n\n[" + label + "](tg://document?id=" + id + ")"
	}
	_, err := c.bot.SendRichMessage(ctx, &bot.SendRichMessageParams{ChatID: chat,
		RichMessage: rich, DisableNotification: p.silent})
	return err
}

// telegramError hides the bot token from the text and the chain of an error. Unwrap
// exposes only a cleaned *TelegramAPIError: other causes, such as *url.Error, can hold
// the token.
type telegramError struct {
	cause error
	token string
}

func (e *telegramError) Error() string {
	return telegramSafeText(e.cause.Error(), e.token)
}
func (e *telegramError) Unwrap() error {
	var api *TelegramAPIError
	if !errors.As(e.cause, &api) {
		return nil
	}
	// A custom Transport may return its own *TelegramAPIError, so a copy is cleaned and
	// cut too: escapes can make it longer.
	safe := *api
	safe.Description = telegramLimitText(telegramSafeText(api.Description, e.token))
	return &safe
}

// Is answers only yes or no, so matching the raw chain reveals nothing of the token.
func (e *telegramError) Is(target error) bool { return errors.Is(e.cause, target) }

// Format prints the redacted text for every verb: a verb meant for other types would
// show the fields, and quoting could complete the token with a new escape.
func (e *telegramError) Format(f fmt.State, _ rune) {
	_, _ = io.WriteString(f, e.Error())
}

// telegramSafeText escapes control characters, so a document path or a reply cannot
// forge log lines, and then redacts the bot token, which an escape can complete.
func telegramSafeText(text, token string) string {
	var b strings.Builder
	for _, r := range text {
		if unicode.IsControl(r) {
			quoted := strconv.QuoteRune(r)
			b.WriteString(quoted[1 : len(quoted)-1])
			continue
		}
		b.WriteRune(r)
	}
	return redactTelegramToken(b.String(), token)
}

// redactTelegramToken also finds the token that proxies nest in percent or JSON escapes.
// Escapes are reduced as their last digit arrives, so nested layers cost linear time.
func redactTelegramToken(text, token string) string {
	if token == "" {
		return text
	}
	safe := strings.ReplaceAll(text, token, "[REDACTED]")
	if !strings.ContainsAny(safe, `%\`) {
		return safe
	}
	stack := make([]byte, 0, len(safe))
	for i := range len(safe) {
		b := safe[i]
		for {
			width := telegramEscapeWidth(stack)
			decoded, ok := telegramEscapeByte(stack, width, b)
			if !ok {
				break
			}
			stack, b = stack[:len(stack)-width], decoded
		}
		if b != '\\' || len(stack) == 0 || stack[len(stack)-1] != '\\' {
			stack = append(stack, b)
		}
	}
	if normalized := string(stack); strings.Contains(normalized, token) {
		return strings.ReplaceAll(normalized, token, "[REDACTED]")
	}
	return safe
}

// telegramEscapeWidth returns the length of a %X or \u00X escape that one more hex
// digit completes, or 0.
func telegramEscapeWidth(stack []byte) int {
	n := len(stack)
	switch {
	case n >= 2 && stack[n-2] == '%':
		return 2
	case n >= 5 && string(stack[n-5:n-1]) == `\u00`:
		return 5
	}
	return 0
}

// telegramEscapeByte decodes a pending escape only into a visible ASCII character, so
// other text keeps its bytes.
func telegramEscapeByte(stack []byte, width int, low byte) (byte, bool) {
	if width == 0 {
		return 0, false
	}
	value, err := strconv.ParseUint(string([]byte{stack[len(stack)-1], low}), 16, 8)
	if err != nil || value < '!' || value > '~' {
		return 0, false
	}
	return byte(value), true
}

// escapeRichLabel escapes every ASCII punctuation character, which GFM-compatible Rich
// Markdown allows, so names like a_b*c$.txt are never parsed as markup.
func escapeRichLabel(s string) string {
	var b strings.Builder
	for _, r := range s {
		if strings.ContainsRune("!\"#$%&'()*+,-./:;<=>?@[\\]^_`{|}~", r) {
			b.WriteByte('\\')
		}
		b.WriteRune(r)
	}
	return b.String()
}

// telegramReadError marks a failure while reading a reply: a custom Transport may
// report a dial error there, though the post may already be delivered.
type telegramReadError struct{ error }

func (e telegramReadError) Unwrap() error { return e.error }

// telegramOpen opens a document; tests replace it to change a file after it is opened.
var telegramOpen = openRegularFile

// telegramRedirectTransport drops Location from a 3xx reply, so http.Client returns
// the reply as it is and telegramHTTP reports the status.
type telegramRedirectTransport struct{ base http.RoundTripper }

func (t telegramRedirectTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	resp, err := t.base.RoundTrip(req)
	if err == nil && resp.StatusCode >= 300 && resp.StatusCode < 400 {
		resp.Header.Del("Location")
	}
	return resp, err
}

// telegramLimitText cuts text to errorBodyLimit bytes on a UTF-8 boundary.
func telegramLimitText(text string) string {
	if len(text) <= errorBodyLimit {
		return text
	}
	end := errorBodyLimit
	for !utf8.RuneStart(text[end]) {
		end--
	}
	return text[:end]
}

// telegramHTTP preserves arbitrary API error codes that bot's sentinel errors omit.
type telegramHTTP struct {
	client *http.Client
	token  string
}

func (h *telegramHTTP) Do(req *http.Request) (*http.Response, error) {
	ctx, cancel := context.WithCancel(req.Context())
	defer cancel()
	resp, err := h.client.Do(req.WithContext(ctx))
	if err != nil {
		return nil, err
	}
	if resp.StatusCode >= 300 && resp.StatusCode < 400 {
		// The body of a redirect is not a Bot API reply and may never end.
		_ = resp.Body.Close()
		return nil, &TelegramAPIError{Code: resp.StatusCode,
			Description: "redirect not followed"}
	}
	stall := newStallBody(resp.Body, cancel)
	defer func() { _ = stall.Close() }()
	body, err := io.ReadAll(io.LimitReader(stall, telegramResponseLimit+1))
	if err != nil {
		return nil, telegramReadError{fmt.Errorf("read Telegram response: %w", err)}
	}
	if len(body) > telegramResponseLimit {
		return nil, errors.New("read Telegram response: larger than 1 MiB")
	}
	return h.decode(resp, body)
}

// decode accepts only a 2xx reply with ok true and a result object. bot gets a fixed
// body, so it never rejects a delivered post over the fields of the message.
func (h *telegramHTTP) decode(resp *http.Response, body []byte) (*http.Response, error) {
	status := resp.StatusCode
	success := status >= 200 && status < 300
	value, parsed := telegramJSON(body)
	if success && !parsed {
		return nil, errors.New("parse Telegram response: invalid JSON")
	}
	reply, _ := value.(map[string]any)
	accepted, isBool := reply["ok"].(bool)
	_, hasOK := reply["ok"]
	if success && accepted {
		if _, object := reply["result"].(map[string]any); !object {
			return nil, errors.New("parse Telegram response: expected a result object")
		}
		resp.Body = io.NopCloser(strings.NewReader(`{"ok":true,"result":{}}`))
		return resp, nil
	}
	errorCode, hasCode := reply["error_code"]
	apiCode, numeric := telegramInteger(errorCode)
	code := uint64(status)
	if numeric && apiCode != 0 && status < 500 {
		code = apiCode
	}
	if code < 400 {
		code = 500
	}
	description, _ := reply["description"].(string)
	if description == "" {
		description = strings.TrimSpace(strings.ToValidUTF8(string(body), "\uFFFD"))
	}
	description = telegramLimitText(telegramSafeText(description, h.token))
	err := &TelegramAPIError{Code: int(min(code, math.MaxInt)), Description: description}
	refusal := isBool && !accepted
	limited := numeric && apiCode == 429
	text, quoted := value.(string)
	malformed := (!parsed && telegramAPIFields(body)) ||
		(quoted && telegramAPIFields([]byte(text)))
	_, array := value.([]any)
	// A conflicting or damaged reply may report a delivered post: another POST would
	// duplicate it.
	if ((status == 429 && (refusal || !hasOK) && (limited || !hasCode)) ||
		(success && refusal && limited)) && !malformed && !array &&
		reply["result"] == nil && !telegramDuplicateFields(body) {
		err.rateLimited = true
		err.retryAfter = telegramPause(reply["parameters"])
	}
	return nil, err
}

// telegramJSON keeps numbers as text: an integer beyond float64 must neither round
// nor break the parse of the fields next to it.
func telegramJSON(body []byte) (any, bool) {
	if !json.Valid(body) {
		return nil, false
	}
	decoder := json.NewDecoder(bytes.NewReader(body))
	decoder.UseNumber()
	var value any
	// Valid JSON with numbers kept as text cannot fail to decode.
	_ = decoder.Decode(&value)
	return value, true
}

// telegramInteger accepts only a non-negative whole JSON number. Larger values than
// uint64 saturate.
func telegramInteger(value any) (uint64, bool) {
	number, _ := value.(json.Number)
	return decimalSeconds(string(number))
}

// telegramPause reads retry_after. A JSON number is never an HTTP date, so only whole
// seconds count, and a huge value saturates beyond any retry budget.
func telegramPause(parameters any) time.Duration {
	fields, _ := parameters.(map[string]any)
	seconds, _ := fields["retry_after"].(json.Number)
	delay, _ := retryAfter(string(seconds), time.Time{})
	return delay
}

// telegramAPIFields looks for API keys when a gateway drops the opening brace, quotes
// the reply in a script, or embeds it in HTML. Only this copy is normalized, never the
// displayed error.
func telegramAPIFields(input []byte) bool {
	text := telegramQuotes.Replace(strings.ReplaceAll(string(input), "&amp;", "&"))
	flat := make([]byte, 0, len(text))
	for i := range len(text) {
		b := text[i]
		if b == '"' && len(flat) > 0 && flat[len(flat)-1] == '\\' {
			flat = flat[:len(flat)-1]
		}
		if b != '\\' || len(flat) == 0 || flat[len(flat)-1] != '\\' {
			flat = append(flat, b)
		}
	}
	start := -1
	for i, b := range flat {
		if b != '"' {
			continue
		}
		rest := bytes.TrimLeft(flat[i+1:], telegramSpace)
		if after, found := bytes.CutPrefix(rest, []byte(":")); start >= 0 && found {
			var key string
			if json.Unmarshal(flat[start:i+1], &key) == nil &&
				telegramConflict(key, bytes.TrimLeft(after, telegramSpace)) {
				return true
			}
		}
		start = i
	}
	return false
}

// telegramConflict tells whether a key may report the outcome of the post. Unlike a
// Message object, a scalar result in a proxy page is no evidence of delivery.
func telegramConflict(key string, value []byte) bool {
	switch key {
	case "result":
		return len(value) == 0 || value[0] == '{'
	case "ok":
		return !bytes.HasPrefix(value, []byte("false"))
	case "error_code":
		return true
	}
	return false
}

// telegramDuplicateFields checks the top-level keys of the original reply, because
// decoding keeps only the last of repeated keys.
func telegramDuplicateFields(input []byte) bool {
	keys := map[string]bool{}
	depth, start, escaped := 0, -1, false
	for i, b := range input {
		if start >= 0 {
			if !escaped && b == '"' {
				rest := bytes.TrimLeft(input[i+1:], telegramSpace)
				if depth == 1 && bytes.HasPrefix(rest, []byte(":")) {
					var key string
					// A key with a broken escape counts as the empty key.
					_ = json.Unmarshal(input[start:i+1], &key)
					if keys[key] {
						return true
					}
					keys[key] = true
				}
				start = -1
			}
			escaped = !escaped && b == '\\'
			continue
		}
		switch b {
		case '"':
			start = i
		case '{', '[':
			depth++
		case '}', ']':
			depth = max(depth-1, 0)
		}
	}
	return false
}
