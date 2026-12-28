package api

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/Rikul/DockerDashboard/backend/internal/alerts"
	"github.com/Rikul/DockerDashboard/backend/internal/attention"
	"github.com/Rikul/DockerDashboard/backend/internal/docker"
	"github.com/Rikul/DockerDashboard/backend/internal/registry"
	"github.com/Rikul/DockerDashboard/backend/internal/stats"
)

// ---- views: the JSON shapes the frontend reads (see frontend/src/types.ts)

type PortView struct {
	IP          string `json:"ip,omitempty"`
	PrivatePort int    `json:"private_port"`
	PublicPort  int    `json:"public_port,omitempty"`
	Type        string `json:"type"`
}

type MountView struct {
	Type        string `json:"type"`
	Name        string `json:"name,omitempty"`
	Source      string `json:"source"`
	Destination string `json:"destination"`
	RW          bool   `json:"rw"`
}

type ContainerView struct {
	ID            string      `json:"id"`
	Name          string      `json:"name"`
	Image         string      `json:"image"`
	ImageID       string      `json:"image_id"`
	Command       string      `json:"command"`
	Created       time.Time   `json:"created"`
	State         string      `json:"state"`
	Status        string      `json:"status"`
	Health        string      `json:"health,omitempty"` // healthy, unhealthy, starting
	ExitCode      *int        `json:"exit_code,omitempty"`
	OOMKilled     bool        `json:"oom_killed,omitempty"`
	RestartCount  int         `json:"restart_count"`
	RestartPolicy string      `json:"restart_policy,omitempty"`
	StartedAt     *time.Time  `json:"started_at,omitempty"`
	Ports         []PortView  `json:"ports"`
	Networks      []string    `json:"networks"`
	Mounts        []MountView `json:"mounts"`
	Project       string      `json:"project,omitempty"` // docker compose project
	CPUPct        *float64    `json:"cpu_pct,omitempty"`
	MemBytes      *uint64     `json:"mem_bytes,omitempty"`
	MemLimit      *uint64     `json:"mem_limit,omitempty"`
	MemLimitSet   bool        `json:"mem_limit_set"` // false: limit is the host's memory

	Attention []attention.Reason `json:"attention,omitempty"` // why it needs attention, if it does
}

func (v ContainerView) checkAttention() []attention.Reason {
	c := attention.Container{
		State: v.State, Health: v.Health, OOMKilled: v.OOMKilled, ExitCode: v.ExitCode,
		RestartCount: v.RestartCount, MemBytes: v.MemBytes, MemLimitSet: v.MemLimitSet,
	}
	if v.MemLimit != nil {
		c.MemLimit = *v.MemLimit
	}
	return attention.Check(c)
}

type ImageView struct {
	ID         string    `json:"id"`
	ShortID    string    `json:"short_id"`
	Ref        string    `json:"ref"`
	RepoTags   []string  `json:"repo_tags"`
	Repository string    `json:"repository"`
	Tag        string    `json:"tag"`
	Created    time.Time `json:"created"`
	Size       int64     `json:"size"`
	Containers int       `json:"containers"`
	Dangling   bool      `json:"dangling"`
}

type VolumeView struct {
	Name       string    `json:"name"`
	Driver     string    `json:"driver"`
	Mountpoint string    `json:"mountpoint"`
	Created    time.Time `json:"created,omitzero"`
	Size       int64     `json:"size"` // -1 when unknown
	UsedBy     []string  `json:"used_by"`
	Anonymous  bool      `json:"anonymous"`
	Project    string    `json:"project,omitempty"`
}

type NetworkView struct {
	ID         string    `json:"id"`
	Name       string    `json:"name"`
	Driver     string    `json:"driver"`
	Scope      string    `json:"scope"`
	Internal   bool      `json:"internal"`
	Subnet     string    `json:"subnet,omitempty"`
	Gateway    string    `json:"gateway,omitempty"`
	Created    time.Time `json:"created,omitzero"`
	Containers []string  `json:"containers"`
	Builtin    bool      `json:"builtin"`
	Project    string    `json:"project,omitempty"`
}

const projectLabel = "com.docker.compose.project"

// ---- system

func (s *Server) handleSystem(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	info, err := s.docker.Info(ctx)
	if err != nil {
		dockerError(w, err)
		return
	}
	ver, err := s.docker.Version(ctx)
	if err != nil {
		dockerError(w, err)
		return
	}
	resp := map[string]any{
		"name":               info.Name,
		"server_version":     info.ServerVersion,
		"api_version":        ver.APIVersion,
		"os":                 info.OperatingSystem,
		"arch":               info.Architecture,
		"kernel":             ver.KernelVersion,
		"cpus":               info.NCPU,
		"mem_total":          info.MemTotal,
		"storage_driver":     info.Driver,
		"read_only":          s.cfg.ReadOnly,
		"registry":           nil,
		"stats_interval_sec": s.stats.Interval().Seconds(),
	}
	if s.registry != nil {
		resp["registry"] = s.registry.Host()
	}
	writeJSON(w, http.StatusOK, resp)
}

func (s *Server) handleStats(w http.ResponseWriter, r *http.Request) {
	minutes, _ := strconv.Atoi(r.URL.Query().Get("minutes"))
	if minutes <= 0 || minutes > 60 {
		minutes = 60
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"interval_sec": s.stats.Interval().Seconds(),
		"series":       s.stats.History(time.Now().Add(-time.Duration(minutes) * time.Minute)),
	})
}

// handleStatsHistory serves the coarser history that goes back seven days.
func (s *Server) handleStatsHistory(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	maxHours := int(stats.Retention / time.Hour)
	hours, _ := strconv.Atoi(q.Get("hours"))
	if hours <= 0 {
		hours = 24
	}
	top, _ := strconv.Atoi(q.Get("top"))
	if top <= 0 {
		top = 5
	}
	step, series := s.stats.LongHistory(time.Duration(min(hours, maxHours))*time.Hour, q.Get("sort") == "mem", min(top, 50))
	writeJSON(w, http.StatusOK, map[string]any{
		"step_sec": step.Seconds(),
		"series":   series,
	})
}

// ---- containers

// inspect returns cached inspect data; it is refreshed when the container's
// state changes or after 30 seconds (restart counts and health move on).
func (s *Server) inspect(ctx context.Context, c docker.Container) (docker.ContainerJSON, error) {
	s.inspectMu.Lock()
	e, ok := s.inspectCache[c.ID]
	gen := s.inspectGen[c.ID]
	s.inspectMu.Unlock()
	if ok && e.state == c.State && time.Since(e.at) < 30*time.Second {
		return e.data, nil
	}
	data, err := s.docker.InspectContainer(ctx, c.ID)
	if err != nil {
		return data, err
	}
	s.inspectMu.Lock()
	if gen == s.inspectGen[c.ID] {
		s.inspectCache[c.ID] = inspectEntry{state: c.State, at: time.Now(), data: data}
	}
	s.inspectMu.Unlock()
	return data, nil
}

func (s *Server) containerViews(ctx context.Context) ([]ContainerView, error) {
	list, err := s.docker.ListContainers(ctx, true)
	if err != nil {
		return nil, err
	}
	latest := s.stats.Latest()
	out := make([]ContainerView, len(list))
	var wg sync.WaitGroup
	sem := make(chan struct{}, 8)
	live := make(map[string]bool, len(list))
	for i, c := range list {
		live[c.ID] = true
		v := ContainerView{
			ID: c.ID, Name: stats.Name(c.Names), Image: c.Image, ImageID: c.ImageID, Command: c.Command,
			Created: time.Unix(c.Created, 0).UTC(), State: c.State, Status: c.Status,
			Ports: []PortView{}, Networks: []string{}, Mounts: []MountView{}, Project: c.Labels[projectLabel],
		}
		seenPort := map[string]bool{}
		for _, p := range c.Ports {
			// IPv4 and IPv6 bindings of one port are listed twice.
			k := fmt.Sprintf("%d/%d/%s", p.PrivatePort, p.PublicPort, p.Type)
			if seenPort[k] {
				continue
			}
			seenPort[k] = true
			v.Ports = append(v.Ports, PortView{IP: p.IP, PrivatePort: p.PrivatePort, PublicPort: p.PublicPort, Type: p.Type})
		}
		sort.Slice(v.Ports, func(a, b int) bool { return v.Ports[a].PrivatePort < v.Ports[b].PrivatePort })
		for n := range c.NetworkSettings.Networks {
			v.Networks = append(v.Networks, n)
		}
		sort.Strings(v.Networks)
		for _, m := range c.Mounts {
			v.Mounts = append(v.Mounts, MountView{Type: m.Type, Name: m.Name, Source: m.Source, Destination: m.Destination, RW: m.RW})
		}
		v.Health = healthFromStatus(c.Status)
		if smp, ok := latest[c.ID]; ok && c.State == "running" {
			cpu, mem, lim := smp.CPUPct, smp.MemBytes, smp.MemLimit
			v.CPUPct, v.MemBytes, v.MemLimit = &cpu, &mem, &lim
		}
		out[i] = v
		wg.Add(1)
		go func() {
			defer wg.Done()
			sem <- struct{}{}
			defer func() { <-sem }()
			in, err := s.inspect(ctx, c)
			if err != nil {
				return // removed meanwhile; keep the list entry
			}
			v := &out[i]
			v.RestartCount = in.RestartCount
			v.RestartPolicy = in.HostConfig.RestartPolicy.Name
			v.OOMKilled = in.State.OOMKilled
			v.MemLimitSet = in.HostConfig.Memory > 0
			// The list's Status carries the current health; the inspect may
			// be cached, so it only fills in when Status says nothing, and
			// only while running (health isn't checked otherwise).
			if v.Health == "" && c.State == "running" && in.State.Health != nil && in.State.Health.Status != "none" {
				v.Health = in.State.Health.Status
			}
			if c.State == "exited" || c.State == "dead" {
				code := in.State.ExitCode
				v.ExitCode = &code
			}
			if t, err := time.Parse(time.RFC3339Nano, in.State.StartedAt); err == nil && !t.IsZero() && t.Year() > 1 {
				v.StartedAt = &t
			}
		}()
	}
	wg.Wait()
	for i := range out {
		out[i].Attention = out[i].checkAttention()
	}
	// Drop cache entries for containers that are gone.
	s.inspectMu.Lock()
	for id := range s.inspectCache {
		if !live[id] {
			delete(s.inspectCache, id)
		}
	}
	for id := range s.inspectGen {
		if !live[id] {
			delete(s.inspectGen, id)
		}
	}
	s.inspectMu.Unlock()
	sort.Slice(out, func(a, b int) bool { return out[a].Name < out[b].Name })
	return out, nil
}

// Attention lists every container with why it needs attention, exactly as
// GET /api/containers reports it. It is the source for alerts.
func (s *Server) Attention(ctx context.Context) ([]alerts.Container, error) {
	views, err := s.containerViews(ctx)
	if err != nil {
		return nil, err
	}
	out := make([]alerts.Container, len(views))
	for i, v := range views {
		out[i] = alerts.Container{ID: v.ID, Name: v.Name, Reasons: v.Attention}
	}
	return out, nil
}

// HostName is the Docker host's name, or "" if it can't be read.
func (s *Server) HostName(ctx context.Context) string {
	info, err := s.docker.Info(ctx)
	if err != nil {
		return ""
	}
	return info.Name
}

var healthRe = regexp.MustCompile(`\((healthy|unhealthy|health: starting)\)`)

func healthFromStatus(status string) string {
	m := healthRe.FindStringSubmatch(status)
	if m == nil {
		return ""
	}
	if m[1] == "health: starting" {
		return "starting"
	}
	return m[1]
}

func (s *Server) handleContainers(w http.ResponseWriter, r *http.Request) {
	out, err := s.containerViews(r.Context())
	if err != nil {
		dockerError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, out)
}

func (s *Server) handleContainerInspect(w http.ResponseWriter, r *http.Request) {
	// Return a trimmed inspect (state, restart policy, limits). Environment
	// variables are deliberately not included: they often hold secrets.
	data, err := s.docker.InspectContainer(r.Context(), r.PathValue("id"))
	if err != nil {
		dockerError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, data)
}

// handleContainerEvents returns a container's timeline, newest first.
func (s *Server) handleContainerEvents(w http.ResponseWriter, r *http.Request) {
	// The inspect turns a name or short id into the full id, and answers 404
	// for a container that doesn't exist.
	c, err := s.docker.InspectContainer(r.Context(), r.PathValue("id"))
	if err != nil {
		dockerError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"listening": s.events.Listening(),
		"events":    s.events.Timeline(c.ID),
	})
}

// handleContainerTop lists a running container's processes (docker top). The
// daemon answers 409 when the container is not running.
func (s *Server) handleContainerTop(w http.ResponseWriter, r *http.Request) {
	top, err := s.docker.ContainerTop(r.Context(), r.PathValue("id"))
	if err != nil {
		dockerError(w, err)
		return
	}
	if top.Titles == nil {
		top.Titles = []string{}
	}
	if top.Processes == nil {
		top.Processes = [][]string{}
	}
	redactTop(top.Titles, top.Processes)
	writeJSON(w, http.StatusOK, map[string]any{"titles": top.Titles, "processes": top.Processes})
}

// commandTitles are the ps columns that hold a process's command line.
var commandTitles = map[string]bool{"CMD": true, "COMMAND": true, "ARGS": true}

// urlPassword matches the password in a URL's user info (scheme://user:pass@host).
var urlPassword = regexp.MustCompile(`(://[^/\s:@]*:)[^/\s@]+@`)

// redactTop hides credential-looking arguments in the command column of a
// docker top result, in place. Processes often take passwords or tokens on
// their command line (--password=x, --token x, API_KEY=x, user:pass@host).
func redactTop(titles []string, procs [][]string) {
	for col, t := range titles {
		if !commandTitles[strings.ToUpper(t)] {
			continue
		}
		for _, row := range procs {
			if col < len(row) {
				row[col] = redactCommand(row[col])
			}
		}
	}
}

func redactCommand(cmd string) string {
	args := strings.Fields(cmd)
	for i := 0; i < len(args); i++ {
		args[i] = urlPassword.ReplaceAllString(args[i], "${1}REDACTED@")
		if name, _, ok := strings.Cut(args[i], "="); ok {
			if secretKey.MatchString(name) {
				args[i] = name + "=REDACTED"
			}
			continue
		}
		// "--password value": the value is the next argument.
		if strings.HasPrefix(args[i], "-") && secretKey.MatchString(args[i]) && i+1 < len(args) && !strings.HasPrefix(args[i+1], "-") {
			args[i+1] = "REDACTED"
			i++
		}
	}
	return strings.Join(args, " ")
}

// ChangeView is one path in a container's filesystem diff.
type ChangeView struct {
	Path string `json:"path"`
	Kind string `json:"kind"` // added, modified or deleted
}

// handleContainerDiff lists filesystem changes against the image (docker diff).
func (s *Server) handleContainerDiff(w http.ResponseWriter, r *http.Request) {
	changes, err := s.docker.ContainerChanges(r.Context(), r.PathValue("id"))
	if err != nil {
		dockerError(w, err)
		return
	}
	out := make([]ChangeView, 0, len(changes))
	for _, c := range changes {
		kind := "modified"
		switch c.Kind {
		case 1:
			kind = "added"
		case 2:
			kind = "deleted"
		}
		out = append(out, ChangeView{Path: c.Path, Kind: kind})
	}
	sort.SliceStable(out, func(a, b int) bool { return out[a].Path < out[b].Path })
	writeJSON(w, http.StatusOK, out)
}

// containerNameRe is the daemon's rule for container names.
var containerNameRe = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9_.-]+$`)

func (s *Server) handleContainerRename(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Name string `json:"name"`
	}
	if err := decodeBody(r, &body); err != nil {
		writeError(w, http.StatusBadRequest, `body must be {"name": "new-name"}`)
		return
	}
	name := strings.TrimSpace(body.Name)
	if !containerNameRe.MatchString(name) {
		writeError(w, http.StatusBadRequest, "a name needs at least 2 characters: letters, digits, underscore, dot or hyphen, starting with a letter or digit")
		return
	}
	if err := s.docker.RenameContainer(r.Context(), r.PathValue("id"), name); err != nil {
		dockerError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]string{"status": "renamed", "name": name})
}

func (s *Server) handleContainerAction(w http.ResponseWriter, r *http.Request) {
	id, action := r.PathValue("id"), r.PathValue("action")
	switch action {
	case "start", "stop", "restart", "pause", "unpause", "kill":
	default:
		writeError(w, http.StatusNotFound, "unknown action "+strconv.Quote(action))
		return
	}
	if err := s.docker.ContainerAction(r.Context(), id, action); err != nil {
		dockerError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]string{"status": "ok"})
}

func (s *Server) handleContainerRemove(w http.ResponseWriter, r *http.Request) {
	if err := s.docker.RemoveContainer(r.Context(), r.PathValue("id"), queryBool(r, "force"), queryBool(r, "volumes")); err != nil {
		dockerError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]string{"status": "removed"})
}

func (s *Server) handleContainersPrune(w http.ResponseWriter, r *http.Request) {
	rep, err := s.docker.PruneContainers(r.Context())
	if err != nil {
		dockerError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, rep)
}

// handleContainerLogs streams logs as Server-Sent Events: each event's data
// is a JSON LogLine. With follow=0 the stream ends after the tail.
//
// EventSource can't read the body of a failed response, so errors opening
// the stream are also sent as an "end" event with the reason, on a 200.
func (s *Server) handleContainerLogs(w http.ResponseWriter, r *http.Request) {
	// End the stream when the client goes away or the server shuts down.
	ctx, cancel := context.WithCancel(r.Context())
	defer cancel()
	defer context.AfterFunc(s.streamCtx(), cancel)()

	flusher, ok := w.(http.Flusher)
	if !ok {
		writeError(w, http.StatusInternalServerError, "streaming unsupported")
		return
	}
	startStream := func() {
		h := w.Header()
		h.Set("Content-Type", "text/event-stream")
		h.Set("Cache-Control", "no-store")
		h.Set("X-Accel-Buffering", "no") // let nginx pass events through
		w.WriteHeader(http.StatusOK)
		flusher.Flush()
	}
	// fail ends the stream with err, prefixed by why the logs are missing
	// when that is known.
	fail := func(err error, why string) {
		if errors.Is(err, context.Canceled) {
			return
		}
		reason := err.Error()
		if de := (*docker.Error)(nil); errors.As(err, &de) {
			reason = de.Message
		}
		if why != "" {
			reason = why + ": " + reason
		}
		if docker.StatusCode(err) >= 500 {
			slog.Warn("container logs unavailable", "err", err)
		}
		startStream()
		b, _ := json.Marshal(map[string]string{"reason": reason})
		fmt.Fprintf(w, "event: end\ndata: %s\n\n", b)
		flusher.Flush()
	}

	id := r.PathValue("id")
	in, err := s.docker.InspectContainer(ctx, id)
	if err != nil {
		fail(err, "")
		return
	}
	tail := r.URL.Query().Get("tail")
	if n, err := strconv.Atoi(tail); err != nil || n < 0 || n > 5000 {
		tail = "200"
	}
	follow := r.URL.Query().Get("follow") != "0"
	rc, err := s.docker.ContainerLogs(ctx, id, docker.LogOptions{Tail: tail, Follow: follow, Timestamps: queryBool(r, "timestamps")})
	if err != nil {
		why := ""
		if d := in.HostConfig.LogConfig.Type; docker.StatusCode(err) == http.StatusNotImplemented && d != "" {
			// e.g. --log-driver none, or a remote driver such as syslog.
			why = "the container's logging driver (" + d + ") doesn't keep logs Docker can read"
		}
		fail(err, why)
		return
	}
	defer rc.Close()
	startStream()

	lines := make(chan docker.LogLine, 256)
	errc := make(chan error, 1)
	go func() {
		lr := docker.NewLogReader(rc, in.Config.Tty)
		for {
			l, err := lr.Next()
			if err != nil {
				errc <- err
				return
			}
			select {
			case lines <- l:
			case <-ctx.Done():
				return
			}
		}
	}()
	keepalive := time.NewTicker(20 * time.Second)
	defer keepalive.Stop()
	for {
		select {
		case <-ctx.Done():
			if s.streamCtx().Err() != nil {
				fmt.Fprint(w, "event: end\ndata: {\"reason\":\"the dashboard server is shutting down\"}\n\n")
				flusher.Flush()
			}
			return
		case l := <-lines:
			b, _ := json.Marshal(l)
			fmt.Fprintf(w, "data: %s\n\n", b)
			// Batch whatever else is ready before flushing.
			for n := 0; n < 200; n++ {
				select {
				case l := <-lines:
					b, _ := json.Marshal(l)
					fmt.Fprintf(w, "data: %s\n\n", b)
					continue
				default:
				}
				break
			}
			flusher.Flush()
		case err := <-errc:
			// Drain lines already read, then say why the stream ended.
			for {
				select {
				case l := <-lines:
					b, _ := json.Marshal(l)
					fmt.Fprintf(w, "data: %s\n\n", b)
					continue
				default:
				}
				break
			}
			reason := "end"
			if s.streamCtx().Err() != nil {
				reason = "the dashboard server is shutting down"
			} else if !errors.Is(err, io.EOF) && !errors.Is(err, context.Canceled) {
				reason = err.Error()
			}
			b, _ := json.Marshal(map[string]string{"reason": reason})
			fmt.Fprintf(w, "event: end\ndata: %s\n\n", b)
			flusher.Flush()
			return
		case <-keepalive.C:
			fmt.Fprint(w, ": keepalive\n\n")
			flusher.Flush()
		}
	}
}

// ---- images

func (s *Server) handleImages(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	imgs, err := s.docker.ListImages(ctx)
	if err != nil {
		dockerError(w, err)
		return
	}
	cts, err := s.docker.ListContainers(ctx, true)
	if err != nil {
		dockerError(w, err)
		return
	}
	used := map[string]int{}
	for _, c := range cts {
		used[c.ImageID]++
	}
	out := make([]ImageView, 0, len(imgs))
	for _, im := range imgs {
		v := ImageView{
			ID: im.ID, ShortID: shortID(im.ID), Created: time.Unix(im.Created, 0).UTC(), Size: im.Size,
			Containers: used[im.ID], RepoTags: []string{},
		}
		for _, t := range im.RepoTags {
			if t != "<none>:<none>" {
				v.RepoTags = append(v.RepoTags, t)
			}
		}
		if len(v.RepoTags) == 0 {
			v.Dangling = true
			v.Ref = "<none>@" + v.ShortID
			v.Repository, v.Tag = "<none>", "<none>"
			if len(im.RepoDigests) > 0 {
				v.Repository = strings.SplitN(im.RepoDigests[0], "@", 2)[0]
			}
		} else {
			v.Ref = v.RepoTags[0]
			i := strings.LastIndex(v.Ref, ":")
			if i > strings.LastIndex(v.Ref, "/") {
				v.Repository, v.Tag = v.Ref[:i], v.Ref[i+1:]
			} else {
				v.Repository, v.Tag = v.Ref, ""
			}
		}
		out = append(out, v)
	}
	sort.Slice(out, func(a, b int) bool { return out[a].Size > out[b].Size })
	writeJSON(w, http.StatusOK, out)
}

func shortID(id string) string {
	id = strings.TrimPrefix(id, "sha256:")
	if len(id) > 12 {
		return id[:12]
	}
	return id
}

func (s *Server) handleImageInspect(w http.ResponseWriter, r *http.Request) {
	data, err := s.docker.InspectImage(r.Context(), r.PathValue("id"))
	if err != nil {
		dockerError(w, err)
		return
	}
	out, err := redactImageInspect(data)
	if err != nil {
		writeError(w, http.StatusBadGateway, "decode image inspect: "+err.Error())
		return
	}
	writeJSON(w, http.StatusOK, out)
}

// redactImageInspect drops the environment variables from a raw image
// inspect, matching the container inspect: values baked into an image with
// ENV often hold secrets, and read-only viewers must not see them.
func redactImageInspect(data []byte) (map[string]any, error) {
	var m map[string]any
	if err := json.Unmarshal(data, &m); err != nil {
		return nil, err
	}
	for _, key := range []string{"Config", "ContainerConfig"} {
		if cfg, ok := m[key].(map[string]any); ok {
			delete(cfg, "Env")
		}
	}
	return m, nil
}

func (s *Server) handleImageRemove(w http.ResponseWriter, r *http.Request) {
	out, err := s.docker.RemoveImage(r.Context(), r.PathValue("id"), queryBool(r, "force"))
	if err != nil {
		dockerError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, out)
}

func (s *Server) handleImagePull(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Ref string `json:"ref"`
	}
	if err := decodeBody(r, &body); err != nil || strings.TrimSpace(body.Ref) == "" {
		writeError(w, http.StatusBadRequest, `body must be {"ref": "image:tag"}`)
		return
	}
	ref := strings.TrimSpace(body.Ref)
	auth := ""
	if s.registry != nil && strings.HasPrefix(ref, s.registry.Host()+"/") {
		auth = s.registry.AuthHeader()
	}
	ctx, cancel := context.WithTimeout(r.Context(), 15*time.Minute)
	defer cancel()
	if err := s.docker.PullImage(ctx, ref, auth); err != nil {
		dockerError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]string{"status": "pulled", "ref": ref})
}

func (s *Server) handleImagesPrune(w http.ResponseWriter, r *http.Request) {
	rep, err := s.docker.PruneImages(r.Context(), queryBool(r, "all"))
	if err != nil {
		dockerError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, rep)
}

// ---- volumes

// diskUsage caches /system/df, which walks volume directories and can take
// seconds on big hosts.
func (s *Server) diskUsage(ctx context.Context, fresh bool) (*docker.DiskUsage, error) {
	s.dfMu.Lock()
	defer s.dfMu.Unlock()
	if !fresh && s.dfCache != nil && time.Since(s.dfCached) < 30*time.Second {
		return s.dfCache, nil
	}
	df, err := s.docker.DiskUsage(ctx)
	if err != nil {
		return nil, err
	}
	s.dfCache, s.dfCached = &df, time.Now()
	return s.dfCache, nil
}

func (s *Server) invalidateDiskUsage() {
	s.dfMu.Lock()
	s.dfCache = nil
	s.dfMu.Unlock()
}

var hex64 = regexp.MustCompile(`^[0-9a-f]{64}$`)

func (s *Server) handleVolumes(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	vols, err := s.docker.ListVolumes(ctx)
	if err != nil {
		dockerError(w, err)
		return
	}
	cts, err := s.docker.ListContainers(ctx, true)
	if err != nil {
		dockerError(w, err)
		return
	}
	sizes := map[string]int64{}
	if df, err := s.diskUsage(ctx, queryBool(r, "refresh")); err == nil {
		for _, v := range df.Volumes {
			if v.UsageData != nil {
				sizes[v.Name] = v.UsageData.Size
			}
		}
	}
	usedBy := map[string][]string{}
	for _, c := range cts {
		for _, m := range c.Mounts {
			if m.Type == "volume" && m.Name != "" {
				usedBy[m.Name] = append(usedBy[m.Name], stats.Name(c.Names))
			}
		}
	}
	out := make([]VolumeView, 0, len(vols))
	for _, v := range vols {
		size, ok := sizes[v.Name]
		if !ok {
			size = -1
		}
		vv := VolumeView{
			Name: v.Name, Driver: v.Driver, Mountpoint: v.Mountpoint, Size: size,
			UsedBy: usedBy[v.Name], Project: v.Labels[projectLabel],
			Anonymous: v.Labels["com.docker.volume.anonymous"] != "" || hex64.MatchString(v.Name),
		}
		if vv.UsedBy == nil {
			vv.UsedBy = []string{}
		}
		sort.Strings(vv.UsedBy)
		if t, err := time.Parse(time.RFC3339, v.CreatedAt); err == nil {
			vv.Created = t.UTC()
		}
		out = append(out, vv)
	}
	sort.Slice(out, func(a, b int) bool { return out[a].Name < out[b].Name })
	writeJSON(w, http.StatusOK, out)
}

func (s *Server) handleVolumeInspect(w http.ResponseWriter, r *http.Request) {
	data, err := s.docker.InspectVolume(r.Context(), r.PathValue("name"))
	if err != nil {
		dockerError(w, err)
		return
	}
	out, err := redactVolumeInspect(data)
	if err != nil {
		writeError(w, http.StatusBadGateway, "decode volume inspect: "+err.Error())
		return
	}
	writeJSON(w, http.StatusOK, out)
}

// secretKey matches option names that hold credentials, such as the
// password in a CIFS volume's "o" option.
var secretKey = regexp.MustCompile(`(?i)pass|secret|token|cred|key`)

// redactVolumeInspect hides credentials in a raw volume inspect's driver
// options: an option whose name looks secret, and secret-looking k=v parts
// of comma-separated mount options ("o": "addr=nas,username=u,password=p").
func redactVolumeInspect(data []byte) (map[string]any, error) {
	var m map[string]any
	if err := json.Unmarshal(data, &m); err != nil {
		return nil, err
	}
	opts, _ := m["Options"].(map[string]any)
	for k, v := range opts {
		if secretKey.MatchString(k) {
			opts[k] = "REDACTED"
			continue
		}
		str, ok := v.(string)
		if !ok {
			continue
		}
		parts := strings.Split(str, ",")
		for i, part := range parts {
			if name, _, ok := strings.Cut(part, "="); ok && secretKey.MatchString(name) {
				parts[i] = name + "=REDACTED"
			}
		}
		opts[k] = strings.Join(parts, ",")
	}
	return m, nil
}

func (s *Server) handleVolumeCreate(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Name   string `json:"name"`
		Driver string `json:"driver"`
	}
	if err := decodeBody(r, &body); err != nil {
		writeError(w, http.StatusBadRequest, "invalid body")
		return
	}
	if body.Driver == "" {
		body.Driver = "local"
	}
	v, err := s.docker.CreateVolume(r.Context(), body.Name, body.Driver, nil)
	if err != nil {
		dockerError(w, err)
		return
	}
	s.invalidateDiskUsage()
	writeJSON(w, http.StatusCreated, v)
}

func (s *Server) handleVolumeRemove(w http.ResponseWriter, r *http.Request) {
	if err := s.docker.RemoveVolume(r.Context(), r.PathValue("name"), queryBool(r, "force")); err != nil {
		dockerError(w, err)
		return
	}
	s.invalidateDiskUsage()
	writeJSON(w, http.StatusOK, map[string]string{"status": "removed"})
}

func (s *Server) handleVolumesPrune(w http.ResponseWriter, r *http.Request) {
	rep, err := s.docker.PruneVolumes(r.Context(), queryBool(r, "all"))
	if err != nil {
		dockerError(w, err)
		return
	}
	s.invalidateDiskUsage()
	writeJSON(w, http.StatusOK, rep)
}

// ---- networks

var builtinNetworks = map[string]bool{"bridge": true, "host": true, "none": true}

func (s *Server) handleNetworks(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	nets, err := s.docker.ListNetworks(ctx)
	if err != nil {
		dockerError(w, err)
		return
	}
	// Attached containers come from one container list, rather than an
	// inspect per network on every poll.
	cs, err := s.docker.ListContainers(ctx, true)
	if err != nil {
		dockerError(w, err)
		return
	}
	members := map[string][]string{} // network id -> container names
	for _, c := range cs {
		for _, ep := range c.NetworkSettings.Networks {
			if ep.NetworkID != "" {
				members[ep.NetworkID] = append(members[ep.NetworkID], stats.Name(c.Names))
			}
		}
	}
	out := make([]NetworkView, len(nets))
	for i, n := range nets {
		v := NetworkView{
			ID: n.ID, Name: n.Name, Driver: n.Driver, Scope: n.Scope, Internal: n.Internal,
			Containers: []string{}, Builtin: builtinNetworks[n.Name], Project: n.Labels[projectLabel],
		}
		if len(n.IPAM.Config) > 0 {
			v.Subnet, v.Gateway = n.IPAM.Config[0].Subnet, n.IPAM.Config[0].Gateway
		}
		if t, err := time.Parse(time.RFC3339Nano, n.Created); err == nil {
			v.Created = t.UTC()
		}
		v.Containers = append(v.Containers, members[n.ID]...)
		sort.Strings(v.Containers)
		out[i] = v
	}
	sort.Slice(out, func(a, b int) bool { return out[a].Name < out[b].Name })
	writeJSON(w, http.StatusOK, out)
}

func (s *Server) handleNetworkInspect(w http.ResponseWriter, r *http.Request) {
	data, err := s.docker.InspectNetwork(r.Context(), r.PathValue("id"))
	if err != nil {
		dockerError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, data)
}

func (s *Server) handleNetworkCreate(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Name     string `json:"name"`
		Driver   string `json:"driver"`
		Internal bool   `json:"internal"`
	}
	if err := decodeBody(r, &body); err != nil || body.Name == "" {
		writeError(w, http.StatusBadRequest, `body must be {"name": "...", "driver": "bridge", "internal": false}`)
		return
	}
	if body.Driver == "" {
		body.Driver = "bridge"
	}
	id, err := s.docker.CreateNetwork(r.Context(), body.Name, body.Driver, body.Internal)
	if err != nil {
		dockerError(w, err)
		return
	}
	writeJSON(w, http.StatusCreated, map[string]string{"id": id})
}

func (s *Server) handleNetworkRemove(w http.ResponseWriter, r *http.Request) {
	if err := s.docker.RemoveNetwork(r.Context(), r.PathValue("id")); err != nil {
		dockerError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]string{"status": "removed"})
}

func (s *Server) networkMembership(w http.ResponseWriter, r *http.Request, connect bool) {
	var body struct {
		Container string `json:"container"`
		Force     bool   `json:"force"`
	}
	if err := decodeBody(r, &body); err != nil || body.Container == "" {
		writeError(w, http.StatusBadRequest, `body must be {"container": "name or id"}`)
		return
	}
	var err error
	if connect {
		err = s.docker.ConnectNetwork(r.Context(), r.PathValue("id"), body.Container)
	} else {
		err = s.docker.DisconnectNetwork(r.Context(), r.PathValue("id"), body.Container, body.Force)
	}
	if err != nil {
		dockerError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]string{"status": "ok"})
}

func (s *Server) handleNetworkConnect(w http.ResponseWriter, r *http.Request) {
	s.networkMembership(w, r, true)
}

func (s *Server) handleNetworkDisconnect(w http.ResponseWriter, r *http.Request) {
	s.networkMembership(w, r, false)
}

func (s *Server) handleNetworksPrune(w http.ResponseWriter, r *http.Request) {
	rep, err := s.docker.PruneNetworks(r.Context())
	if err != nil {
		dockerError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, rep)
}

// ---- registry

func (s *Server) handleRegistry(w http.ResponseWriter, r *http.Request) {
	if s.registry == nil {
		writeJSON(w, http.StatusOK, map[string]any{"configured": false, "tags": []any{}})
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 60*time.Second)
	defer cancel()
	l, err := s.registry.List(ctx, time.Minute, queryBool(r, "refresh"))
	if err != nil {
		writeError(w, http.StatusBadGateway, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"configured": true, "host": s.registry.Host(), "tags": l.Tags, "problems": l.Problems})
}

func (s *Server) handleRegistryDelete(w http.ResponseWriter, r *http.Request) {
	if s.registry == nil {
		writeError(w, http.StatusNotFound, "no registry configured")
		return
	}
	repo, tag := r.PathValue("repo"), r.URL.Query().Get("tag")
	if repo == "" || tag == "" {
		writeError(w, http.StatusBadRequest, "repository path and ?tag= are required")
		return
	}
	if err := s.registry.DeleteTag(r.Context(), repo, tag); err != nil {
		status := http.StatusBadGateway
		switch {
		case errors.Is(err, registry.ErrNotFound):
			status = http.StatusNotFound
		case errors.Is(err, registry.ErrInvalidName):
			status = http.StatusBadRequest
		}
		writeError(w, status, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]string{"status": "deleted"})
}
