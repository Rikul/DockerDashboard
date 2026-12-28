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
	"unicode/utf8"

	"github.com/Rikul/DockerDashboard/backend/internal/attention"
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
	if got := m.text(strings.NewReplacer()); len(got) > maxText+50 || !strings.HasSuffix(got, "\n…and 85 more") {
		t.Errorf("%d bytes, ending %q", len(got), got[len(got)-30:])
	}
}

func TestDiscordLimitCountsEscaping(t *testing.T) {
	name := "a" + strings.Repeat("_", 100)
	many := Message{Title: "12 containers need attention on nas"}
	for range 12 {
		many.Lines = append(many.Lines, name+": Exited with code 1")
	}
	long := strings.Repeat("_", 3000)
	for _, m := range []Message{many, {Title: long, Lines: []string{long, long, long, long}}} {
		srv, got := receiver(t)
		w, _ := NewWebhook(srv.URL, Discord)
		if err := w.Send(t.Context(), m); err != nil {
			t.Fatal(err)
		}
		var d struct{ Content string }
		if err := json.Unmarshal([]byte((<-got).body), &d); err != nil {
			t.Fatal(err)
		}
		if n := utf8.RuneCountInString(d.Content); n > 2000 || !strings.Contains(d.Content, " more") {
			t.Errorf("%d characters, ending %q", n, d.Content[len(d.Content)-30:])
		}
	}
}

func TestSendErrorLeavesOutTheResponse(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, "cannot POST "+r.URL.Path, 404)
	}))
	defer srv.Close()
	w, _ := NewWebhook(srv.URL+"/SECRET", Slack)
	if err := w.Send(t.Context(), Message{Title: "x"}); err == nil || strings.Contains(err.Error(), "SECRET") || !strings.Contains(err.Error(), "HTTP 404 Not Found") {
		t.Errorf("got %v", err)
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
	srv, got := receiver(t, 500, 500, 500) // more often than there are waits
	w, err := NewWebhook(srv.URL, "ntfy")
	if err != nil {
		t.Fatal(err)
	}
	m := New(fakeSource{ct("web")}, w, time.Minute)
	m.retry = []time.Duration{time.Millisecond, time.Millisecond}
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan struct{})
	go func() { m.deliver(ctx); close(done) }()
	defer func() { cancel(); <-done }()

	code := 1
	m.Event(events.Event{ID: "web", Kind: events.Died, ExitCode: &code, Time: m.started.Add(-time.Hour)}) // old news
	m.check(ctx, time.Now().Add(groupWait))
	m.Event(events.Event{ID: "web", Kind: events.Died, ExitCode: &code, Time: time.Now()})
	m.check(ctx, time.Now().Add(groupWait))
	for range 4 { // the failed attempts and the one that works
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

func TestFullQueueKeepsProblemsForLater(t *testing.T) {
	w, _ := NewWebhook("http://127.0.0.1:1", Slack)
	m := New(fakeSource{ct("web", exited)}, w, time.Minute)
	for range queueSize {
		m.queue <- Message{}
	}
	now := time.Now()
	m.check(t.Context(), now)
	m.check(t.Context(), now.Add(time.Minute))
	for range queueSize {
		<-m.queue
	}
	m.check(t.Context(), now.Add(2*time.Minute))
	m.check(t.Context(), now.Add(3*time.Minute))
	if len(m.queue) != 1 {
		t.Fatalf("want the problem reported once there is room, got %d messages", len(m.queue))
	}
}

func TestRecoveryIsSeenWhileQueueIsFull(t *testing.T) {
	w, _ := NewWebhook("http://127.0.0.1:1", Slack)
	src := fakeSource{ct("web", unhealthy)}
	m := New(src, w, time.Minute)
	now := time.Now()
	step := func(d time.Duration, reasons ...attention.Reason) {
		now = now.Add(d)
		src[0].Reasons = reasons
		m.check(t.Context(), now)
	}
	step(0, unhealthy)
	step(groupWait, unhealthy)
	if len(m.queue) != 1 {
		t.Fatalf("want the first failure reported, got %d messages", len(m.queue))
	}
	for len(m.queue) < queueSize {
		m.queue <- Message{}
	}
	step(checkEvery)
	step(2 * time.Minute) // recovered for longer than the cooldown
	step(checkEvery, unhealthy)
	for len(m.queue) > 0 {
		<-m.queue
	}
	step(groupWait, unhealthy)
	if len(m.queue) != 1 {
		t.Fatalf("want the second failure reported, got %d messages", len(m.queue))
	}
}
