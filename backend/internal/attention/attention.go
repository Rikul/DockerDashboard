// Package attention decides which containers need a person to look at them.
// It is the only place these rules live, so everything that reports a
// problem uses the same ones.
package attention

import (
	"fmt"
	"math"
)

// Kind names a rule.
type Kind string

const (
	RestartLoop Kind = "restart_loop"
	Dead        Kind = "dead"
	Unhealthy   Kind = "unhealthy"
	OOM         Kind = "oom"
	Crashed     Kind = "crashed"
	Memory      Kind = "memory" // near the memory limit
)

// Reason is one thing wrong with a container.
type Reason struct {
	Kind Kind   `json:"kind"`
	Text string `json:"text"`
}

// Container is what the rules look at.
type Container struct {
	State        string // as listed by the daemon: running, restarting, exited…
	Health       string // healthy, unhealthy, starting or ""
	OOMKilled    bool
	ExitCode     *int // nil when unknown or not exited
	RestartCount int
	MemBytes     *uint64 // nil when there is no sample
	MemLimit     uint64
	MemLimitSet  bool // false: MemLimit is the host's memory
}

// memoryFraction of the limit is where memory use needs attention.
const memoryFraction = 0.85

// CleanExit reports whether an exit code is a normal shutdown: success, or
// the codes `docker stop` leaves behind (SIGINT, SIGTERM).
func CleanExit(code int) bool { return code == 0 || code == 130 || code == 143 }

// ExitText describes an exit that wasn't clean.
func ExitText(code int) string {
	if code == 137 {
		return "Exited with code 137 (killed)"
	}
	return fmt.Sprintf("Exited with code %d", code)
}

// Check returns why c needs attention, or nil if it doesn't.
func Check(c Container) []Reason {
	var out []Reason
	add := func(k Kind, text string) { out = append(out, Reason{Kind: k, Text: text}) }
	if c.State == "restarting" {
		add(RestartLoop, fmt.Sprintf("Restart loop (%d restarts)", c.RestartCount))
	}
	if c.State == "dead" {
		add(Dead, "Dead: the daemon could not stop or remove it")
	}
	if c.Health == "unhealthy" {
		add(Unhealthy, "Health check failing")
	}
	if c.OOMKilled {
		add(OOM, "Killed: out of memory")
	} else if c.State == "exited" && c.ExitCode != nil && !CleanExit(*c.ExitCode) {
		add(Crashed, ExitText(*c.ExitCode))
	}
	if c.State == "running" && c.MemLimitSet && c.MemLimit > 0 && c.MemBytes != nil {
		if f := float64(*c.MemBytes) / float64(c.MemLimit); f >= memoryFraction {
			add(Memory, fmt.Sprintf("Memory at %.0f%% of limit", math.Round(f*100)))
		}
	}
	return out
}
