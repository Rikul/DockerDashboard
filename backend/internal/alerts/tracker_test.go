package alerts

import (
	"strings"
	"testing"
	"time"

	"github.com/Rikul/DockerDashboard/backend/internal/attention"
	"github.com/Rikul/DockerDashboard/backend/internal/events"
)

// sim drives a tracker with a fake clock, one snapshot every 10 seconds.
type sim struct {
	t    *testing.T
	tr   *tracker
	now  time.Time
	sent []string
}

func newSim(t *testing.T) *sim {
	return &sim{t: t, tr: newTracker(groupWait, 10*time.Minute), now: time.Unix(1_800_000_000, 0)}
}

// run takes snapshots of the same containers for d.
func (s *sim) run(d time.Duration, cs ...Container) {
	for end := s.now.Add(d); s.now.Before(end); s.now = s.now.Add(checkEvery) {
		if lines := s.tr.snapshot(s.now, cs, true); len(lines) > 0 {
			s.sent = append(s.sent, strings.Join(message("", lines).Lines, " | "))
		}
	}
}

func (s *sim) die(id string, code int) {
	s.tr.event(s.now, events.Event{ID: id, Time: s.now, Kind: events.Died, ExitCode: &code})
}

// want checks the messages sent since the last call.
func (s *sim) want(msgs ...string) {
	s.t.Helper()
	if strings.Join(s.sent, "\n") != strings.Join(msgs, "\n") {
		s.t.Errorf("sent:\n  %s\nwant:\n  %s", strings.Join(s.sent, "\n  "), strings.Join(msgs, "\n  "))
	}
	s.sent = nil
}

func ct(id string, reasons ...attention.Reason) Container {
	return Container{ID: id, Name: id, Reasons: reasons}
}

var (
	looping   = attention.Reason{Kind: attention.RestartLoop, Text: "Restart loop (4 restarts)"}
	exited    = attention.Reason{Kind: attention.Crashed, Text: "Exited with code 1"}
	unhealthy = attention.Reason{Kind: attention.Unhealthy, Text: "Health check failing"}
	nearLimit = attention.Reason{Kind: attention.Memory, Text: "Memory at 90% of limit"}
)

func TestRestartLoopSendsOneMessage(t *testing.T) {
	s := newSim(t)
	for i := range 50 { // sometimes caught restarting, sometimes running
		s.die("web", 1)
		if i%3 == 1 {
			s.run(checkEvery, ct("web"))
		} else {
			s.run(checkEvery, ct("web", looping))
		}
	}
	if len(s.sent) != 1 || !strings.HasPrefix(s.sent[0], "web: ") || !strings.Contains(s.sent[0], "ied 2 times (last: exit code 1)") {
		t.Fatalf("want one message about the loop, got %q", s.sent)
	}
	s.sent = nil

	// Quiet for less than the cooldown is the same incident; longer is a new one.
	s.run(9*time.Minute, ct("web"))
	s.run(time.Minute, ct("web", looping))
	s.want()
	s.run(11*time.Minute, ct("web"))
	s.run(time.Minute, ct("web", looping))
	s.want("web: Restart loop (4 restarts)")
}

func TestSlowLoopReportsEachStageOnce(t *testing.T) {
	s := newSim(t)
	for range 20 { // runs for two minutes, dies, is back at once
		s.die("web", 3)
		s.run(2*time.Minute, ct("web"))
	}
	s.want("web: Died (exit code 3), then started again", "web: Died 2 times (last: exit code 3)")
	// Docker gives up on it, which is news.
	s.run(time.Hour, ct("web", exited))
	s.want("web: Exited with code 1 · died 20 times (last: exit code 3)")
}

func TestCrashStaysDown(t *testing.T) {
	s := newSim(t)
	s.die("db", 1)
	s.run(24*time.Hour, ct("db", exited))
	s.want("db: Exited with code 1")
}

func TestOOMThenRestart(t *testing.T) {
	s := newSim(t)
	s.tr.event(s.now, events.Event{ID: "db", Time: s.now, Kind: events.OOM})
	s.die("db", 137)
	s.run(time.Hour, ct("db"))
	s.want("db: Died (out of memory), then started again")
}

func TestChildOOMAloneIsNotReported(t *testing.T) {
	s := newSim(t)
	s.tr.event(s.now, events.Event{ID: "db", Time: s.now, Kind: events.OOM})
	s.run(time.Hour, ct("db"))
	s.want()
	if len(s.tr.open) != 0 {
		t.Errorf("incident left open: %+v", s.tr.open)
	}
}

func TestOldOOMIsNotBlamedForALaterDeath(t *testing.T) {
	s := newSim(t)
	s.tr.event(s.now, events.Event{ID: "db", Time: s.now, Kind: events.OOM})
	s.run(time.Minute, ct("db"))
	s.die("db", 2)
	s.run(time.Minute, ct("db"))
	s.want("db: Died (exit code 2), then started again")
}

func TestOOMIsMatchedByEventTime(t *testing.T) {
	// Replayed after a reconnect: a minute apart, but arriving together.
	s := newSim(t)
	s.tr.event(s.now, events.Event{ID: "db", Time: s.now.Add(-time.Minute), Kind: events.OOM})
	s.die("db", 2)
	s.run(time.Minute, ct("db"))
	s.want("db: Died (exit code 2), then started again")
}

func TestDeathJustAfterCooldownIsNew(t *testing.T) {
	s := newSim(t)
	s.die("web", 1)
	s.run(10*time.Minute, ct("web"))
	s.want("web: Died (exit code 1), then started again")
	s.now = s.now.Add(time.Second) // the cooldown is over, but no snapshot has noticed
	s.die("web", 1)
	s.run(time.Minute, ct("web"))
	s.want("web: Died (exit code 1), then started again")
}

func TestBlipIsNotReported(t *testing.T) {
	s := newSim(t)
	s.run(checkEvery, ct("web", nearLimit))
	s.run(checkEvery, ct("web"))
	s.run(checkEvery, ct("web", nearLimit))
	s.run(checkEvery, ct("web"))
	s.want()
}

func TestStopAndRemoveIsNotReported(t *testing.T) {
	s := newSim(t)
	s.die("job", 1)
	s.run(checkEvery, ct("job", exited))
	s.run(time.Minute) // removed, e.g. by a redeploy
	s.want()
	if len(s.tr.open) != 0 {
		t.Errorf("incident left open: %+v", s.tr.open)
	}
}

func TestFailuresTogetherAreOneMessage(t *testing.T) {
	s := newSim(t)
	s.run(time.Hour, ct("web", unhealthy, nearLimit), ct("db", exited), ct("ok"))
	s.want("db: Exited with code 1 | web: Health check failing · Memory at 90% of limit")
}

func TestDifferentProblemIsNews(t *testing.T) {
	s := newSim(t)
	s.run(time.Hour, ct("web", nearLimit))
	s.want("web: Memory at 90% of limit")
	s.run(time.Hour, ct("web", nearLimit, unhealthy))
	s.want("web: Health check failing")
}

func TestUrgency(t *testing.T) {
	if message("", []line{{Name: "a"}}).Urgent || !message("", []line{{Name: "a"}, {Name: "b", Urgent: true}}).Urgent {
		t.Error("a message is urgent when any line is")
	}
	tr := newTracker(0, time.Minute)
	if l := tr.snapshot(time.Now(), []Container{ct("web", nearLimit)}, true); len(l) != 1 || l[0].Urgent {
		t.Errorf("memory near the limit should not be urgent: %+v", l)
	}
}
