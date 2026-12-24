// Package console is the operator Console: a JSON API over the same
// release, switch, secret and probe operations zrctl uses, plus an embedded
// single-page UI (Dashboard, Channels, Switches, Releases; source in
// web/console, built into web/ with npm run build). It can seal new keys but
// never read existing ones: it only holds the public key.
package console

import (
	"context"
	"crypto/subtle"
	"embed"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"net/http"
	"sort"
	"strconv"
	"strings"
	"time"

	"sigs.k8s.io/yaml"

	"github.com/ZevZev-AI/zevroute/catalog"
	"github.com/ZevZev-AI/zevroute/internal/config"
	"github.com/ZevZev-AI/zevroute/internal/credential"
	"github.com/ZevZev-AI/zevroute/internal/instance"
	"github.com/ZevZev-AI/zevroute/internal/kv"
	"github.com/ZevZev-AI/zevroute/internal/ops"
	"github.com/ZevZev-AI/zevroute/internal/probe"
	"github.com/ZevZev-AI/zevroute/internal/release"
	"github.com/ZevZev-AI/zevroute/internal/secrets"
)

//go:embed web
var web embed.FS

// Role orders permissions.
type Role int

// Roles.
const (
	Viewer Role = iota + 1
	Operator
	Admin
)

// ParseRole parses viewer, operator or admin.
func ParseRole(s string) (Role, error) {
	switch s {
	case "viewer":
		return Viewer, nil
	case "operator":
		return Operator, nil
	case "admin":
		return Admin, nil
	}
	return 0, fmt.Errorf("unknown role %q", s)
}

func (r Role) String() string {
	return [...]string{"", "viewer", "operator", "admin"}[r]
}

// User is one Console account.
type User struct {
	Name  string
	Token string
	Role  Role
}

// LoadUsers reads a users file: users: [{name, role, token: env://VAR}].
func LoadUsers(data []byte) ([]User, error) {
	var f struct {
		Users []struct {
			Name  string `json:"name"`
			Role  string `json:"role"`
			Token string `json:"token"`
		} `json:"users"`
	}
	if err := yaml.UnmarshalStrict(data, &f); err != nil {
		return nil, err
	}
	var out []User
	for _, u := range f.Users {
		role, err := ParseRole(u.Role)
		if err != nil {
			return nil, fmt.Errorf("user %s: %w", u.Name, err)
		}
		tok, err := credential.ResolveRef(u.Token)
		if err != nil || len(tok) < 16 {
			return nil, fmt.Errorf("user %s: token must be an env:// or file:// reference to at least 16 characters", u.Name)
		}
		out = append(out, User{Name: u.Name, Token: tok, Role: role})
	}
	if len(out) == 0 {
		return nil, errors.New("no users")
	}
	return out, nil
}

// Server is the Console.
type Server struct {
	Store  kv.Store
	Prefix string
	Users  []User
	Log    *slog.Logger
	// Prom serves the Dashboard's time series (nil: charts are hidden and
	// live instance data is shown instead).
	Prom *Prometheus
	// HTTP reaches gateways' admin APIs (default: 5s timeout).
	HTTP *http.Client
	// Now is the clock (default time.Now).
	Now func() time.Time
}

func (s *Server) now() time.Time {
	if s.Now != nil {
		return s.Now()
	}
	return time.Now()
}

func (s *Server) manager() *release.Manager {
	return &release.Manager{Store: s.Store, Prefix: s.Prefix}
}

type ctxKey struct{}

func userOf(r *http.Request) User { u, _ := r.Context().Value(ctxKey{}).(User); return u }

// Handler serves the UI and the API.
func (s *Server) Handler() http.Handler {
	mux := http.NewServeMux()
	static, _ := fs.Sub(web, "web")
	mux.Handle("GET /", http.FileServerFS(static))

	api := func(pattern string, need Role, h func(*http.Request) (any, error)) {
		mux.HandleFunc(pattern, s.wrap(need, h))
	}
	api("GET /api/me", Viewer, func(r *http.Request) (any, error) {
		u := userOf(r)
		return map[string]string{"name": u.Name, "role": u.Role.String()}, nil
	})
	api("GET /api/overview", Viewer, s.overview)
	api("GET /api/dialects", Viewer, s.dialects)
	api("GET /api/providers", Viewer, s.providers)
	api("POST /api/providers", Operator, s.addProvider)
	api("POST /api/providers/{name}/test", Operator, s.testProvider)
	api("POST /api/providers/{name}/models", Operator, s.providerModels)
	api("POST /api/providers/{name}/models/add", Operator, s.addModels)
	api("POST /api/providers/{name}/status", Operator, s.providerStatus)
	api("GET /api/switches", Viewer, s.switches)
	api("POST /api/switches", Operator, s.setSwitch)
	api("DELETE /api/switches/{id}", Operator, s.deleteSwitch)
	api("GET /api/releases", Viewer, func(r *http.Request) (any, error) { return s.manager().History(r.Context()) })
	api("GET /api/releases/{id}", Viewer, s.getRelease)
	api("POST /api/releases", Admin, s.publish)
	api("POST /api/rollback", Admin, s.rollback)
	api("GET /api/diff", Viewer, s.diff)
	api("GET /api/dashboard/overview", Viewer, s.dashOverview)
	api("GET /api/dashboard/scenes", Viewer, s.dashScenes)
	api("GET /api/dashboard/scenes/{name}", Viewer, s.dashScene)
	api("GET /api/dashboard/targets", Viewer, s.dashTargets)
	api("POST /api/dashboard/plan", Viewer, s.dashPlan)
	api("GET /api/dashboard/traces", Viewer, s.dashTraces)
	api("GET /api/dashboard/shadow", Viewer, s.dashShadow)
	api("GET /api/audit", Viewer, func(r *http.Request) (any, error) {
		limit, _ := strconv.Atoi(r.URL.Query().Get("limit"))
		if limit <= 0 || limit > 1000 {
			limit = 100
		}
		return s.manager().Audit(r.Context(), limit)
	})
	return securityHeaders(mux)
}

func securityHeaders(h http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Security-Policy", "default-src 'self'; style-src 'self'; script-src 'self'; frame-ancestors 'none'")
		w.Header().Set("X-Content-Type-Options", "nosniff")
		w.Header().Set("Referrer-Policy", "no-referrer")
		h.ServeHTTP(w, r)
	})
}

// httpError carries a status code.
type httpError struct {
	code int
	msg  string
}

func (e *httpError) Error() string { return e.msg }

func badRequest(format string, a ...any) error {
	return &httpError{http.StatusBadRequest, fmt.Sprintf(format, a...)}
}

func forbidden(format string, a ...any) error {
	return &httpError{http.StatusForbidden, fmt.Sprintf(format, a...)}
}

func (s *Server) authenticate(r *http.Request) (User, bool) {
	tok, ok := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer ")
	if !ok {
		return User{}, false
	}
	var found User
	match := false
	for _, u := range s.Users {
		if subtle.ConstantTimeCompare([]byte(tok), []byte(u.Token)) == 1 {
			found, match = u, true
		}
	}
	return found, match
}

func (s *Server) wrap(need Role, h func(*http.Request) (any, error)) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("Cache-Control", "no-store")
		u, ok := s.authenticate(r)
		if !ok {
			w.WriteHeader(http.StatusUnauthorized)
			_ = json.NewEncoder(w).Encode(map[string]string{"error": "unauthorized"})
			return
		}
		if u.Role < need {
			w.WriteHeader(http.StatusForbidden)
			_ = json.NewEncoder(w).Encode(map[string]string{"error": "needs role " + need.String()})
			return
		}
		ctx, cancel := context.WithTimeout(context.WithValue(r.Context(), ctxKey{}, u), 5*time.Minute)
		defer cancel()
		out, err := h(r.WithContext(ctx))
		if err != nil {
			code := http.StatusInternalServerError
			var he *httpError
			switch {
			case errors.As(err, &he):
				code = he.code
			case errors.Is(err, release.ErrConflict):
				code = http.StatusConflict
			case strings.Contains(err.Error(), "invalid configuration"), strings.Contains(err.Error(), "not found"),
				strings.Contains(err.Error(), "already exists"), strings.Contains(err.Error(), "referenced"),
				strings.Contains(err.Error(), "not promoting"), strings.Contains(err.Error(), "unknown"):
				code = http.StatusUnprocessableEntity
			}
			if code == http.StatusInternalServerError && s.Log != nil {
				s.Log.Error("console request failed", "path", r.URL.Path, "error", err)
			}
			w.WriteHeader(code)
			_ = json.NewEncoder(w).Encode(map[string]string{"error": err.Error()})
			return
		}
		_ = json.NewEncoder(w).Encode(out)
	}
}

func decode(r *http.Request, v any) error {
	dec := json.NewDecoder(io.LimitReader(r.Body, 2<<20))
	dec.DisallowUnknownFields()
	if err := dec.Decode(v); err != nil {
		return badRequest("bad request body: %v", err)
	}
	return nil
}

func (s *Server) overview(r *http.Request) (any, error) {
	st, err := s.manager().Status(r.Context())
	if err != nil {
		return nil, err
	}
	sw, err := ops.List(r.Context(), s.Store, s.Prefix, time.Now())
	if err != nil {
		return nil, err
	}
	return map[string]any{"status": st, "switches": len(sw)}, nil
}

func (s *Server) activeSnapshot(ctx context.Context) (*config.Snapshot, error) {
	cur, _, err := s.manager().Current(ctx)
	if err != nil || cur.Release == "" {
		return nil, err
	}
	doc, err := s.manager().Document(ctx, cur.Release)
	if err != nil {
		return nil, err
	}
	return config.Load(doc, cur.Release, 0, "console")
}

func (s *Server) dialects(r *http.Request) (any, error) {
	names := map[string]bool{}
	for _, n := range catalog.DialectNames() {
		names[n] = true
	}
	if snap, err := s.activeSnapshot(r.Context()); err == nil && snap != nil {
		for n := range snap.Dialects {
			names[n] = true
		}
	}
	out := make([]string, 0, len(names))
	for n := range names {
		out = append(out, n)
	}
	sort.Strings(out)
	return out, nil
}

type targetView struct {
	Name         string              `json:"name"`
	Model        string              `json:"model"`
	Capabilities config.Capabilities `json:"capabilities"`
	Probe        *probe.Report       `json:"probe,omitempty"`
}

type providerView struct {
	Name        string       `json:"name"`
	Status      string       `json:"status"`
	Dialect     string       `json:"dialect"`
	BaseURL     string       `json:"base_url"`
	Tags        []string     `json:"tags,omitempty"`
	Priority    int          `json:"priority,omitempty"`
	Weight      int          `json:"weight,omitempty"`
	FaultDomain string       `json:"fault_domain"`
	Keys        int          `json:"keys"`
	Targets     []targetView `json:"targets"`
}

func (s *Server) providers(r *http.Request) (any, error) {
	snap, err := s.activeSnapshot(r.Context())
	if err != nil || snap == nil {
		return []providerView{}, err
	}
	out := []providerView{}
	for name, p := range snap.Providers {
		reports, err := probe.Latest(r.Context(), s.Store, s.Prefix, name)
		if err != nil {
			return nil, err
		}
		v := providerView{Name: name, Status: p.Status, Dialect: p.Spec.Dialect, BaseURL: p.Spec.BaseURL, Tags: p.Spec.Tags,
			Priority: p.Spec.Priority, Weight: p.Spec.Weight, FaultDomain: p.FaultDomain, Keys: len(p.Spec.Credentials), Targets: []targetView{}}
		for tn, t := range snap.Targets {
			if t.Provider != p {
				continue
			}
			tv := targetView{Name: tn, Model: t.Spec.Model, Capabilities: t.Spec.Capabilities}
			if rep, ok := reports[tn]; ok {
				tv.Probe = &rep
			}
			v.Targets = append(v.Targets, tv)
		}
		sort.Slice(v.Targets, func(i, j int) bool { return v.Targets[i].Name < v.Targets[j].Name })
		out = append(out, v)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out, nil
}

// draftResult is returned by every release-producing call.
type draftResult struct {
	Base    string           `json:"base"`
	Diff    []release.Change `json:"diff"`
	Notes   []string         `json:"notes,omitempty"`
	Release string           `json:"release,omitempty"` // set when published
}

func (s *Server) finish(ctx context.Context, d release.Draft, notes []string, action, subject, note string, by User, dryRun bool) (draftResult, error) {
	changes, err := release.Diff(d.Old, d.Document)
	if err != nil {
		return draftResult{}, err
	}
	res := draftResult{Base: d.Base, Diff: changes, Notes: notes}
	if dryRun {
		return res, nil
	}
	a, err := s.manager().Publish(ctx, release.PublishInput{
		Release: release.NewReleaseID(time.Now(), action, subject), Document: d.Document, By: by.Name, Note: note,
	})
	if err != nil {
		return draftResult{}, err
	}
	res.Release = a.Release
	return res, nil
}

type addProviderRequest struct {
	Name            string            `json:"name"`
	Dialect         string            `json:"dialect"`
	BaseURL         string            `json:"base_url"`
	DialectVars     map[string]string `json:"dialect_vars,omitempty"`
	Models          []string          `json:"models"`
	Tags            []string          `json:"tags,omitempty"`
	FaultDomain     string            `json:"fault_domain,omitempty"`
	SubmitSemantics string            `json:"submit_semantics,omitempty"`
	Priority        int               `json:"priority,omitempty"`
	Weight          int               `json:"weight,omitempty"`
	// Keys are sealed into the secret store; they are never returned.
	Keys   []string `json:"keys,omitempty"`
	Note   string   `json:"note,omitempty"`
	DryRun bool     `json:"dry_run,omitempty"`
}

func (s *Server) addProvider(r *http.Request) (any, error) {
	var in addProviderRequest
	if err := decode(r, &in); err != nil {
		return nil, err
	}
	if len(in.Keys) > 32 {
		return nil, badRequest("at most 32 keys")
	}
	spec := release.ProviderSpec{
		Name: in.Name, Dialect: in.Dialect, BaseURL: in.BaseURL, DialectVars: in.DialectVars, Models: in.Models, Tags: in.Tags,
		FaultDomain: in.FaultDomain, SubmitSemantics: in.SubmitSemantics, Priority: in.Priority, Weight: in.Weight,
	}
	if spec.Dialect == "" {
		spec.Dialect = "openai"
	}
	var ids []string
	for i, k := range in.Keys {
		if strings.TrimSpace(k) == "" {
			return nil, badRequest("key %d is empty", i+1)
		}
		ids = append(ids, fmt.Sprintf("%s-k%d", in.Name, i+1))
		spec.Credentials = append(spec.Credentials, secrets.RefScheme+ids[i])
	}
	var notes []string
	d, err := s.manager().Derive(r.Context(), func(doc *config.Document) error {
		var err error
		notes, err = release.AddProvider(doc, spec)
		return err
	})
	if err != nil {
		return nil, err
	}
	u := userOf(r)
	if !in.DryRun {
		for i, k := range in.Keys {
			if _, err := secrets.Put(r.Context(), s.Store, s.Prefix, ids[i], strings.TrimSpace(k), u.Name, time.Now()); err != nil {
				return nil, fmt.Errorf("storing key %d: %w", i+1, err)
			}
		}
	}
	return s.finish(r.Context(), d, notes, "add", in.Name, in.Note, u, in.DryRun)
}

// liveGateway returns the admin URL of an instance on the active release;
// only gateways can open managed secrets.
func (s *Server) liveGateway(ctx context.Context, what string) (string, error) {
	st, err := s.manager().Status(ctx)
	if err != nil {
		return "", err
	}
	for _, i := range st.Instances {
		if i.Release == st.Active.Release && i.Admin != "" {
			return instance.AdminURL(i), nil
		}
	}
	return "", &httpError{http.StatusServiceUnavailable, "no live gateway on the active release to " + what}
}

// activeDocument returns the active release's document.
func (s *Server) activeDocument(ctx context.Context) (config.Document, error) {
	var doc config.Document
	cur, _, err := s.manager().Current(ctx)
	if err != nil || cur.Release == "" {
		return doc, err
	}
	data, err := s.manager().Document(ctx, cur.Release)
	if err != nil {
		return doc, err
	}
	return doc, yaml.Unmarshal(data, &doc)
}

// providerModels lists the provider's upstream models through a live
// gateway, annotated with existing targets and the capability library.
func (s *Server) providerModels(r *http.Request) (any, error) {
	name := r.PathValue("name")
	admin, err := s.liveGateway(r.Context(), "list the models")
	if err != nil {
		return nil, err
	}
	ids, err := probe.RemoteModels(r.Context(), admin, name)
	if err != nil {
		return nil, &httpError{http.StatusBadGateway, err.Error()}
	}
	doc, err := s.activeDocument(r.Context())
	if err != nil {
		return nil, err
	}
	return release.DescribeModels(&doc, name, ids), nil
}

func (s *Server) addModels(r *http.Request) (any, error) {
	var in struct {
		Models []string `json:"models"`
		Force  bool     `json:"force,omitempty"`
		Note   string   `json:"note,omitempty"`
		DryRun bool     `json:"dry_run,omitempty"`
	}
	if err := decode(r, &in); err != nil {
		return nil, err
	}
	u, name := userOf(r), r.PathValue("name")
	if in.Force && u.Role < Admin {
		return nil, &httpError{http.StatusForbidden, "adding targets to a provider that takes traffic needs the admin role"}
	}
	var notes []string
	d, err := s.manager().Derive(r.Context(), func(doc *config.Document) error {
		var err error
		notes, err = release.AddModels(doc, name, in.Models, in.Force)
		return err
	})
	if err != nil {
		return nil, badRequest("%v", err)
	}
	return s.finish(r.Context(), d, notes, "models", name, in.Note, u, in.DryRun)
}

func (s *Server) testProvider(r *http.Request) (any, error) {
	var in struct {
		Targets []string `json:"targets,omitempty"`
		Items   string   `json:"items,omitempty"`
		Samples int      `json:"samples,omitempty"`
	}
	if r.ContentLength != 0 {
		if err := decode(r, &in); err != nil {
			return nil, err
		}
	}
	if _, err := probe.ParseItems(in.Items); err != nil {
		return nil, badRequest("%v", err)
	}
	admin, err := s.liveGateway(r.Context(), "run the probe")
	if err != nil {
		return nil, err
	}
	reports, err := probe.Remote(r.Context(), admin, r.PathValue("name"), in.Targets, in.Items, in.Samples)
	if err != nil {
		return nil, err
	}
	for _, rep := range reports {
		if err := probe.Save(r.Context(), s.Store, s.Prefix, rep); err != nil {
			return nil, err
		}
	}
	return reports, nil
}

func (s *Server) providerStatus(r *http.Request) (any, error) {
	var in struct {
		Status string `json:"status"`
		Force  bool   `json:"force,omitempty"`
		Note   string `json:"note,omitempty"`
		DryRun bool   `json:"dry_run,omitempty"`
	}
	if err := decode(r, &in); err != nil {
		return nil, err
	}
	u, name := userOf(r), r.PathValue("name")
	promoting := in.Status == config.StatusCanary || in.Status == config.StatusEnabled
	if promoting && u.Role < Admin {
		return nil, forbidden("promoting to %s needs role admin", in.Status)
	}
	if in.Force && u.Role < Admin {
		return nil, forbidden("force needs role admin")
	}
	gated := promoting || in.Status == config.StatusShadow
	var notes []string
	d, err := s.manager().Derive(r.Context(), func(doc *config.Document) error {
		if gated {
			reports, err := probe.Latest(r.Context(), s.Store, s.Prefix, name)
			if err != nil {
				return err
			}
			notes, err = release.Promote(doc, name, in.Status, reports, in.Force)
			return err
		}
		return release.SetProviderStatus(doc, name, in.Status)
	})
	if err != nil {
		return nil, err
	}
	return s.finish(r.Context(), d, notes, in.Status, name, release.PromoteNote(in.Note, in.Force && gated), u, in.DryRun)
}

func (s *Server) switches(r *http.Request) (any, error) {
	list, err := ops.List(r.Context(), s.Store, s.Prefix, time.Now())
	if list == nil {
		list = []ops.Switch{}
	}
	return list, err
}

func (s *Server) setSwitch(r *http.Request) (any, error) {
	var in struct {
		ops.Switch
		TTL   string `json:"ttl"`
		Force bool   `json:"force,omitempty"`
	}
	if err := decode(r, &in); err != nil {
		return nil, err
	}
	u := userOf(r)
	sw := in.Switch
	now := time.Now()
	sw.By, sw.CreatedAt, sw.ExpiresAt = u.Name, now.UTC(), nil
	if sw.ID == "" {
		sw.ID = ops.NewID(now)
	}
	switch in.TTL {
	case "none":
		if u.Role < Admin {
			return nil, forbidden("switches without expiry need role admin")
		}
	default:
		ttl := ops.DefaultTTL
		if in.TTL != "" {
			d, err := time.ParseDuration(in.TTL)
			if err != nil || d <= 0 {
				return nil, badRequest("ttl: want a duration like 30m or 2h, or none")
			}
			ttl = d
		}
		exp := now.Add(ttl).UTC()
		sw.ExpiresAt = &exp
	}
	if err := s.manager().SetSwitch(r.Context(), sw, in.Force); err != nil {
		return nil, badRequest("%v", err)
	}
	return sw, nil
}

func (s *Server) deleteSwitch(r *http.Request) (any, error) {
	if err := s.manager().DeleteSwitch(r.Context(), r.PathValue("id"), userOf(r).Name, r.URL.Query().Get("note")); err != nil {
		return nil, err
	}
	return map[string]string{"deleted": r.PathValue("id")}, nil
}

func (s *Server) getRelease(r *http.Request) (any, error) {
	doc, err := s.manager().Document(r.Context(), r.PathValue("id"))
	if err != nil {
		return nil, err
	}
	return map[string]string{"id": r.PathValue("id"), "document": string(doc)}, nil
}

func (s *Server) publish(r *http.Request) (any, error) {
	var in struct {
		Release  string `json:"release,omitempty"`
		Document string `json:"document"`
		Note     string `json:"note,omitempty"`
		DryRun   bool   `json:"dry_run,omitempty"`
	}
	if err := decode(r, &in); err != nil {
		return nil, err
	}
	if _, err := config.Load([]byte(in.Document), "draft", 0, "console"); err != nil {
		return nil, &httpError{http.StatusUnprocessableEntity, err.Error()}
	}
	cur, _, err := s.manager().Current(r.Context())
	if err != nil {
		return nil, err
	}
	var old []byte
	if cur.Release != "" {
		if old, err = s.manager().Document(r.Context(), cur.Release); err != nil {
			return nil, err
		}
	}
	changes, err := release.Diff(old, []byte(in.Document))
	if err != nil {
		return nil, err
	}
	res := draftResult{Base: cur.Release, Diff: changes}
	if in.DryRun {
		return res, nil
	}
	id := in.Release
	if id == "" {
		id = release.NewReleaseID(time.Now(), "edit", "console")
	}
	a, err := s.manager().Publish(r.Context(), release.PublishInput{Release: id, Document: []byte(in.Document), By: userOf(r).Name, Note: in.Note})
	if err != nil {
		return nil, err
	}
	res.Release = a.Release
	return res, nil
}

func (s *Server) rollback(r *http.Request) (any, error) {
	var in struct {
		To   string `json:"to,omitempty"`
		Note string `json:"note,omitempty"`
	}
	if err := decode(r, &in); err != nil {
		return nil, err
	}
	return s.manager().Rollback(r.Context(), in.To, userOf(r).Name, in.Note)
}

func (s *Server) diff(r *http.Request) (any, error) {
	q := r.URL.Query()
	m := s.manager()
	load := func(id string) ([]byte, error) {
		if id == "" {
			cur, _, err := m.Current(r.Context())
			if err != nil || cur.Release == "" {
				return nil, err
			}
			id = cur.Release
		}
		return m.Document(r.Context(), id)
	}
	a, err := load(q.Get("from"))
	if err != nil {
		return nil, err
	}
	b, err := load(q.Get("to"))
	if err != nil {
		return nil, err
	}
	return release.Diff(a, b)
}
