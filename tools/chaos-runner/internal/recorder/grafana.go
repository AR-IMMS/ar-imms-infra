package recorder

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"net/http"
	"strings"
	"sync"
	"time"
)

// GrafanaRecorder posts region annotations on FaultInjected and closes them on FaultReverted.
// Errors are logged and never fail the experiment.
type GrafanaRecorder struct {
	baseURL string
	token   string
	client  *http.Client

	mu     sync.Mutex
	annIDs map[string]int64
}

// NewGrafanaRecorder builds a Grafana annotation sink. If client is nil, a 5s timeout client is used.
func NewGrafanaRecorder(baseURL, token string, client *http.Client) *GrafanaRecorder {
	if client == nil {
		client = &http.Client{Timeout: 5 * time.Second}
	}
	return &GrafanaRecorder{
		baseURL: strings.TrimRight(strings.TrimSpace(baseURL), "/"),
		token:   strings.TrimSpace(token),
		client:  client,
		annIDs:  make(map[string]int64),
	}
}

func (g *GrafanaRecorder) ExperimentStarted(context.Context, *Record) error  { return nil }
func (g *GrafanaRecorder) ExperimentFinished(context.Context, *Record) error { return nil }
func (g *GrafanaRecorder) Close() error                                      { return nil }

func (g *GrafanaRecorder) FaultInjected(ctx context.Context, r *Record, f *FaultRecord) error {
	if g.baseURL == "" {
		return nil
	}
	startMS := time.Now().UTC().UnixMilli()
	if f.InjectedAt != nil {
		startMS = f.InjectedAt.UnixMilli()
	}
	payload := map[string]any{
		"time": startMS,
		"tags": []string{"chaos", r.ScenarioID, f.FaultType, r.ExperimentID},
		"text": fmt.Sprintf("%s (%s) on %s — fault %s", r.ScenarioID, r.Variant, strings.Join(f.TargetHosts, ","), f.FaultType),
	}
	body, _ := json.Marshal(payload)
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, g.baseURL+"/api/annotations", bytes.NewReader(body))
	if err != nil {
		log.Printf("grafana annotation build request: %v", err)
		return nil
	}
	req.Header.Set("Content-Type", "application/json")
	g.applyAuth(req)

	resp, err := g.client.Do(req)
	if err != nil {
		log.Printf("grafana annotation POST failed (non-fatal): %v", err)
		return nil
	}
	defer resp.Body.Close()
	respBytes, _ := io.ReadAll(io.LimitReader(resp.Body, 8192))
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		log.Printf("grafana annotation POST returned %d (non-fatal): %s", resp.StatusCode, strings.TrimSpace(string(respBytes)))
		return nil
	}

	var parsed struct {
		ID int64 `json:"id"`
	}
	if err := json.Unmarshal(respBytes, &parsed); err == nil && parsed.ID > 0 {
		g.mu.Lock()
		g.annIDs[r.ExperimentID+"|"+f.FaultID] = parsed.ID
		g.mu.Unlock()
	}
	return nil
}

func (g *GrafanaRecorder) FaultReverted(ctx context.Context, r *Record, f *FaultRecord) error {
	if g.baseURL == "" {
		return nil
	}
	key := r.ExperimentID + "|" + f.FaultID
	g.mu.Lock()
	annID, ok := g.annIDs[key]
	delete(g.annIDs, key)
	g.mu.Unlock()
	if !ok || annID <= 0 {
		return nil
	}

	endMS := time.Now().UTC().UnixMilli()
	if f.RevertedAt != nil {
		endMS = f.RevertedAt.UnixMilli()
	}
	body, _ := json.Marshal(map[string]any{"timeEnd": endMS})
	req, err := http.NewRequestWithContext(ctx, http.MethodPatch, fmt.Sprintf("%s/api/annotations/%d", g.baseURL, annID), bytes.NewReader(body))
	if err != nil {
		log.Printf("grafana annotation PATCH build request: %v", err)
		return nil
	}
	req.Header.Set("Content-Type", "application/json")
	g.applyAuth(req)

	resp, err := g.client.Do(req)
	if err != nil {
		log.Printf("grafana annotation PATCH failed (non-fatal): %v", err)
		return nil
	}
	defer resp.Body.Close()
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		log.Printf("grafana annotation PATCH returned %d (non-fatal)", resp.StatusCode)
	}
	return nil
}

func (g *GrafanaRecorder) applyAuth(req *http.Request) {
	if g.token == "" {
		return
	}
	if user, pass, ok := strings.Cut(g.token, ":"); ok && !strings.HasPrefix(g.token, "glsa_") {
		req.SetBasicAuth(user, pass)
		return
	}
	req.Header.Set("Authorization", "Bearer "+g.token)
}
