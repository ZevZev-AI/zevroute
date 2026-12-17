package release

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"sort"
	"time"

	"github.com/ZevZev-AI/zevroute/internal/kv"
	"github.com/ZevZev-AI/zevroute/internal/ops"
)

// AuditPrefix is where audit records live under the release prefix.
const AuditPrefix = "/audit/"

// KeepAudit is how many audit records are retained.
const KeepAudit = 1000

// Record is one audited control-plane change.
type Record struct {
	At       time.Time   `json:"at"`
	By       string      `json:"by,omitempty"`
	Action   string      `json:"action"` // publish, rollback, switch.set, switch.delete
	Release  string      `json:"release,omitempty"`
	From     string      `json:"from,omitempty"`
	SwitchID string      `json:"switch_id,omitempty"`
	Switch   *ops.Switch `json:"switch,omitempty"`
	Note     string      `json:"note,omitempty"`
}

// auditKey sorts chronologically; the random suffix keeps keys unique.
func auditKey(prefix string, at time.Time) string {
	var r [3]byte
	_, _ = rand.Read(r[:])
	return prefix + AuditPrefix + at.UTC().Format("20060102T150405.000000000Z") + "-" + hex.EncodeToString(r[:])
}

func auditOp(prefix string, r Record) kv.Op {
	data, _ := json.Marshal(r)
	return kv.Op{Key: auditKey(prefix, r.At), Value: data}
}

func (m *Manager) audit(ctx context.Context, r Record) error {
	op := auditOp(m.Prefix, r)
	if err := m.Store.Put(ctx, op.Key, op.Value); err != nil {
		return err
	}
	m.trimAudit(ctx)
	return nil
}

// trimAudit drops the oldest records beyond KeepAudit (best effort).
func (m *Manager) trimAudit(ctx context.Context) {
	entries, err := m.Store.Entries(ctx, m.Prefix+AuditPrefix)
	if err != nil || len(entries) <= KeepAudit {
		return
	}
	for _, e := range entries[:len(entries)-KeepAudit] {
		_, _ = m.Store.Delete(ctx, e.Key)
	}
}

// Audit returns up to limit records, newest first (limit <= 0: all).
func (m *Manager) Audit(ctx context.Context, limit int) ([]Record, error) {
	entries, err := m.Store.Entries(ctx, m.Prefix+AuditPrefix)
	if err != nil {
		return nil, err
	}
	sort.Slice(entries, func(i, j int) bool { return entries[i].Key > entries[j].Key })
	var out []Record
	for _, e := range entries {
		var r Record
		if json.Unmarshal(e.Value, &r) == nil {
			out = append(out, r)
		}
		if limit > 0 && len(out) >= limit {
			break
		}
	}
	return out, nil
}
