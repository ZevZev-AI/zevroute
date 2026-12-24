package probe

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"
)

// Remote asks the gateway at adminURL to probe a provider's targets.
func Remote(ctx context.Context, adminURL, provider string, targets []string, items string, samples int) ([]Report, error) {
	body, _ := json.Marshal(map[string]any{"provider": provider, "targets": targets, "items": items, "samples": samples})
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, strings.TrimRight(adminURL, "/")+"/admin/probe", bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := (&http.Client{Timeout: 5 * time.Minute}).Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	data, _ := io.ReadAll(io.LimitReader(resp.Body, 4<<20))
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("probe: %s: %s", resp.Status, strings.TrimSpace(string(data)))
	}
	var reports []Report
	return reports, json.Unmarshal(data, &reports)
}

// RemoteModels asks the gateway at adminURL to list provider's upstream
// models.
func RemoteModels(ctx context.Context, adminURL, provider string) ([]string, error) {
	body, _ := json.Marshal(map[string]string{"provider": provider})
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, strings.TrimRight(adminURL, "/")+"/admin/models", bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := (&http.Client{Timeout: time.Minute}).Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	data, _ := io.ReadAll(io.LimitReader(resp.Body, 4<<20))
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("models: %s: %s", resp.Status, strings.TrimSpace(string(data)))
	}
	var out struct {
		Models []string `json:"models"`
	}
	return out.Models, json.Unmarshal(data, &out)
}
