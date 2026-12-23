package sources

import (
	"context"
	"fmt"
	"log/slog"
	"os"
	"regexp"
	"sort"
	"strings"
	"sync"

	"github.com/lotekrelay/nebu/pkg/events"
	v1 "github.com/lotekrelay/nebu/pkg/proto/nebu/v1"
	"github.com/lotekrelay/nebu/pkg/redact"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"
)

// Where source rows are kept
type Store interface {
	ListSources(ctx context.Context) ([]*v1.Source, error)
	PutSource(ctx context.Context, s *v1.Source) error
	DeleteSource(ctx context.Context, id string) (bool, error)
}

// Manages persisted sources and rebuilds the registry after changes. Added sources precede seeded
// defaults, ordered by creation time and provider kind respectively.
type Manager struct {
	Store    Store
	Events   *events.Bus
	Log      *slog.Logger
	Registry *Registry

	mu   sync.Mutex
	rows []*v1.Source
}

// Creates an empty manager. Transports cache clones and downloads under cacheDir.
func NewManager(store Store, bus *events.Bus, log *slog.Logger, cacheDir string) *Manager {
	if log == nil {
		log = slog.Default()
	}
	return &Manager{Store: store, Events: bus, Log: log, Registry: &Registry{CacheDir: cacheDir, byID: map[string]Source{}}}
}

// IDs must be valid store path segments.
var validID = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]{0,63}$`)

// Loads persisted sources, fills empty secrets from their variables, adds missing bootstrap and seeded entries, and builds the registry
func (m *Manager) Load(ctx context.Context, bootstrap []*v1.Source) error {
	rows, err := m.Store.ListSources(ctx)
	if err != nil {
		return err
	}
	have := map[string]bool{}
	for _, r := range rows {
		have[r.GetId()] = true
		dropped, seeded := dropRetired(r), seedSecrets(r)
		if len(dropped) == 0 && len(seeded) == 0 {
			continue
		}
		if err := m.Store.PutSource(ctx, r); err != nil {
			return err
		}
		if len(dropped) > 0 {
			m.Log.Info("source settings naming environment variables dropped", "id", r.GetId(), "settings", strings.Join(dropped, ","))
		}
		if len(seeded) > 0 {
			m.Log.Info("source secrets stored from the environment", "id", r.GetId(), "settings", strings.Join(seeded, ","))
		}
	}
	for _, cfg := range bootstrap {
		if have[strings.TrimSpace(cfg.GetId())] {
			continue
		}
		// Retain valid source definitions even when client initialization fails.
		row, err := m.prepare(cfg, false)
		if err != nil {
			return fmt.Errorf("config source %q: %w", cfg.GetId(), err)
		}
		if err := m.Store.PutSource(ctx, row); err != nil {
			return err
		}
		m.Log.Info("source created from config", "id", row.GetId(), "kind", row.GetKind())
		rows = append(rows, row)
		have[row.GetId()] = true
	}
	for _, seed := range Seeds() {
		if have[seed.GetId()] {
			continue
		}
		now := timestamppb.Now()
		seed.CreatedAt, seed.UpdatedAt = now, now
		seedSecrets(seed)
		if err := m.Store.PutSource(ctx, seed); err != nil {
			return err
		}
		rows = append(rows, seed)
		have[seed.GetId()] = true
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	m.rows = rows
	return m.rebuildLocked()
}

// Sorts the rows and rebuilds the registry from copies of them
func (m *Manager) rebuildLocked() error {
	sortRows(m.rows)
	cfgs := make([]*v1.Source, 0, len(m.rows))
	for _, r := range m.rows {
		cfgs = append(cfgs, clone(r))
	}
	return m.Registry.Reload(cfgs)
}

// Lists every source in fallback order, with secret fields omitted.
func (m *Manager) List() []*v1.Source {
	m.mu.Lock()
	defer m.mu.Unlock()
	out := make([]*v1.Source, 0, len(m.rows))
	for _, r := range m.rows {
		out = append(out, SanitizeSource(r, nil))
	}
	return out
}

// Returns one source by id, with secret fields omitted.
func (m *Manager) Get(id string) (*v1.Source, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if i := m.indexLocked(id); i >= 0 {
		return SanitizeSource(m.rows[i], nil), nil
	}
	return nil, unknownSource(id)
}

func (m *Manager) indexLocked(id string) int {
	for i, r := range m.rows {
		if r.GetId() == id {
			return i
		}
	}
	return -1
}

// Creates a source after checking that its provider accepts the settings
func (m *Manager) Create(ctx context.Context, in *v1.Source) (*v1.Source, error) {
	row, err := m.prepare(in, true)
	if err != nil {
		return nil, err
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.indexLocked(row.GetId()) >= 0 {
		return nil, fmt.Errorf("%w: source %q exists", ErrSource, row.GetId())
	}
	if err := m.Store.PutSource(ctx, row); err != nil {
		return nil, err
	}
	m.rows = append(m.rows, row)
	if err := m.rebuildLocked(); err != nil {
		return nil, err
	}
	m.publish(v1.EventAction_EVENT_ACTION_CREATED, row)
	return SanitizeSource(row, nil), nil
}

// Updates source name and settings, preserving ID, kind, origin, and untouched stored secrets.
func (m *Manager) Update(ctx context.Context, in *v1.Source) (*v1.Source, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	i := m.indexLocked(in.GetId())
	if i < 0 {
		return nil, unknownSource(in.GetId())
	}
	row := m.rows[i]
	if k := in.GetKind(); k != v1.SourceKind_SOURCE_KIND_UNSPECIFIED && k != row.GetKind() {
		return nil, fmt.Errorf("%w: the kind of %s is fixed, remove it and add a source of the new kind", ErrSource, row.GetId())
	}
	next := clone(row)
	next.Name = strings.TrimSpace(in.GetName())
	next.Config = trimConfig(in.GetConfig())
	next.SecretFieldsSet = nil
	preserveSourceSecrets(next, row, in.GetSecretFieldsSet())
	seedSecrets(next)
	next.UpdatedAt = timestamppb.Now()
	if err := m.Registry.Check(next); err != nil {
		return nil, err
	}
	if err := m.Store.PutSource(ctx, next); err != nil {
		return nil, err
	}
	m.rows[i] = next
	if err := m.rebuildLocked(); err != nil {
		return nil, err
	}
	m.publish(v1.EventAction_EVENT_ACTION_UPDATED, next)
	return SanitizeSource(next, nil), nil
}

func preserveSourceSecrets(next, existing *v1.Source, keptSecrets []string) {
	secretFields := map[string]bool{}
	urlFields := map[string]bool{}
	if cat, ok := catalogs[existing.GetKind()]; ok {
		for _, f := range cat.Fields() {
			switch f.GetType() {
			case v1.ConfigType_CONFIG_TYPE_SECRET:
				secretFields[f.GetName()] = true
			case v1.ConfigType_CONFIG_TYPE_URL:
				urlFields[f.GetName()] = true
			}
		}
	}
	for _, k := range keptSecrets {
		if k == "" || next.Config[k] != "" {
			continue
		}
		if !secretFields[k] && !redact.IsSecretKey(k) {
			continue
		}
		if old := existing.GetConfig()[k]; old != "" {
			next.Config[k] = old
		}
	}
	for k, v := range next.Config {
		old := existing.GetConfig()[k]
		if old == "" {
			continue
		}
		if v == redact.Placeholder {
			next.Config[k] = old
			continue
		}
		if (urlFields[k] || strings.HasSuffix(k, "endpoint") || strings.HasSuffix(k, "url")) && v == redact.URL(old) {
			next.Config[k] = old
			continue
		}
		if v == redact.String(old) {
			next.Config[k] = old
		}
	}
}

// Removes a source unless it is a seeded default.
func (m *Manager) Delete(ctx context.Context, id string) (*v1.Source, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	i := m.indexLocked(id)
	if i < 0 {
		return nil, unknownSource(id)
	}
	row := m.rows[i]
	if row.GetSeeded() {
		return nil, fmt.Errorf("%w: %s is a seeded default and stays, change its settings instead", ErrSource, id)
	}
	if _, err := m.Store.DeleteSource(ctx, id); err != nil {
		return nil, err
	}
	m.rows = append(m.rows[:i], m.rows[i+1:]...)
	if err := m.rebuildLocked(); err != nil {
		return nil, err
	}
	m.publish(v1.EventAction_EVENT_ACTION_DELETED, row)
	return SanitizeSource(row, nil), nil
}

// Publishes a sanitized source change
func (m *Manager) publish(action v1.EventAction, s *v1.Source) {
	if m.Events != nil {
		m.Events.Publish(v1.EventKind_EVENT_KIND_SOURCE, action, s.GetId(), SanitizeSource(s, nil))
	}
}

// Validates a new source and optionally builds its client.
func (m *Manager) prepare(in *v1.Source, build bool) (*v1.Source, error) {
	id := strings.TrimSpace(in.GetId())
	if !validID.MatchString(id) || strings.Contains(id, "..") {
		return nil, fmt.Errorf("%w: id %q must be letters, digits, dots, dashes, or underscores", ErrSource, in.GetId())
	}
	row := clone(in)
	row.Id = id
	row.Name = strings.TrimSpace(in.GetName())
	row.Config = trimConfig(in.GetConfig())
	row.SecretFieldsSet = nil
	seedSecrets(row)
	row.Seeded = false
	now := timestamppb.Now()
	row.CreatedAt, row.UpdatedAt = now, now
	check := m.Registry.Validate
	if build {
		check = m.Registry.Check
	}
	if err := check(row); err != nil {
		return nil, err
	}
	return row, nil
}

// Keeps the settings that carry a value, trimmed
func trimConfig(in map[string]string) map[string]string {
	out := map[string]string{}
	for k, v := range in {
		if k, v = strings.TrimSpace(k), strings.TrimSpace(v); k != "" && v != "" {
			out[k] = v
		}
	}
	return out
}

// Added sources first, oldest first, then seeded defaults in kind order
func sortRows(rows []*v1.Source) {
	sort.SliceStable(rows, func(i, j int) bool {
		a, b := rows[i], rows[j]
		if a.GetSeeded() != b.GetSeeded() {
			return !a.GetSeeded()
		}
		if a.GetSeeded() {
			if a.GetKind() != b.GetKind() {
				return a.GetKind() < b.GetKind()
			}
			return a.GetId() < b.GetId()
		}
		at, bt := a.GetCreatedAt().AsTime(), b.GetCreatedAt().AsTime()
		if !at.Equal(bt) {
			return at.Before(bt)
		}
		return a.GetId() < b.GetId()
	})
}

func clone(s *v1.Source) *v1.Source { return proto.Clone(s).(*v1.Source) }

// Stores the value its variable holds for every secret the row leaves empty, returning the names stored
func seedSecrets(row *v1.Source) []string {
	cat, ok := catalogs[row.GetKind()]
	if !ok {
		return nil
	}
	var names []string
	for _, f := range cat.Fields() {
		if f.GetEnv() == "" || row.GetConfig()[f.GetName()] != "" {
			continue
		}
		if v := strings.TrimSpace(os.Getenv(f.GetEnv())); v != "" {
			if row.Config == nil {
				row.Config = map[string]string{}
			}
			row.Config[f.GetName()] = v
			names = append(names, f.GetName())
		}
	}
	return names
}

// Removes the settings that once named environment variables from a stored row, returning their names
func dropRetired(row *v1.Source) []string {
	var names []string
	for k := range row.GetConfig() {
		if strings.HasSuffix(k, "token_env") || strings.HasSuffix(k, "username_env") {
			delete(row.Config, k)
			names = append(names, k)
		}
	}
	sort.Strings(names)
	return names
}
