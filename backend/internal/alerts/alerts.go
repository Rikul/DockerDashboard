// Package alerts sends a webhook message when a container starts to need
// attention, and stays quiet while the same problem goes on.
package alerts

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"sync"
	"time"

	"github.com/Rikul/DockerDashboard/backend/internal/events"
)

const (
	checkEvery = 10 * time.Second
	// groupWait lets a blip pass and a restart loop show itself, and
	// collects containers that fail together into one message.
	groupWait = 10 * time.Second
	queueSize = 32
)

// retrySchedule is how long to wait before each further attempt. The last
// wait repeats until the message gets through.
var retrySchedule = []time.Duration{5 * time.Second, 30 * time.Second, 2 * time.Minute, 10 * time.Minute}

// Source tells the monitor about containers.
type Source interface {
	// Attention lists every container with what is wrong with it.
	Attention(ctx context.Context) ([]Container, error)
	// HostName is the Docker host's name, or "" if it can't be read.
	HostName(ctx context.Context) string
}

// Monitor watches containers and sends alerts. Start it with Run.
type Monitor struct {
	src     Source
	hook    *Webhook
	started time.Time
	queue   chan Message
	retry   []time.Duration // see retrySchedule

	mu      sync.Mutex
	tracker *tracker
}

// New makes a monitor. A problem has to be gone for cooldown before it is
// reported again.
func New(src Source, hook *Webhook, cooldown time.Duration) *Monitor {
	return &Monitor{src: src, hook: hook, started: time.Now(), queue: make(chan Message, queueSize), retry: retrySchedule, tracker: newTracker(groupWait, cooldown)}
}

// Event takes a container event (see events.Recorder.OnEvent).
func (m *Monitor) Event(e events.Event) {
	if e.Time.Before(m.started) {
		return // from the daemon's memory, not news
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	m.tracker.event(time.Now(), e)
}

// Run checks containers and sends alerts until ctx is cancelled.
func (m *Monitor) Run(ctx context.Context) {
	go m.deliver(ctx)
	t := time.NewTicker(checkEvery)
	defer t.Stop()
	for {
		m.check(ctx, time.Now())
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
	}
}

func (m *Monitor) check(ctx context.Context, now time.Time) {
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	list, err := m.src.Attention(ctx)
	if err != nil {
		if !errors.Is(err, context.Canceled) {
			slog.Warn("alerts: list containers", "err", err)
		}
		return
	}
	// The queue only fills up when the webhook has been failing for long.
	// New problems then go out together once there is room.
	room := len(m.queue) < cap(m.queue)
	m.mu.Lock()
	lines := m.tracker.snapshot(now, list, room)
	m.mu.Unlock()
	if len(lines) == 0 {
		return
	}
	m.queue <- message(m.src.HostName(ctx), lines) // has room: only check adds to it
}

func message(host string, lines []line) Message {
	msg := Message{Title: fmt.Sprintf("%d containers need attention", len(lines))}
	if len(lines) == 1 {
		msg.Title = lines[0].Name + " needs attention"
	}
	if host != "" {
		msg.Title += " on " + host
	}
	for _, l := range lines {
		msg.Lines = append(msg.Lines, l.Name+": "+l.Text)
		msg.Urgent = msg.Urgent || l.Urgent
	}
	return msg
}

// deliver sends queued messages in order, retrying each until it is accepted
// or refused for good.
func (m *Monitor) deliver(ctx context.Context) {
	for {
		select {
		case <-ctx.Done():
			return
		case msg := <-m.queue:
			for try := 0; ; try++ {
				err := m.hook.Send(ctx, msg)
				if err == nil {
					slog.Info("alert sent", "title", msg.Title)
					break
				}
				if ctx.Err() != nil {
					return
				}
				var se *sendError
				if !errors.As(err, &se) || !se.retry {
					slog.Error("alert not delivered", "title", msg.Title, "err", err)
					break
				}
				wait := max(m.retry[min(try, len(m.retry)-1)], se.after)
				slog.Warn("alert not delivered; will retry", "err", err, "in", wait)
				select {
				case <-ctx.Done():
					return
				case <-time.After(wait):
				}
			}
		}
	}
}
