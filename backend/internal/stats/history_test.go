package stats

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

var histNow = time.Date(2026, 3, 10, 12, 0, 0, 0, time.UTC)

func obs(id, name string, cpu float64, mem uint64) []observation {
	return []observation{{id, name, Sample{CPUPct: cpu, MemBytes: mem, MemLimit: 1000}}}
}

func mustOpen(t *testing.T, dir string, now time.Time) *History {
	t.Helper()
	h, err := openHistory(dir, now)
	if err != nil {
		t.Fatal(err)
	}
	return h
}

func query(h *History, period, step time.Duration, now time.Time) []HistorySeries {
	return h.Query(now.Add(-period), now, step, false, 10)
}

func TestHistorySurvivesRestartMidBucket(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "history") // created when missing
	h := mustOpen(t, dir, histNow)
	h.record(histNow, obs("a", "web", 10, 100))
	h.record(histNow.Add(5*time.Second), obs("a", "web", 20, 200))
	h.flush(histNow.Add(6 * time.Second))

	later := histNow.Add(time.Minute) // same bucket
	h = mustOpen(t, dir, later)
	h.record(later, obs("a", "web", 60, 600))
	got := query(h, time.Hour, Bucket, later)
	if len(got) != 1 || len(got[0].Samples) != 1 {
		t.Fatalf("want one point, got %+v", got)
	}
	// Averages weigh each sample equally across the restart.
	want := HistoryPoint{Time: histNow, CPUPct: 30, CPUMax: 60, MemBytes: 300, MemMax: 600, MemLimit: 1000}
	if got[0].Samples[0] != want {
		t.Fatalf("got %+v, want %+v", got[0].Samples[0], want)
	}
	h.flush(later)
	if got = query(mustOpen(t, dir, later), time.Hour, Bucket, later); got[0].Samples[0] != want {
		t.Fatalf("after a second restart: got %+v, want %+v", got[0].Samples[0], want)
	}
}

func TestHistorySavesEachBucketWithoutFlush(t *testing.T) {
	dir := t.TempDir()
	h := mustOpen(t, dir, histNow)
	h.record(histNow, obs("a", "web", 10, 100))
	h.record(histNow.Add(Bucket), nil) // nothing running any more
	if got := query(mustOpen(t, dir, histNow.Add(Bucket)), time.Hour, Bucket, histNow.Add(Bucket)); len(got) != 1 {
		t.Fatalf("finished bucket was not on disk: %+v", got)
	}
}

func TestHistoryFollowsNames(t *testing.T) {
	h := memHistory()
	h.record(histNow, obs("old", "web", 10, 100))
	h.record(histNow.Add(Bucket), obs("new", "web", 20, 100)) // recreated
	h.record(histNow.Add(2*Bucket), obs("job", "temp", 5, 100))
	h.record(histNow.Add(3*Bucket), obs("job", "backup", 5, 100)) // renamed, "web" is gone
	now := histNow.Add(3 * Bucket)
	got := query(h, time.Hour, Bucket, now)
	if len(got) != 2 || got[0].Name != "web" || got[0].ID != "new" || len(got[0].Samples) != 2 {
		t.Fatalf("recreated container should be one series: %+v", got)
	}
	if got[1].Name != "backup" || len(got[1].Samples) != 2 {
		t.Fatalf("renamed container should keep its history: %+v", got[1])
	}
}

func TestHistoryQueryStepRangeAndOrder(t *testing.T) {
	h := memHistory()
	for i := range 12 {
		at := histNow.Add(time.Duration(i) * Bucket)
		h.record(at, append(obs("a", "cpu", float64(i), 10), obs("b", "mem", 1, 900)...))
	}
	now := histNow.Add(11 * Bucket)
	got := query(h, 55*time.Minute, 30*time.Minute, now)
	if len(got) != 2 || len(got[0].Samples) != 2 {
		t.Fatalf("want two 30-minute points, got %+v", got)
	}
	if s := got[0].Samples[1]; s.CPUPct != 8.5 || s.CPUMax != 11 || !s.Time.Equal(histNow.Add(30*time.Minute)) {
		t.Fatalf("bad downsampled point %+v", s)
	}
	if got := query(h, 10*time.Minute, Bucket, now); len(got[0].Samples) != 3 {
		t.Fatalf("want only the last 10 minutes, got %+v", got[0].Samples)
	}
	byMem := h.Query(histNow, now, Bucket, true, 1)
	if len(byMem) != 1 || byMem[0].Name != "mem" {
		t.Fatalf("want the top container by memory, got %+v", byMem)
	}
}

func TestHistoryDropsOldData(t *testing.T) {
	dir := t.TempDir()
	h := mustOpen(t, dir, histNow)
	keep := filepath.Join(dir, "notes.txt")
	if err := os.WriteFile(keep, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	h.record(histNow, obs("a", "old", 1, 1))
	h.record(histNow.Add(Bucket), nil)
	first := filepath.Join(dir, "2026-03-10.jsonl")
	if _, err := os.Stat(first); err != nil {
		t.Fatal(err)
	}
	// Still needed while part of that day is inside the week.
	h.record(histNow.Add(Retention), obs("b", "new", 1, 1))
	h.record(histNow.Add(Retention+Bucket), nil)
	if _, err := os.Stat(first); err != nil {
		t.Fatal("removed a day file that is still in range")
	}
	h.record(histNow.Add(Retention+24*time.Hour), nil) // even with nothing running
	if _, err := os.Stat(first); err == nil {
		t.Fatal("old day file was kept")
	}
	if _, err := os.Stat(keep); err != nil {
		t.Fatal("removed a file that isn't ours")
	}
	if h.tracks["a"] != nil {
		t.Fatal("old container is still in memory")
	}
}

func TestHistorySkipsDamagedLines(t *testing.T) {
	dir := t.TempDir()
	h := mustOpen(t, dir, histNow)
	h.record(histNow, obs("a", "web", 10, 100))
	h.flush(histNow)
	path := filepath.Join(dir, "2026-03-10.jsonl")
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	// A second row cut short, as after a full disk.
	if err := os.WriteFile(path, append(b, b[:20]...), 0o600); err != nil {
		t.Fatal(err)
	}
	next := histNow.Add(Bucket)
	h = mustOpen(t, dir, next)
	h.record(next, obs("a", "web", 20, 100))
	h.flush(next)
	got := query(mustOpen(t, dir, next), time.Hour, Bucket, next)
	if len(got) != 1 || len(got[0].Samples) != 2 {
		t.Fatalf("rows around the damaged one should load: %+v", got)
	}
}

func TestOpenHistoryUnusableDir(t *testing.T) {
	file := filepath.Join(t.TempDir(), "file")
	if err := os.WriteFile(file, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := OpenHistory(file); err == nil {
		t.Fatal("want an error when the directory can't be created")
	}
}

func TestCollectorSavesHistoryWhenStopped(t *testing.T) {
	dir := t.TempDir()
	h, err := OpenHistory(dir)
	if err != nil {
		t.Fatal(err)
	}
	c := New(&fakeSource{}, time.Second, time.Minute, h)
	for range 3 {
		c.tick(context.Background())
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	c.Run(ctx)

	if h, err = OpenHistory(dir); err != nil {
		t.Fatal(err)
	}
	c = New(&fakeSource{}, time.Second, time.Minute, h)
	step, got := c.LongHistory(24*time.Hour, false, 5)
	if step != Bucket || len(got) != 2 || got[0].Name != "busy" || got[0].Samples[0].MemBytes != 60 {
		t.Fatalf("after a restart: step %v, %+v", step, got)
	}
	if step, _ := c.LongHistory(Retention, false, 5); step != 30*time.Minute {
		t.Fatalf("seven days in steps of %v", step)
	}
}

func TestHistoryNamesTheNewestContainerWithinABucket(t *testing.T) {
	for range 20 { // map order must not matter
		dir := t.TempDir()
		h := mustOpen(t, dir, histNow)
		h.record(histNow, obs("old", "web", 1, 1))
		h.record(histNow.Add(time.Minute), obs("new", "web", 1, 1))
		if got := query(h, time.Hour, Bucket, histNow.Add(time.Minute)); got[0].ID != "new" {
			t.Fatalf("got %q", got[0].ID)
		}
		h.flush(histNow.Add(time.Minute))
		if got := query(mustOpen(t, dir, histNow), time.Hour, Bucket, histNow.Add(time.Minute)); got[0].ID != "new" {
			t.Fatalf("after a restart: got %q", got[0].ID)
		}
	}
}

func TestHistoryRetriesFailedSave(t *testing.T) {
	dir := t.TempDir()
	h := mustOpen(t, dir, histNow)
	// A directory in the file's place makes the write fail, even as root.
	path := filepath.Join(dir, "2026-03-10.jsonl")
	if err := os.Mkdir(path, 0o700); err != nil {
		t.Fatal(err)
	}
	h.record(histNow, obs("a", "web", 1, 1))
	h.record(histNow.Add(Bucket), obs("a", "web", 2, 2)) // the first bucket fails
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	now := histNow.Add(2 * Bucket)
	h.record(now, nil)
	h.record(now.Add(Bucket), nil)
	got := query(mustOpen(t, dir, now), time.Hour, Bucket, now)
	if len(got) != 1 || len(got[0].Samples) != 2 || got[0].Samples[0].CPUPct != 1 {
		t.Fatalf("want both buckets on disk once, got %+v", got)
	}
	if b, _ := os.ReadFile(path); strings.Count(string(b), "\n") != 2 {
		t.Fatalf("rows were duplicated:\n%s", b)
	}
}

func TestHistoryIgnoresRepeatedRows(t *testing.T) {
	dir := t.TempDir()
	h := mustOpen(t, dir, histNow)
	h.record(histNow, obs("a", "web", 10, 100))
	h.flush(histNow)
	path := filepath.Join(dir, "2026-03-10.jsonl")
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if err := appendLines(path, b); err != nil { // as if retried after a failed close
		t.Fatal(err)
	}
	h = mustOpen(t, dir, histNow)
	h.record(histNow, obs("a", "web", 40, 100))
	if got := query(h, time.Hour, Bucket, histNow); got[0].Samples[0].CPUPct != 25 {
		t.Fatalf("the repeated row was counted twice: %+v", got[0].Samples)
	}
}
