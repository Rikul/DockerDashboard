package api

import (
	"encoding/json"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/Rikul/DockerDashboard/backend/internal/stats"
)

func TestStatsHistoryParams(t *testing.T) {
	h, err := stats.OpenHistory("")
	if err != nil {
		t.Fatal(err)
	}
	s := &Server{stats: stats.New(nil, 5*time.Second, time.Hour, h)}
	for query, step := range map[string]float64{
		"":                        300, // a day by default
		"?hours=24&sort=mem":      300,
		"?hours=168&top=3":        1800,
		"?hours=99999999999999":   1800, // capped at the retention
		"?hours=-1&top=x&sort=no": 300,
	} {
		w := httptest.NewRecorder()
		s.handleStatsHistory(w, httptest.NewRequest("GET", "/api/stats/history"+query, nil))
		var got struct {
			StepSec float64          `json:"step_sec"`
			Series  []map[string]any `json:"series"`
		}
		if err := json.Unmarshal(w.Body.Bytes(), &got); err != nil {
			t.Fatal(err)
		}
		if w.Code != 200 || got.StepSec != step || got.Series == nil {
			t.Errorf("%q: %d %s", query, w.Code, w.Body)
		}
	}
}
