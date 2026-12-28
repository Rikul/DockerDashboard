// Package events listens to the Docker daemon's container events and keeps
// a short timeline per container in memory.
package events

import (
	"context"
	"log/slog"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/Rikul/DockerDashboard/backend/internal/attention"
	"github.com/Rikul/DockerDashboard/backend/internal/docker"
)

// Kind is what happened to a container.
type Kind string

const (
	Started   Kind = "started"
	Stopped   Kind = "stopped" // someone asked for it, e.g. `docker stop`
	Exited    Kind = "exited"  // ended by itself with a clean exit code
	Died      Kind = "died"    // ended by itself with any other exit code
	OOM       Kind = "oom"     // the kernel killed a process for memory
	Unhealthy Kind = "unhealthy"
	Healthy   Kind = "healthy"
)

// Event is one entry of a container's timeline.
type Event struct {
	ID       string    `json:"-"` // of the container
	Time     time.Time `json:"time"`
	Kind     Kind      `json:"kind"`
	ExitCode *int      `json:"exit_code,omitempty"` // for stopped, exited and died
}

const (
	keepEvents     = 200  // per container
	keepContainers = 1000 // the one quiet for longest is dropped first
	backlog        = 24 * time.Hour
	// stopWindow is how long after a stop signal a death is put down to it. A
	// container may handle the signal and carry on. When `docker stop` runs out
	// of patience it sends another signal, which starts the window again.
	stopWindow = 5 * time.Minute
	minBackoff = time.Second
	maxBackoff = 30 * time.Second
)

// actions are the daemon events needed to build a timeline. Asking for only
// these leaves out the exec events that every health check produces.
var actions = []string{"start", "kill", "die", "oom", "health_status", "destroy"}

type timeline struct {
	events []Event // oldest first
	// stopping is when a stop or kill was last requested, until the next start.
	stopping int64
	last     int64 // time of the latest event
}

// Recorder follows the daemon's events. Start it with Run.
type Recorder struct {
	src       *docker.Client
	listeners []func(Event)

	mu        sync.RWMutex
	byID      map[string]*timeline
	last      int64 // daemon time (ns) of the latest event read
	listening bool
}

// New makes a recorder reading from src.
func New(src *docker.Client) *Recorder {
	return &Recorder{src: src, byID: map[string]*timeline{}}
}

// OnEvent registers a function called with each event as it is recorded,
// including those from before the start that the daemon still remembers. It
// must not block. Call it before Run.
func (r *Recorder) OnEvent(f func(Event)) { r.listeners = append(r.listeners, f) }

// Run records events until ctx is cancelled, reconnecting when the stream
// ends. Events missed in between are caught up from the daemon's memory.
func (r *Recorder) Run(ctx context.Context) {
	since := time.Now().Add(-backlog)
	wait := minBackoff
	for {
		connected, err := r.follow(ctx, since)
		if ctx.Err() != nil {
			return
		}
		if connected {
			wait = minBackoff
		}
		slog.Warn("docker events: not connected; will reconnect", "err", err, "in", wait)
		select {
		case <-ctx.Done():
			return
		case <-time.After(wait):
		}
		wait = min(wait*2, maxBackoff)
	}
}

// follow reads one stream until it ends. connected is false if the stream
// could not be opened.
func (r *Recorder) follow(ctx context.Context, since time.Time) (connected bool, _ error) {
	r.mu.RLock()
	last := r.last
	r.mu.RUnlock()
	if last > 0 {
		since = time.Unix(0, last)
	}
	s, err := r.src.ContainerEvents(ctx, since, actions)
	if err != nil {
		return false, err
	}
	defer s.Close()
	r.setListening(true)
	defer r.setListening(false)
	for {
		e, err := s.Next()
		if err != nil {
			return true, err
		}
		if last > 0 && e.TimeNano <= last {
			continue // "since" is inclusive, so this one was already read
		}
		if ev, ok := r.record(e); ok {
			for _, f := range r.listeners {
				f(ev)
			}
		}
	}
}

func (r *Recorder) setListening(v bool) {
	r.mu.Lock()
	r.listening = v
	r.mu.Unlock()
}

// record adds a daemon event to its container's timeline. ok is false for
// events that only change what later ones mean.
func (r *Recorder) record(e docker.Event) (_ Event, ok bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.last = max(r.last, e.TimeNano)
	id := e.Actor.ID
	if id == "" {
		return Event{}, false
	}
	if e.Action == "destroy" {
		delete(r.byID, id)
		return Event{}, false
	}
	t := r.byID[id]
	if t == nil {
		r.makeRoom()
		t = &timeline{}
		r.byID[id] = t
	}
	t.last = e.TimeNano

	ev := Event{ID: id, Time: time.Unix(0, e.TimeNano).UTC()}
	switch e.Action {
	case "start":
		ev.Kind = Started
		t.stopping = 0
	case "kill":
		// Sent for `docker stop` and `docker kill`, before the container dies.
		if endsProcess(e.Actor.Attributes["signal"]) {
			t.stopping = e.TimeNano
		}
		return Event{}, false
	case "die":
		code, err := strconv.Atoi(e.Actor.Attributes["exitCode"])
		if err == nil {
			ev.ExitCode = &code
		}
		switch {
		case t.stopping > 0 && e.TimeNano-t.stopping <= int64(stopWindow):
			ev.Kind = Stopped
		case err == nil && attention.CleanExit(code):
			ev.Kind = Exited
		default:
			ev.Kind = Died
		}
	case "oom":
		ev.Kind = OOM
	default:
		switch strings.TrimSpace(strings.TrimPrefix(e.Action, "health_status:")) {
		case "unhealthy":
			ev.Kind = Unhealthy
		case "healthy":
			ev.Kind = Healthy
		default:
			return Event{}, false
		}
	}
	t.events = append(t.events, ev)
	if n := len(t.events) - keepEvents; n > 0 {
		t.events = append([]Event(nil), t.events[n:]...)
	}
	return ev, true
}

// makeRoom drops the container that has been quiet for longest when the
// recorder is full. Removed containers are normally dropped by their destroy
// event, but that can be missed while disconnected.
func (r *Recorder) makeRoom() {
	if len(r.byID) < keepContainers {
		return
	}
	var oldest string
	for id, t := range r.byID {
		if oldest == "" || t.last < r.byID[oldest].last {
			oldest = id
		}
	}
	delete(r.byID, oldest)
}

// endsProcess reports whether a signal is sent to end a container rather
// than to tell it something: HUP, USR1 and USR2 usually mean "reload".
func endsProcess(signal string) bool {
	switch signal {
	case "1", "10", "12":
		return false
	}
	return true
}

// Timeline returns a container's events, newest first. The id must be the
// full one.
func (r *Recorder) Timeline(id string) []Event {
	r.mu.RLock()
	defer r.mu.RUnlock()
	out := []Event{}
	if t := r.byID[id]; t != nil {
		for i := len(t.events) - 1; i >= 0; i-- {
			out = append(out, t.events[i])
		}
	}
	return out
}

// Listening reports whether the event stream is open.
func (r *Recorder) Listening() bool {
	r.mu.RLock()
	defer r.mu.RUnlock()
	return r.listening
}
