package alerts

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"
)

// Message is one alert.
type Message struct {
	Title  string
	Lines  []string
	Urgent bool
}

// Webhook formats.
const (
	Ntfy    = "ntfy"
	Slack   = "slack"
	Discord = "discord"
)

// These keep a message under the lowest limit of the three services
// (Discord's 2000 characters). Escaping at most doubles a Discord title, so
// the title and formatting fit in what maxText leaves.
const (
	maxText  = 1500 // all lines together, after escaping
	maxLine  = 300  // one line, before escaping
	maxTitle = 200  // before escaping
)

// Webhook posts messages to one URL. The URL is a secret (anyone who has it
// can post), so errors never contain it.
type Webhook struct {
	url    string
	host   string
	format string
	http   *http.Client
}

// NewWebhook checks the address and format. An empty format is worked out
// from the host for ntfy.sh, Slack and Discord.
func NewWebhook(rawURL, format string) (*Webhook, error) {
	u, err := url.Parse(rawURL)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
		return nil, errors.New("ALERT_WEBHOOK_URL must be a full http:// or https:// address")
	}
	format = strings.ToLower(strings.TrimSpace(format))
	if format == "" {
		switch strings.ToLower(u.Hostname()) {
		case "ntfy.sh":
			format = Ntfy
		case "hooks.slack.com":
			format = Slack
		case "discord.com", "discordapp.com":
			format = Discord
		default:
			return nil, fmt.Errorf("set ALERT_WEBHOOK_FORMAT to ntfy, slack or discord: it can't be told from the host %s", u.Host)
		}
	}
	switch format {
	case Ntfy, Slack, Discord:
	default:
		return nil, fmt.Errorf("ALERT_WEBHOOK_FORMAT must be ntfy, slack or discord, not %q", format)
	}
	return &Webhook{
		url: rawURL, host: u.Host, format: format,
		http: &http.Client{
			Timeout: 15 * time.Second,
			// Following a redirect turns the POST into a GET, which would
			// look like a success without delivering anything.
			CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
		},
	}, nil
}

// Host is where messages go, without the secret part of the address.
func (w *Webhook) Host() string { return w.host }

// Format is ntfy, slack or discord.
func (w *Webhook) Format() string { return w.format }

// sendError is a failed delivery.
type sendError struct {
	msg   string
	retry bool          // trying again may help
	after time.Duration // how long the service asked to wait, if it did
}

func (e *sendError) Error() string { return e.msg }

// Send delivers m, trying once.
func (w *Webhook) Send(ctx context.Context, m Message) error {
	req, err := w.request(ctx, m)
	if err != nil {
		return &sendError{msg: "could not build the webhook request"}
	}
	resp, err := w.http.Do(req)
	if err != nil {
		var ue *url.Error // its text includes the address
		if errors.As(err, &ue) {
			err = ue.Err
		}
		return &sendError{msg: fmt.Sprintf("%s: %v", w.host, err), retry: true}
	}
	defer resp.Body.Close()
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 64<<10)) // so the connection can be reused
	switch code := resp.StatusCode; {
	case code < 300:
		return nil
	case code < 400:
		return &sendError{msg: fmt.Sprintf("%s answered HTTP %d, a redirect: set ALERT_WEBHOOK_URL to the final address", w.host, code)}
	default:
		e := &sendError{
			// The response body is left out, as it can repeat the address.
			msg:   strings.TrimSpace(fmt.Sprintf("%s answered HTTP %d %s", w.host, code, http.StatusText(code))),
			retry: code >= 500 || code == http.StatusTooManyRequests || code == http.StatusRequestTimeout,
		}
		if s, err := strconv.ParseFloat(resp.Header.Get("Retry-After"), 64); err == nil && s > 0 {
			e.after = time.Duration(min(s, 3600) * float64(time.Second))
		}
		return e
	}
}

func (w *Webhook) request(ctx context.Context, m Message) (*http.Request, error) {
	title := cut(m.Title, maxTitle)
	var (
		body        []byte
		err         error
		contentType = "application/json"
	)
	switch w.format {
	case Ntfy:
		body, contentType = []byte(m.text(strings.NewReplacer())), "text/plain; charset=utf-8"
	case Slack:
		// These three characters are Slack's control characters.
		esc := strings.NewReplacer("&", "&amp;", "<", "&lt;", ">", "&gt;")
		body, err = json.Marshal(map[string]any{"text": "*" + esc.Replace(title) + "*\n" + m.text(esc)})
	case Discord:
		esc := strings.NewReplacer(`\`, `\\`, "*", `\*`, "_", `\_`, "~", `\~`, "`", "\\`", "|", `\|`)
		body, err = json.Marshal(map[string]any{
			"content":          "**" + esc.Replace(title) + "**\n" + m.text(esc),
			"allowed_mentions": map[string]any{"parse": []string{}},
		})
	}
	if err != nil {
		return nil, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, w.url, bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", contentType)
	if w.format == Ntfy {
		req.Header.Set("Title", mime.QEncoding.Encode("utf-8", title))
		if m.Urgent {
			req.Header.Set("Priority", "high")
			req.Header.Set("Tags", "rotating_light")
		} else {
			req.Header.Set("Tags", "warning")
		}
	}
	return req, nil
}

// cut shortens s to at most n bytes, plus an ellipsis, between characters.
func cut(s string, n int) string {
	if len(s) <= n {
		return s
	}
	for n > 0 && !utf8.RuneStart(s[n]) {
		n--
	}
	return s[:n] + "…"
}

// text escapes and joins the lines, leaving out those that don't fit.
func (m Message) text(esc *strings.Replacer) string {
	var b strings.Builder
	for i, l := range m.Lines {
		l = esc.Replace(cut(l, maxLine))
		if i > 0 && b.Len()+len(l) > maxText {
			fmt.Fprintf(&b, "\n…and %d more", len(m.Lines)-i)
			break
		}
		if i > 0 {
			b.WriteByte('\n')
		}
		b.WriteString(l)
	}
	return b.String()
}
