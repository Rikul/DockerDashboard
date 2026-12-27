package alerts

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/Rikul/DockerDashboard/backend/internal/events"
)

type request struct {
	header http.Header
	body   string
}

// receiver is a webhook endpoint answering with each status in turn, then 200.
func receiver(t *testing.T, statuses ...int) (*httptest.Server, <-chan request) {
	t.Helper()
	got := make(chan request, 10)
	n := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		if n < len(statuses) {
			w.Header().Set("Location", "/elsewhere")
			w.WriteHeader(statuses[n])
			n++
		}
		got <- request{r.Header, string(b)}
	}))
	t.Cleanup(srv.Close)
	return srv, got
}

func TestFormats(t *testing.T) {
	msg := Message{Title: "my_db needs attention on nas", Lines: []string{"my_db: <!channel> & @everyone"}, Urgent: true}
	send := func(format string, m Message) request {
		t.Helper()
		srv, got := receiver(t)
		w, err := NewWebhook(srv.URL, format)
		if err != nil {
			t.Fatal(err)
		}
		if err := w.Send(t.Context(), m); err != nil {
			t.Fatal(err)
		}
		return <-got
	}

	r := send("ntfy", msg)
	if r.body != msg.Lines[0] || r.header.Get("Title") != msg.Title || r.header.Get("Priority") != "high" || r.header.Get("Tags") != "rotating_light" {
		t.Errorf("ntfy: %q %v", r.body, r.header)
	}
	msg.Urgent = false
	if r = send("ntfy", msg); r.header.Get("Priority") != "" || r.header.Get("Tags") != "warning" {
		t.Errorf("ntfy, not urgent: %v", r.header)
	}

	var slack struct{ Text string }
	if err := json.Unmarshal([]byte(send("slack", msg).body), &slack); err != nil {
		t.Fatal(err)
	}
	if want := "*my_db needs attention on nas*\nmy_db: &lt;!channel&gt; &amp; @everyone"; slack.Text != want {
		t.Errorf("slack: got %q, want %q", slack.Text, want)
	}

	var discord struct {
		Content         string
		AllowedMentions struct{ Parse []string } `json:"allowed_mentions"`
	}
	if err := json.Unmarshal([]byte(send("Discord", msg).body), &discord); err != nil {
		t.Fatal(err)
	}
	if want := "**my\\_db needs attention on nas**\nmy\\_db: <!channel> & @everyone"; discord.Content != want {
		t.Errorf("discord: got %q, want %q", discord.Content, want)
	}
	if discord.AllowedMentions.Parse == nil || len(discord.AllowedMentions.Parse) != 0 {
		t.Errorf("discord must not mention anyone: %+v", discord.AllowedMentions)
	}
}

func TestLongMessageIsCut(t *testing.T) {
	var m Message
	for range 100 {
		m.Lines = append(m.Lines, strings.Repeat("x", 99))
	}
	if got := m.text(); len(got) > maxText+50 || !strings.HasSuffix(got, "\n…and 85 more") {
		t.Errorf("%d bytes, ending %q", len(got), got[len(got)-30:])
	}
}

func TestNewWebhook(t *testing.T) {
	for _, tt := range []struct{ url, format, want string }{
		{"https://ntfy.sh/topic", "", Ntfy},
		{"https://hooks.slack.com/services/T/B/x", "", Slack},
		{"https://discord.com/api/webhooks/1/x", "", Discord},
		{"https://chat.example.com/hooks/x", "slack", Slack},
	} {
		if w, err := NewWebhook(tt.url, tt.format); err != nil || w.Format() != tt.want {
			t.Errorf("%s: got %+v, %v", tt.url, w, err)
		}
	}
	for _, tt := range []struct{ url, format string }{
		{"https://example.com/SECRET", ""},
		{"https://example.com/SECRET", "teams"},
		{"example.com/SECRET", "slack"},
		{"https://exa mple.com/SECRET", "slack"},
	} {
		if _, err := NewWebhook(tt.url, tt.format); err == nil || strings.Contains(err.Error(), "SECRET") {
			t.Errorf("%s %q: want an error without the address, got %v", tt.url, tt.format, err)
		}
	}
}

func TestSendErrors(t *testing.T) {
	for status, retry := range map[int]bool{301: false, 302: false, 403: false, 404: false, 429: true, 500: true, 503: true} {
		srv, _ := receiver(t, status)
		w, _ := NewWebhook(srv.URL+"/SECRET", "slack")
		err := w.Send(t.Context(), Message{Title: "x"})
		se, ok := err.(*sendError)
		if !ok || se.retry != retry || strings.Contains(se.msg, "SECRET") {
			t.Errorf("HTTP %d: got %#v", status, err)
		}
	}
	w, _ := NewWebhook("http://127.0.0.1:1/SECRET", "slack")
	if se, ok := w.Send(t.Context(), Message{}).(*sendError); !ok || !se.retry || strings.Contains(se.msg, "SECRET") {
		t.Errorf("connection refused: got %#v", se)
	}
}

type fakeSource []Container

func (f fakeSource) Attention(context.Context) ([]Container, error) { return f, nil }
func (f fakeSource) HostName(context.Context) string                { return "nas" }

func TestMonitorDeliversAfterRetry(t *testing.T) {
	old := retryAfter
	retryAfter = []time.Duration{time.Millisecond}
	t.Cleanup(func() { retryAfter = old })
	srv, got := receiver(t, 500)
	w, err := NewWebhook(srv.URL, "ntfy")
	if err != nil {
		t.Fatal(err)
	}
	m := New(fakeSource{ct("web")}, w, time.Minute)
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan struct{})
	go func() { m.deliver(ctx); close(done) }()
	defer func() { cancel(); <-done }()

	code := 1
	m.Event(events.Event{ID: "web", Kind: events.Died, ExitCode: &code, Time: m.started.Add(-time.Hour)}) // old news
	m.check(ctx, time.Now().Add(groupWait))
	m.Event(events.Event{ID: "web", Kind: events.Died, ExitCode: &code, Time: time.Now()})
	m.check(ctx, time.Now().Add(groupWait))
	for range 2 { // the failed attempt and the retry
		select {
		case r := <-got:
			if r.header.Get("Title") != "web needs attention on nas" || r.body != "web: Died (exit code 1), then started again" {
				t.Errorf("got %q %q", r.header.Get("Title"), r.body)
			}
		case <-time.After(5 * time.Second):
			t.Fatal("no message")
		}
	}
}
