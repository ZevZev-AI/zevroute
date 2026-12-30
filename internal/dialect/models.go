package dialect

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"sort"
	"strings"

	"github.com/ZevZev-AI/zevroute/internal/config"
	"github.com/ZevZev-AI/zevroute/internal/credential"
	"github.com/ZevZev-AI/zevroute/internal/mapping"
)

// ErrNoModelsEndpoint is returned for dialects that cannot list models.
var ErrNoModelsEndpoint = errors.New("the dialect declares no models_endpoint")

// maxModelsBody bounds a model list response.
const maxModelsBody = 4 << 20

// ListModels asks the provider's upstream for its model ids through the
// dialect's models_endpoint, authenticating with key like real traffic.
func (c *Client) ListModels(ctx context.Context, prov *config.CProvider, k credential.Key) ([]string, error) {
	key := k.Value
	d := prov.Dialect
	if d == nil || d.Models == nil || d.ModelsList == nil {
		return nil, ErrNoModelsEndpoint
	}
	fam := familyFor(d.Family)
	if d.Family == config.FamilyGenericJSON {
		fam = genericFamily{d: d}
	}
	var fh http.Header
	if d.Family == "anthropic" {
		fh = http.Header{"Anthropic-Version": {anthropicVersion}}
	}
	path, err := mapping.Template(d.Models.Path, prov.Vars)
	if err != nil {
		return nil, err
	}
	u := baseURL(Call{Target: &config.CTarget{Provider: prov}, Key: k}) + path
	h, u, tok, err := authorize(fam, d, prov, key, u, fh)
	if err != nil {
		return nil, err
	}
	if err := c.authorizeToken(ctx, h, tok); err != nil {
		return nil, fmt.Errorf("models endpoint: %w", err)
	}
	h.Set("Accept", "application/json")
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
	if err != nil {
		return nil, err
	}
	req.Header = h
	if err := c.signRequest(req, tok, nil); err != nil {
		return nil, fmt.Errorf("models endpoint: %w", err)
	}
	resp, err := c.HTTP.Do(req)
	if err != nil {
		return nil, fmt.Errorf("models endpoint: %w", redactKey(err, key))
	}
	defer resp.Body.Close()
	data, err := io.ReadAll(io.LimitReader(resp.Body, maxModelsBody))
	if err != nil {
		return nil, fmt.Errorf("models endpoint: %w", redactKey(err, key))
	}
	if resp.StatusCode != http.StatusOK {
		snippet := ""
		if s := summarizeError(data, key); s != nil {
			snippet = strings.TrimSpace(strings.Join([]string{s.Code, s.Type, s.Message}, " "))
		}
		return nil, fmt.Errorf("models endpoint: HTTP %d: %s", resp.StatusCode, snippet)
	}
	var doc any
	if err := json.Unmarshal(data, &doc); err != nil {
		return nil, fmt.Errorf("models endpoint: response is not JSON")
	}
	seen := map[string]bool{}
	var out []string
	for _, v := range d.ModelsList.All(doc) {
		id, ok := v.(string)
		if !ok || id == "" {
			continue
		}
		id = strings.TrimPrefix(id, d.Models.StripPrefix)
		if !seen[id] {
			seen[id] = true
			out = append(out, id)
		}
	}
	sort.Strings(out)
	return out, nil
}

// redactKey keeps a query-string key out of transport errors.
func redactKey(err error, key string) error {
	if key == "" || !strings.Contains(err.Error(), key) {
		return err
	}
	return errors.New(strings.ReplaceAll(err.Error(), key, "<key>"))
}
