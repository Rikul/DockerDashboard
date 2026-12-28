package events

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Rikul/DockerDashboard/backend/internal/docker"
)

func ev(id, action string, at int64, attrs ...string) docker.Event {
	e := docker.Event{Action: action, TimeNano: at}
	e.Actor.ID = id
	e.Actor.Attributes = map[string]string{}
	for i := 0; i+1 < len(attrs); i += 2 {
		e.Actor.Attributes[attrs[i]] = attrs[i+1]
	}
	return e
}

// summary lists a timeline oldest first, e.g. "started died(1)".
func summary(events []Event) string {
	var out []string
	for i := len(events) - 1; i >= 0; i-- {
		s := string(events[i].Kind)
		if c := events[i].ExitCode; c != nil {
			s += fmt.Sprintf("(%d)", *c)
		}
		out = append(out, s)
	}
	return strings.Join(out, " ")
}

func TestTimeline(t *testing.T) {
	die := func(code string) docker.Event { return ev("c", "die", 0, "exitCode", code) }
	kill := func(sig string) docker.Event { return ev("c", "kill", 0, "signal", sig) }
	start, oom := ev("c", "start", 0), ev("c", "oom", 0)
	tests := []struct {
		name string
		in   []docker.Event
		want string
	}{
		{"crash and restart", []docker.Event{start, die("1"), start}, "started died(1) started"},
		{"finished", []docker.Event{start, die("0")}, "started exited(0)"},
		{"out of memory", []docker.Event{start, oom, die("137")}, "started oom died(137)"},
		{"docker stop", []docker.Event{start, kill("15"), die("143")}, "started stopped(143)"},
		{"docker stop that had to kill", []docker.Event{start, kill("15"), kill("9"), ev("c", "stop", 0), die("137")}, "started stopped(137)"},
		{"killed from outside docker", []docker.Event{start, die("137")}, "started died(137)"},
		{"crash after a reload signal", []docker.Event{start, kill("1"), die("1")}, "started died(1)"},
		{"crash after a restart someone asked for", []docker.Event{start, kill("15"), die("0"), start, die("2")}, "started stopped(0) started died(2)"},
		{"health", []docker.Event{start, ev("c", "health_status: unhealthy", 0), ev("c", "health_status: healthy", 0)}, "started unhealthy healthy"},
		{"no exit code", []docker.Event{ev("c", "die", 0)}, "died"},
		{"removed", []docker.Event{start, die("1"), ev("c", "destroy", 0)}, ""},
		{"unknown action", []docker.Event{ev("c", "resize", 0)}, ""},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			r := New(nil)
			for i, e := range tt.in {
				e.TimeNano = int64(i + 1)
				r.record(e)
			}
			if got := summary(r.Timeline("c")); got != tt.want {
				t.Errorf("got %q, want %q", got, tt.want)
			}
		})
	}
}

func TestSurvivedStopSignalIsForgotten(t *testing.T) {
	for _, tt := range []struct {
		after time.Duration
		want  string
	}{{time.Minute, "started stopped(1)"}, {time.Hour, "started died(1)"}} {
		r := New(nil)
		r.record(ev("c", "start", 1))
		r.record(ev("c", "kill", 2, "signal", "15"))
		r.record(ev("c", "die", 2+int64(tt.after), "exitCode", "1"))
		if got := summary(r.Timeline("c")); got != tt.want {
			t.Errorf("died %v after the signal: got %q, want %q", tt.after, got, tt.want)
		}
	}
}

func TestTimelineIsBounded(t *testing.T) {
	r := New(nil)
	for i := range keepEvents + 50 {
		r.record(ev("loop", "start", int64(i+1)))
	}
	got := r.Timeline("loop")
	if len(got) != keepEvents || got[0].Time.UnixNano() != keepEvents+50 {
		t.Fatalf("want the newest %d events, got %d ending at %v", keepEvents, len(got), got[0].Time.UnixNano())
	}
	for i := range keepContainers {
		r.record(ev(fmt.Sprint("c", i), "start", int64(1000+i)))
	}
	if len(r.byID) != keepContainers || r.byID["loop"] != nil {
		t.Fatalf("want %d containers without the oldest, got %d", keepContainers, len(r.byID))
	}
}

func TestRunReconnectsWithoutRepeating(t *testing.T) {
	var (
		mu     sync.Mutex
		sinces []string
	)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !strings.Contains(r.URL.Query().Get("filters"), `"health_status"`) {
			t.Errorf("events not filtered: %s", r.URL)
		}
		mu.Lock()
		sinces = append(sinces, r.URL.Query().Get("since"))
		n := len(sinces)
		mu.Unlock()
		enc := json.NewEncoder(w)
		enc.Encode(ev("c", "start", 5_000_000_007)) // sent again, as "since" is inclusive
		if n == 1 {
			return // the daemon goes away
		}
		enc.Encode(ev("c", "die", 6_000_000_000, "exitCode", "1"))
		w.(http.Flusher).Flush()
		<-r.Context().Done()
	}))
	defer srv.Close()
	dc, err := docker.New("tcp://" + strings.TrimPrefix(srv.URL, "http://"))
	if err != nil {
		t.Fatal(err)
	}
	r := New(dc)
	got := make(chan Event, 10)
	r.OnEvent(func(e Event) { got <- e })
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan struct{})
	go func() { r.Run(ctx); close(done) }()
	for _, want := range []Kind{Started, Died} {
		select {
		case e := <-got:
			if e.Kind != want || e.ID != "c" {
				t.Errorf("got %+v, want %s", e, want)
			}
		case <-time.After(10 * time.Second):
			t.Fatalf("no %s event", want)
		}
	}
	if !r.Listening() {
		t.Error("want listening while the stream is open")
	}
	cancel()
	<-done
	if r.Listening() {
		t.Error("still listening after Run returned")
	}
	if s := summary(r.Timeline("c")); s != "started died(1)" {
		t.Errorf("got %q", s)
	}
	if sinces[1] != "5.000000007" {
		t.Errorf("reconnected with since=%s", sinces[1])
	}
}
