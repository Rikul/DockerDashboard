package alerts

import (
	"fmt"
	"sort"
	"strings"
	"time"

	"github.com/Rikul/DockerDashboard/backend/internal/attention"
	"github.com/Rikul/DockerDashboard/backend/internal/events"
)

// Container is one container's current state, by the attention rules.
type Container struct {
	ID      string
	Name    string
	Reasons []attention.Reason
}

// family groups the reasons that are stages of one problem. A container
// going from crashed to restarting and back is one incident, not many.
type family int

const (
	crash family = iota
	health
	memory
)

// Stages of a crash, from least to most serious. The other families have
// one stage. An incident is reported again only when it reaches a later stage.
const (
	stageNone   = iota
	stageOnce   // died once and came back
	stageLoop   // keeps dying
	stageDown   // is not coming back by itself
	stageActive = stageOnce
)

func classify(k attention.Kind) (family, int) {
	switch k {
	case attention.RestartLoop:
		return crash, stageLoop
	case attention.Unhealthy:
		return health, stageActive
	case attention.Memory:
		return memory, stageActive
	default: // crashed, oom, dead
		return crash, stageDown
	}
}

type key struct {
	id     string
	family family
}

type incident struct {
	reasons []attention.Reason // from the latest snapshot; empty when it looks fine
	stage   int                // of those reasons

	// Crashes seen as events. A quick restart hides them from snapshots.
	crashes  int
	lastExit string
	oom      time.Time // when the kernel last killed a process in it

	last     time.Time // when it was last seen happening
	waiting  time.Time // since when the current stage has been unreported
	reported int       // the latest stage reported
}

func (in *incident) currentStage() int {
	s := in.stage
	if in.crashes == 1 {
		s = max(s, stageOnce)
	} else if in.crashes > 1 {
		s = max(s, stageLoop)
	}
	return s
}

// text describes the incident in one line.
func (in *incident) text() string {
	if len(in.reasons) == 0 {
		if in.crashes == 1 {
			return "Died (" + in.lastExit + "), then started again"
		}
		return fmt.Sprintf("Died %d times (last: %s)", in.crashes, in.lastExit)
	}
	var parts []string
	for _, r := range in.reasons {
		parts = append(parts, r.Text)
	}
	if in.crashes > 1 {
		parts = append(parts, fmt.Sprintf("died %d times (last: %s)", in.crashes, in.lastExit))
	}
	return strings.Join(parts, " · ")
}

// tracker turns what happens to containers into the few things worth a
// message. It has no clock or lock of its own.
type tracker struct {
	wait     time.Duration // how long a problem must last before it is reported
	cooldown time.Duration // how long it must be gone before it counts as new
	open     map[key]*incident
}

func newTracker(wait, cooldown time.Duration) *tracker {
	return &tracker{wait: wait, cooldown: cooldown, open: map[key]*incident{}}
}

// over reports whether a problem has been gone long enough to be forgotten.
func (t *tracker) over(in *incident, now time.Time) bool {
	return len(in.reasons) == 0 && now.Sub(in.last) >= t.cooldown
}

// crashEvent returns the crash incident an event belongs to, starting a new
// one if the last is over.
func (t *tracker) crashEvent(id string, now time.Time) *incident {
	k := key{id, crash}
	if in := t.open[k]; in != nil && t.over(in, now) {
		delete(t.open, k)
	}
	return t.incident(k)
}

func (t *tracker) incident(k key) *incident {
	in := t.open[k]
	if in == nil {
		in = &incident{}
		t.open[k] = in
	}
	return in
}

// event notes a container dying between snapshots.
func (t *tracker) event(now time.Time, e events.Event) {
	switch e.Kind {
	case events.OOM:
		in := t.crashEvent(e.ID, now)
		in.oom, in.last = e.Time, now
	case events.Died:
		in := t.crashEvent(e.ID, now)
		in.crashes++
		in.last = now
		switch {
		case !in.oom.IsZero() && e.Time.Sub(in.oom) <= oomWindow: // by the daemon's clock, as events can arrive late
			in.lastExit = "out of memory"
		case e.ExitCode != nil:
			in.lastExit = fmt.Sprintf("exit code %d", *e.ExitCode)
		default:
			in.lastExit = "exit code unknown"
		}
		in.oom = time.Time{}
		if in.waiting.IsZero() && in.currentStage() > in.reported {
			in.waiting = now
		}
	}
}

// oomWindow is how soon after an out-of-memory kill a death is put down to
// it. The kernel may also kill a child process the container lives without.
const oomWindow = 10 * time.Second

// line is what a message says about one container.
type line struct {
	Name string
	Text string
	// Urgent is false when the container is still doing its job.
	Urgent bool
}

// snapshot takes the current state of every container and returns what to
// report now, by container name. With canReport false it returns nothing and
// keeps what is due for a later snapshot.
func (t *tracker) snapshot(now time.Time, containers []Container, canReport bool) []line {
	names := make(map[string]string, len(containers))
	for _, in := range t.open {
		in.reasons, in.stage = nil, stageNone
	}
	for _, c := range containers {
		names[c.ID] = c.Name
		for _, r := range c.Reasons {
			f, stage := classify(r.Kind)
			in := t.incident(key{c.ID, f})
			in.reasons = append(in.reasons, r)
			in.stage = max(in.stage, stage)
			in.last = now
		}
	}

	due := map[string][]key{}
	for k, in := range t.open {
		if _, exists := names[k.id]; !exists || t.over(in, now) {
			delete(t.open, k)
			continue
		}
		if in.currentStage() <= in.reported {
			in.waiting = time.Time{}
			continue
		}
		if in.waiting.IsZero() {
			in.waiting = now
		}
		if now.Sub(in.waiting) >= t.wait {
			due[k.id] = append(due[k.id], k)
		}
	}

	if !canReport {
		return nil
	}

	out := make([]line, 0, len(due))
	for id, keys := range due {
		sort.Slice(keys, func(a, b int) bool { return keys[a].family < keys[b].family })
		l := line{Name: names[id]}
		var parts []string
		for _, k := range keys {
			in := t.open[k]
			parts = append(parts, in.text())
			l.Urgent = l.Urgent || k.family != memory
			in.reported, in.waiting = in.currentStage(), time.Time{}
		}
		l.Text = strings.Join(parts, " · ")
		out = append(out, l)
	}
	sort.Slice(out, func(a, b int) bool { return out[a].Name < out[b].Name })
	return out
}
