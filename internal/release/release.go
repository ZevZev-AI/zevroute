// Package release is the single write path for configuration and switches:
// validate, compile, compare-and-swap, audit. zrctl and the Console both use
// it, so neither can bypass validation.
package release

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"sort"
	"strings"
	"time"

	"sigs.k8s.io/yaml"

	"github.com/ZevZev-AI/zevroute/internal/config"
	"github.com/ZevZev-AI/zevroute/internal/instance"
	"github.com/ZevZev-AI/zevroute/internal/kv"
	"github.com/ZevZev-AI/zevroute/internal/ops"
	"github.com/ZevZev-AI/zevroute/internal/plugin"
	"github.com/ZevZev-AI/zevroute/internal/secrets"
	"github.com/ZevZev-AI/zevroute/internal/store"
)

var idPattern = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]{0,127}$`)

// ErrConflict means someone else changed the active pointer first.
var ErrConflict = errors.New("conflict: the active release changed concurrently (re-run to retry)")

// ValidID reports whether id can name a release.
func ValidID(id string) bool { return idPattern.MatchString(id) }

// Manager performs control-plane writes.
type Manager struct {
	Store  kv.Store
	Prefix string
	Now    func() time.Time
}

func (m *Manager) now() time.Time {
	if m.Now != nil {
		return m.Now()
	}
	return time.Now()
}

// Current returns the active pointer and its revision (zero when none).
func (m *Manager) Current(ctx context.Context) (store.Active, int64, error) {
	e, ok, err := m.Store.GetEntry(ctx, m.Prefix+store.ActiveKey)
	if err != nil || !ok {
		return store.Active{}, 0, err
	}
	var a store.Active
	if err := json.Unmarshal(e.Value, &a); err != nil {
		return store.Active{}, 0, fmt.Errorf("active pointer: %w", err)
	}
	return a, e.ModRev, nil
}

// Document returns a stored release document.
func (m *Manager) Document(ctx context.Context, id string) ([]byte, error) {
	data, ok, err := m.Store.Get(ctx, m.Prefix+store.ReleasesPrefix+id)
	if err != nil {
		return nil, err
	}
	if !ok {
		return nil, fmt.Errorf("release %s not found", id)
	}
	return data, nil
}

// PublishInput describes a new release.
type PublishInput struct {
	Release  string
	Document []byte
	By       string
	Note     string
	// AllowMissingSecrets publishes even if secret:// ids do not exist.
	AllowMissingSecrets bool
	// SkipInstanceCheck publishes even if live instances cannot load the
	// document's schema_version.
	SkipInstanceCheck bool
}

// Publish validates the document, stores it as an immutable release and
// points active at it, in one transaction guarded by the active revision.
func (m *Manager) Publish(ctx context.Context, in PublishInput) (store.Active, error) {
	if !ValidID(in.Release) {
		return store.Active{}, fmt.Errorf("invalid release id %q", in.Release)
	}
	snap, err := config.Load(in.Document, in.Release, 0, "publish")
	if err != nil {
		return store.Active{}, err
	}
	if !in.AllowMissingSecrets {
		if ids := snap.SecretIDs(); len(ids) > 0 {
			missing, err := secrets.Missing(ctx, m.Store, m.Prefix, ids)
			if err != nil {
				return store.Active{}, err
			}
			if len(missing) > 0 {
				return store.Active{}, fmt.Errorf("release references secrets that do not exist: %s", strings.Join(missing, ", "))
			}
		}
	}
	var shas []string
	for _, p := range snap.Plugins {
		if p.Spec.URL == "" {
			shas = append(shas, p.SHA256)
		}
	}
	if missing, err := plugin.Missing(ctx, m.Store.Get, m.Prefix, shas); err != nil {
		return store.Active{}, err
	} else if len(missing) > 0 {
		return store.Active{}, fmt.Errorf("release references plugins that were not pushed (zrctl plugin push): %s", strings.Join(missing, ", "))
	}
	if !in.SkipInstanceCheck {
		if err := m.checkInstances(ctx, in.Document); err != nil {
			return store.Active{}, err
		}
	}
	cur, rev, err := m.Current(ctx)
	if err != nil {
		return store.Active{}, err
	}
	now := m.now().UTC()
	next := store.Active{Release: in.Release, By: in.By, At: now, Note: in.Note, Previous: cur.Release}
	activeJSON, _ := json.Marshal(next)
	relKey := m.Prefix + store.ReleasesPrefix + in.Release
	ok, err := m.Store.Txn(ctx,
		[]kv.Cond{{Key: m.Prefix + store.ActiveKey, ModRev: rev}, {Key: relKey}},
		[]kv.Op{
			{Key: relKey, Value: in.Document},
			{Key: m.Prefix + store.ActiveKey, Value: activeJSON},
			auditOp(m.Prefix, Record{At: now, By: in.By, Action: "publish", Release: in.Release, From: cur.Release, Note: in.Note}),
		})
	if err != nil {
		return store.Active{}, err
	}
	if !ok {
		if _, exists, _ := m.Store.Get(ctx, relKey); exists {
			return store.Active{}, fmt.Errorf("release %s already exists (releases are immutable; pick a new id)", in.Release)
		}
		return store.Active{}, ErrConflict
	}
	m.trimAudit(ctx)
	return next, nil
}

// checkInstances refuses documents that live instances cannot load.
func (m *Manager) checkInstances(ctx context.Context, doc []byte) error {
	var head struct {
		SchemaVersion int `json:"schema_version"`
	}
	if err := yaml.Unmarshal(doc, &head); err != nil {
		return err
	}
	insts, err := instance.List(ctx, m.Store, m.Prefix)
	if err != nil {
		return err
	}
	var bad []string
	for _, i := range insts {
		if !containsInt(i.SchemaVersions, head.SchemaVersion) {
			bad = append(bad, fmt.Sprintf("%s (%s)", i.ID, i.Version))
		}
	}
	if len(bad) > 0 {
		return fmt.Errorf("instances cannot load schema_version %d: %s", head.SchemaVersion, strings.Join(bad, ", "))
	}
	return nil
}

func containsInt(list []int, v int) bool {
	for _, x := range list {
		if x == v {
			return true
		}
	}
	return false
}

// Rollback points active at an existing release (default: the previous one).
func (m *Manager) Rollback(ctx context.Context, to, by, note string) (store.Active, error) {
	cur, rev, err := m.Current(ctx)
	if err != nil {
		return store.Active{}, err
	}
	if to == "" {
		if cur.Previous == "" {
			return store.Active{}, errors.New("the active release has no previous release; name one explicitly")
		}
		to = cur.Previous
	}
	if to == cur.Release {
		return store.Active{}, fmt.Errorf("%s is already active", to)
	}
	doc, err := m.Document(ctx, to)
	if err != nil {
		return store.Active{}, err
	}
	if _, err := config.Load(doc, to, 0, "rollback"); err != nil {
		return store.Active{}, fmt.Errorf("release %s does not load with this build: %w", to, err)
	}
	now := m.now().UTC()
	next := store.Active{Release: to, By: by, At: now, Note: note, Previous: cur.Release}
	activeJSON, _ := json.Marshal(next)
	ok, err := m.Store.Txn(ctx,
		[]kv.Cond{{Key: m.Prefix + store.ActiveKey, ModRev: rev}},
		[]kv.Op{
			{Key: m.Prefix + store.ActiveKey, Value: activeJSON},
			auditOp(m.Prefix, Record{At: now, By: by, Action: "rollback", Release: to, From: cur.Release, Note: note}),
		})
	if err != nil {
		return store.Active{}, err
	}
	if !ok {
		return store.Active{}, ErrConflict
	}
	m.trimAudit(ctx)
	return next, nil
}

// Info describes a stored release.
type Info struct {
	ID          string    `json:"id"`
	Active      bool      `json:"active"`
	PublishedAt time.Time `json:"published_at,omitempty"`
	By          string    `json:"by,omitempty"`
	Note        string    `json:"note,omitempty"`
	createRev   int64
}

// History lists releases, newest first, with publish details from the audit
// log where it still has them.
func (m *Manager) History(ctx context.Context) ([]Info, error) {
	entries, err := m.Store.Entries(ctx, m.Prefix+store.ReleasesPrefix)
	if err != nil {
		return nil, err
	}
	cur, _, err := m.Current(ctx)
	if err != nil {
		return nil, err
	}
	recs, err := m.Audit(ctx, 0)
	if err != nil {
		return nil, err
	}
	published := map[string]Record{}
	for _, r := range recs {
		if r.Action == "publish" {
			if _, seen := published[r.Release]; !seen {
				published[r.Release] = r
			}
		}
	}
	out := make([]Info, 0, len(entries))
	for _, e := range entries {
		id := strings.TrimPrefix(e.Key, m.Prefix+store.ReleasesPrefix)
		i := Info{ID: id, Active: id == cur.Release, createRev: e.CreateRev}
		if r, ok := published[id]; ok {
			i.PublishedAt, i.By, i.Note = r.At, r.By, r.Note
		}
		out = append(out, i)
	}
	sort.Slice(out, func(a, b int) bool { return out[a].createRev > out[b].createRev })
	return out, nil
}

// SetSwitch validates a switch against the active release, stores it and
// audits the change.
func (m *Manager) SetSwitch(ctx context.Context, s ops.Switch, force bool) error {
	if err := s.Validate(); err != nil {
		return err
	}
	if !force {
		cur, _, err := m.Current(ctx)
		if err != nil {
			return err
		}
		if cur.Release != "" {
			doc, err := m.Document(ctx, cur.Release)
			if err != nil {
				return err
			}
			snap, err := config.Load(doc, cur.Release, 0, "check")
			if err != nil {
				return err
			}
			if err := s.Check(snap); err != nil {
				return fmt.Errorf("%w (against active release %s; --force to set anyway)", err, cur.Release)
			}
		}
	}
	now := m.now()
	if err := ops.Put(ctx, m.Store, m.Prefix, s, now); err != nil {
		return err
	}
	sw := s
	return m.audit(ctx, Record{At: now.UTC(), By: s.By, Action: "switch.set", Switch: &sw, Note: s.Reason})
}

// DeleteSwitch removes a switch and audits it.
func (m *Manager) DeleteSwitch(ctx context.Context, id, by, note string) error {
	s, found, err := ops.Get(ctx, m.Store, m.Prefix, id)
	if err != nil {
		return err
	}
	ok, err := ops.Delete(ctx, m.Store, m.Prefix, id)
	if err != nil {
		return err
	}
	if !ok {
		return fmt.Errorf("switch %s not found (it may have expired)", id)
	}
	rec := Record{At: m.now().UTC(), By: by, Action: "switch.delete", SwitchID: id, Note: note}
	if found {
		rec.Switch = &s
	}
	return m.audit(ctx, rec)
}

// Status is the cluster view of the active release.
type Status struct {
	Active    store.Active    `json:"active"`
	Instances []instance.Info `json:"instances"`
	Converged int             `json:"converged"`
}

// Status reports which release every live instance runs.
func (m *Manager) Status(ctx context.Context) (Status, error) {
	cur, _, err := m.Current(ctx)
	if err != nil {
		return Status{}, err
	}
	insts, err := instance.List(ctx, m.Store, m.Prefix)
	if err != nil {
		return Status{}, err
	}
	st := Status{Active: cur, Instances: insts}
	for _, i := range insts {
		if cur.Release != "" && i.Release == cur.Release {
			st.Converged++
		}
	}
	return st, nil
}
