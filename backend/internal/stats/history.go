package stats

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"os"
	"path/filepath"
	"sort"
	"sync"
	"time"
)

const (
	// Bucket is the resolution of the long-term history.
	Bucket = 5 * time.Minute
	// Retention is how far back the long-term history goes.
	Retention = 7 * 24 * time.Hour
	// Kept a little longer, so the oldest point of a full-range query, which
	// may combine several buckets, is still complete.
	retentionSlack = time.Hour

	dayLayout = "2006-01-02"
	fileExt   = ".jsonl"
)

// point is one container's usage over one bucket, or several merged ones.
type point struct {
	start    int64 // unix seconds, a multiple of Bucket
	n        int   // samples averaged
	cpuAvg   float64
	cpuMax   float64
	memAvg   float64
	memMax   uint64
	memLimit uint64
}

// merge adds o, which covers other samples of the same period.
func (p *point) merge(o point) {
	total := p.n + o.n
	if total == 0 {
		return
	}
	w := float64(o.n) / float64(total)
	p.cpuAvg += (o.cpuAvg - p.cpuAvg) * w
	p.memAvg += (o.memAvg - p.memAvg) * w
	p.cpuMax = max(p.cpuMax, o.cpuMax)
	p.memMax = max(p.memMax, o.memMax)
	if o.memLimit != 0 {
		p.memLimit = o.memLimit
	}
	p.n = total
}

// row is a point as stored on disk, one JSON object per line. Keys are short
// because there is one row per container every five minutes.
type row struct {
	Start    int64   `json:"t"`
	ID       string  `json:"id"`
	Name     string  `json:"name"`
	N        int     `json:"n"`
	CPUAvg   float64 `json:"cpu"`
	CPUMax   float64 `json:"cpu_max"`
	MemAvg   uint64  `json:"mem"`
	MemMax   uint64  `json:"mem_max"`
	MemLimit uint64  `json:"mem_limit"`
}

// track is everything known about one container id.
type track struct {
	name   string // the latest one, so a rename carries the history along
	seq    int    // when it was last seen, relative to other tracks
	points []point
}

// History keeps Retention of usage at Bucket resolution. It is held in
// memory and, when it has a directory, appended to one file per UTC day so
// it survives a restart. At most the bucket being filled is lost in a crash.
type History struct {
	dir string // "" keeps it in memory only

	mu     sync.RWMutex
	tracks map[string]*track
	open   map[string]*point // the bucket being filled, by container id
	openAt int64
	seq    int // counts up as tracks are seen

	// Rows that could not be saved yet. Used only by save, which never runs
	// concurrently.
	unsaved []row
}

// OpenHistory loads the history saved in dir, creating dir if needed. With
// an empty dir the history is kept in memory only.
func OpenHistory(dir string) (*History, error) {
	return openHistory(dir, time.Now())
}

func openHistory(dir string, now time.Time) (*History, error) {
	h := &History{dir: dir, tracks: map[string]*track{}, open: map[string]*point{}}
	if dir == "" {
		return h, nil
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, err
	}
	// Find out now, not in five minutes, if the directory can't be written.
	probe, err := os.CreateTemp(dir, ".probe-*")
	if err != nil {
		return nil, err
	}
	_ = probe.Close()
	_ = os.Remove(probe.Name())

	h.removeOldFiles(now)
	entries, err := os.ReadDir(dir) // sorted by name, so oldest day first
	if err != nil {
		return nil, err
	}
	for _, e := range entries {
		if _, ok := fileDay(e.Name()); !ok {
			continue
		}
		if err := h.load(filepath.Join(dir, e.Name()), now); err != nil {
			slog.Warn("history: skipped a file", "file", e.Name(), "err", err)
		}
	}
	return h, nil
}

// fileDay is the UTC day a history file covers; ok is false for other files.
func fileDay(name string) (day time.Time, ok bool) {
	if filepath.Ext(name) != fileExt {
		return time.Time{}, false
	}
	day, err := time.Parse(dayLayout, name[:len(name)-len(fileExt)])
	return day, err == nil
}

func (h *History) load(path string, now time.Time) error {
	b, err := os.ReadFile(path)
	if err != nil {
		return err
	}
	oldest := now.Add(-Retention - retentionSlack).Unix()
	bad := 0
	// A save that failed after writing is retried, which repeats its rows.
	seen := map[row]bool{}
	for _, line := range bytes.Split(b, []byte{'\n'}) {
		if len(line) == 0 {
			continue
		}
		var r row
		// A crash or a full disk can leave a line cut short.
		if err := json.Unmarshal(line, &r); err != nil || r.ID == "" || r.N <= 0 {
			bad++
			continue
		}
		if r.Start < oldest || seen[r] {
			continue
		}
		seen[r] = true
		h.add(r.ID, r.Name, point{r.Start, r.N, r.CPUAvg, r.CPUMax, float64(r.MemAvg), r.MemMax, r.MemLimit})
	}
	if bad > 0 {
		slog.Warn("history: skipped unreadable lines", "file", filepath.Base(path), "lines", bad)
	}
	return nil
}

func (h *History) add(id, name string, p point) {
	t := h.tracks[id]
	if t == nil {
		t = &track{}
		h.tracks[id] = t
	}
	t.name = name
	h.seq++
	t.seq = h.seq
	// A restart splits a bucket into two rows.
	if n := len(t.points); n > 0 && t.points[n-1].start == p.start {
		t.points[n-1].merge(p)
		return
	}
	t.points = append(t.points, p)
}

// observation is one container's sample from a sampling round.
type observation struct {
	id, name string
	sample   Sample
}

// record adds a sampling round. When it starts a new bucket, the previous
// one is saved. Calls must not overlap each other or flush.
func (h *History) record(now time.Time, obs []observation) {
	start := now.Truncate(Bucket).Unix()
	h.mu.Lock()
	var rows []row
	rollover := start != h.openAt
	if rollover {
		rows = h.closeBucket(now)
		h.openAt = start
	}
	for _, o := range obs {
		p := h.open[o.id]
		if p == nil {
			p = &point{start: start}
			h.open[o.id] = p
		}
		s := o.sample
		p.merge(point{start, 1, s.CPUPct, s.CPUPct, float64(s.MemBytes), s.MemBytes, s.MemLimit})
		t := h.tracks[o.id]
		if t == nil {
			t = &track{}
			h.tracks[o.id] = t
		}
		h.seq++
		t.name, t.seq = o.name, h.seq
	}
	h.mu.Unlock()
	if rollover {
		h.save(now, rows)
	}
}

// flush saves the bucket being filled, for shutdown.
func (h *History) flush(now time.Time) {
	h.mu.Lock()
	rows := h.closeBucket(now)
	h.mu.Unlock()
	h.save(now, rows)
}

// closeBucket moves the open bucket into the tracks, drops what is past
// retention and returns the rows to save. h.mu must be held.
func (h *History) closeBucket(now time.Time) []row {
	// Least recently seen first, here and so in the file, which keeps the
	// order of containers that shared a name during the bucket.
	ids := make([]string, 0, len(h.open))
	for id := range h.open {
		ids = append(ids, id)
	}
	sort.Slice(ids, func(a, b int) bool { return h.tracks[ids[a]].seq < h.tracks[ids[b]].seq })
	rows := make([]row, 0, len(ids))
	for _, id := range ids {
		p, name := h.open[id], h.tracks[id].name
		h.add(id, name, *p)
		rows = append(rows, row{p.start, id, name, p.n, round2(p.cpuAvg), round2(p.cpuMax), uint64(p.memAvg), p.memMax, p.memLimit})
	}
	clear(h.open)

	oldest := now.Add(-Retention - retentionSlack).Unix()
	for id, t := range h.tracks {
		i := 0
		for i < len(t.points) && t.points[i].start < oldest {
			i++
		}
		if t.points = t.points[i:]; len(t.points) == 0 {
			delete(h.tracks, id)
		}
	}
	return rows
}

func round2(f float64) float64 { return float64(int64(f*100+0.5)) / 100 }

// save appends rows to the files of their days. Rows that can't be saved are
// kept and tried again with the next bucket; until then they are in memory.
// It also deletes expired files, so call it even when there are no rows.
func (h *History) save(now time.Time, rows []row) {
	if h.dir == "" {
		return
	}
	oldest := now.Add(-Retention - retentionSlack).Unix()
	byDay := map[string][]row{}
	for _, r := range append(h.unsaved, rows...) {
		if r.Start >= oldest {
			day := time.Unix(r.Start, 0).UTC().Format(dayLayout)
			byDay[day] = append(byDay[day], r)
		}
	}
	h.unsaved = nil
	for day, rows := range byDay {
		var buf bytes.Buffer
		enc := json.NewEncoder(&buf) // ends each row with a newline
		for _, r := range rows {
			if err := enc.Encode(r); err != nil {
				slog.Warn("history: encode", "err", err)
			}
		}
		if err := appendLines(filepath.Join(h.dir, day+fileExt), buf.Bytes()); err != nil {
			slog.Warn("history: could not save; will try again", "err", err)
			h.unsaved = append(h.unsaved, rows...)
		}
	}
	h.removeOldFiles(now)
}

// appendLines appends b to a file, first ending a line that an earlier
// interrupted write left incomplete.
// If the write fails it is undone where possible, so it can be retried; load
// ignores rows that end up in the file twice.
func appendLines(path string, b []byte) (err error) {
	f, err := os.OpenFile(path, os.O_RDWR|os.O_CREATE|os.O_APPEND, 0o600)
	if err != nil {
		return err
	}
	defer func() { err = errors.Join(err, f.Close()) }()
	size, err := f.Seek(0, io.SeekEnd)
	if err != nil {
		return err
	}
	if size > 0 {
		var last [1]byte
		if _, err := f.ReadAt(last[:], size-1); err != nil {
			return fmt.Errorf("read the end of %s: %w", path, err)
		}
		if last[0] != '\n' {
			b = append([]byte{'\n'}, b...)
		}
	}
	if _, err = f.Write(b); err != nil {
		err = errors.Join(err, f.Truncate(size))
	}
	return err
}

// removeOldFiles deletes day files that ended before the retention period.
// Files it doesn't recognise are left alone.
func (h *History) removeOldFiles(now time.Time) {
	entries, err := os.ReadDir(h.dir)
	if err != nil {
		slog.Warn("history: list files", "err", err)
		return
	}
	oldest := now.Add(-Retention - retentionSlack)
	for _, e := range entries {
		day, ok := fileDay(e.Name())
		if !ok || day.AddDate(0, 0, 1).After(oldest) {
			continue
		}
		if err := os.Remove(filepath.Join(h.dir, e.Name())); err != nil && !errors.Is(err, fs.ErrNotExist) {
			slog.Warn("history: remove an old file", "err", err)
		}
	}
}

// HistoryPoint is a container's usage over one step of a History query.
type HistoryPoint struct {
	Time     time.Time `json:"ts"`      // start of the step
	CPUPct   float64   `json:"cpu_pct"` // average, % of one core
	CPUMax   float64   `json:"cpu_max"` // highest single sample
	MemBytes uint64    `json:"mem_bytes"`
	MemMax   uint64    `json:"mem_max"`
	MemLimit uint64    `json:"mem_limit"`
}

// HistorySeries is the long-term history of one container name.
type HistorySeries struct {
	ID      string         `json:"id"` // the latest container with this name
	Name    string         `json:"name"`
	Samples []HistoryPoint `json:"samples"`
}

// Query returns the top containers since a time, in steps of step (rounded
// up to a multiple of Bucket), ordered by their highest step average of
// memory (byMem) or CPU. Unlike Collector.History it includes containers that
// are gone, and a container recreated under the same name continues the same
// series: the question it answers is what happened, not what is running.
func (h *History) Query(since, now time.Time, step time.Duration, byMem bool, top int) []HistorySeries {
	step = roundStep(step)
	sec := int64(step / time.Second)
	from, to := since.Unix()/sec*sec, now.Unix()

	type merged struct {
		id    string
		seq   int
		steps map[int64]*point
	}
	byName := map[string]*merged{}
	h.mu.RLock()
	for id, t := range h.tracks {
		add := func(p point) {
			if p.start < from || p.start > to {
				return
			}
			m := byName[t.name]
			if m == nil {
				m = &merged{steps: map[int64]*point{}}
				byName[t.name] = m
			}
			if t.seq > m.seq {
				m.id, m.seq = id, t.seq
			}
			at := p.start / sec * sec
			s := m.steps[at]
			if s == nil {
				s = &point{start: at}
				m.steps[at] = s
			}
			s.merge(p)
		}
		for _, p := range t.points {
			add(p)
		}
		if p := h.open[id]; p != nil {
			add(*p)
		}
	}
	h.mu.RUnlock()

	type ranked struct {
		HistorySeries
		peak float64
	}
	all := make([]ranked, 0, len(byName))
	for name, m := range byName {
		r := ranked{HistorySeries: HistorySeries{ID: m.id, Name: name, Samples: make([]HistoryPoint, 0, len(m.steps))}}
		for _, p := range m.steps {
			if byMem {
				r.peak = max(r.peak, p.memAvg)
			} else {
				r.peak = max(r.peak, p.cpuAvg)
			}
			r.Samples = append(r.Samples, HistoryPoint{
				Time:     time.Unix(p.start, 0).UTC(),
				CPUPct:   round2(p.cpuAvg),
				CPUMax:   round2(p.cpuMax),
				MemBytes: uint64(p.memAvg),
				MemMax:   p.memMax,
				MemLimit: p.memLimit,
			})
		}
		sort.Slice(r.Samples, func(a, b int) bool { return r.Samples[a].Time.Before(r.Samples[b].Time) })
		all = append(all, r)
	}
	sort.Slice(all, func(a, b int) bool {
		if all[a].peak != all[b].peak {
			return all[a].peak > all[b].peak
		}
		return all[a].Name < all[b].Name
	})
	out := make([]HistorySeries, 0, min(top, len(all)))
	for _, r := range all[:min(top, len(all))] {
		out = append(out, r.HistorySeries)
	}
	return out
}

// roundStep rounds up to a whole number of buckets, at least one.
func roundStep(step time.Duration) time.Duration {
	return max(1, (step+Bucket-1)/Bucket) * Bucket
}
