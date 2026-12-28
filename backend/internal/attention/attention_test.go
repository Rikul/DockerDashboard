package attention

import (
	"reflect"
	"testing"
)

func ptr[T any](v T) *T { return &v }

func TestCheck(t *testing.T) {
	tests := []struct {
		name string
		c    Container
		want []Reason
	}{
		{"running", Container{State: "running"}, nil},
		{"running and healthy", Container{State: "running", Health: "healthy"}, nil},
		{"health check starting", Container{State: "running", Health: "starting"}, nil},
		{"created", Container{State: "created"}, nil},
		{"paused", Container{State: "paused"}, nil},
		{"restarts alone are fine", Container{State: "running", RestartCount: 9}, nil},

		{"restarting", Container{State: "restarting", RestartCount: 4}, []Reason{{RestartLoop, "Restart loop (4 restarts)"}}},
		{"dead", Container{State: "dead"}, []Reason{{Dead, "Dead: the daemon could not stop or remove it"}}},
		{"dead ignores the exit code", Container{State: "dead", ExitCode: ptr(1)}, []Reason{{Dead, "Dead: the daemon could not stop or remove it"}}},
		{"unhealthy", Container{State: "running", Health: "unhealthy"}, []Reason{{Unhealthy, "Health check failing"}}},

		{"exited 0", Container{State: "exited", ExitCode: ptr(0)}, nil},
		{"SIGINT", Container{State: "exited", ExitCode: ptr(130)}, nil},
		{"SIGTERM", Container{State: "exited", ExitCode: ptr(143)}, nil},
		{"exit code unknown", Container{State: "exited"}, nil},
		{"crashed", Container{State: "exited", ExitCode: ptr(1)}, []Reason{{Crashed, "Exited with code 1"}}},
		{"SIGKILL", Container{State: "exited", ExitCode: ptr(137)}, []Reason{{Crashed, "Exited with code 137 (killed)"}}},
		{"OOM replaces the exit code", Container{State: "exited", ExitCode: ptr(137), OOMKilled: true}, []Reason{{OOM, "Killed: out of memory"}}},
		{"OOM with a clean exit", Container{State: "exited", ExitCode: ptr(0), OOMKilled: true}, []Reason{{OOM, "Killed: out of memory"}}},

		{"below 85% of the limit", Container{State: "running", MemBytes: ptr(uint64(849)), MemLimit: 1000, MemLimitSet: true}, nil},
		{"at 85% of the limit", Container{State: "running", MemBytes: ptr(uint64(850)), MemLimit: 1000, MemLimitSet: true}, []Reason{{Memory, "Memory at 85% of limit"}}},
		{"rounds half up", Container{State: "running", MemBytes: ptr(uint64(905)), MemLimit: 1000, MemLimitSet: true}, []Reason{{Memory, "Memory at 91% of limit"}}},
		{"no limit of its own", Container{State: "running", MemBytes: ptr(uint64(990)), MemLimit: 1000}, nil},
		{"zero limit", Container{State: "running", MemBytes: ptr(uint64(990)), MemLimitSet: true}, nil},
		{"no sample yet", Container{State: "running", MemLimit: 1000, MemLimitSet: true}, nil},
		{"memory only counts while running", Container{State: "paused", MemBytes: ptr(uint64(990)), MemLimit: 1000, MemLimitSet: true}, nil},

		{
			"several at once, in order",
			Container{State: "restarting", RestartCount: 2, OOMKilled: true},
			[]Reason{{RestartLoop, "Restart loop (2 restarts)"}, {OOM, "Killed: out of memory"}},
		},
		{
			"unhealthy and near the limit",
			Container{State: "running", Health: "unhealthy", MemBytes: ptr(uint64(900)), MemLimit: 1000, MemLimitSet: true},
			[]Reason{{Unhealthy, "Health check failing"}, {Memory, "Memory at 90% of limit"}},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := Check(tt.c); !reflect.DeepEqual(got, tt.want) {
				t.Errorf("got %+v, want %+v", got, tt.want)
			}
		})
	}
}
