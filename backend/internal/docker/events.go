package docker

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"time"
)

// Event is an entry of GET /events for a container.
type Event struct {
	Action string `json:"Action"` // start, die, oom, "health_status: unhealthy"…
	Actor  struct {
		ID string `json:"ID"`
		// Attributes holds the container's labels as well as name, exitCode
		// and signal.
		Attributes map[string]string `json:"Attributes"`
	} `json:"Actor"`
	TimeNano int64 `json:"timeNano"`
}

// EventReader reads a stream opened by ContainerEvents.
type EventReader struct {
	body io.ReadCloser
	dec  *json.Decoder
}

// Next waits for the next event. It returns io.EOF when the daemon ends the
// stream, for example because it is shutting down.
func (r *EventReader) Next() (Event, error) {
	var e Event
	err := r.dec.Decode(&e)
	return e, err
}

// Close ends the stream.
func (r *EventReader) Close() error { return r.body.Close() }

// ContainerEvents opens a stream of the named container actions. It begins
// with those since the given time that the daemon still remembers (it keeps
// the last 256 events of any type), then continues until ctx is cancelled.
func (c *Client) ContainerEvents(ctx context.Context, since time.Time, actions []string) (*EventReader, error) {
	filters, err := json.Marshal(map[string][]string{"type": {"container"}, "event": actions})
	if err != nil {
		return nil, err
	}
	q := url.Values{
		"filters": {string(filters)},
		"since":   {fmt.Sprintf("%d.%09d", since.Unix(), since.Nanosecond())},
	}
	resp, err := c.do(ctx, c.stream, http.MethodGet, "/events", q, nil, nil)
	if err != nil {
		return nil, err
	}
	return &EventReader{body: resp.Body, dec: json.NewDecoder(resp.Body)}, nil
}
