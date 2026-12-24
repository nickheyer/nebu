package custom

import (
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/lotekrelay/nebu/pkg/events"
	v1 "github.com/lotekrelay/nebu/pkg/proto/nebu/v1"
	"github.com/lotekrelay/nebu/pkg/redact"
	"github.com/lotekrelay/nebu/pkg/runtimes"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"
)

const (
	specFileName      = "runtime.yaml"
	specAltFileName   = "runtime.yml"
	defaultPollEvery  = time.Second
	defaultMaxUpload  = 256 << 20
	condValid         = "Valid"
	reasonValid       = "Valid"
	reasonInvalidSpec = "InvalidSpec"
	reasonBuiltIn     = "BuiltInConflict"
)

var (
	// ErrUnknownCustomRuntime is returned when a custom runtime ID is not found.
	ErrUnknownCustomRuntime = errors.New("unknown custom runtime")
	// ErrReadOnly is returned when modifying a runtime loaded from a read-only watch directory.
	ErrReadOnly = errors.New("custom runtime is read-only")
	// ErrInvalid is returned when a custom runtime specification or request fails validation.
	ErrInvalid = errors.New("invalid custom runtime")
	// ErrInUse is returned when deleting a custom runtime still referenced by a slot or live instance.
	ErrInUse = errors.New("custom runtime is in use")
)

// Manager loads, watches, validates, persists, and syncs custom runtime definitions into
// the runtime registry and event bus.
type Manager struct {
	// Primary writable drop-in directory (e.g. <data_dir>/custom).
	Dir string
	// Additional writable watched directories.
	WatchDirs []string
	// Additional read-only watched directories (e.g. GitOps mounts).
	ReadOnlyDirs []string
	// Persistent per-slot state root (e.g. <data_dir>/state).
	StateDir string
	// Maximum uploaded file size in bytes (default 256 MiB).
	MaxFileBytes uint64
	// Poll interval for drop-in directory watching (default 1s).
	PollInterval time.Duration

	Runtimes *runtimes.Registry
	Events   *events.Bus
	Log      *slog.Logger
	// Optional callback reporting slots or instances still referencing a custom runtime ID.
	InUse func(runtimeID string) []string

	mu      sync.RWMutex
	entries map[string]*entry
}

type entry struct {
	rec  *v1.CustomRuntime
	hash string
	gen  uint64
}

type watchRoot struct {
	dir      string
	readOnly bool
	primary  bool
}

// Load performs an initial scan of all configured custom runtime directories and registers
// valid definitions in Runtimes.
func (m *Manager) Load(_ context.Context) error {
	if m.Dir != "" {
		if err := os.MkdirAll(m.Dir, 0o755); err != nil {
			return fmt.Errorf("custom dir %s: %w", m.Dir, err)
		}
	}
	if m.StateDir != "" {
		if err := os.MkdirAll(m.StateDir, 0o755); err != nil {
			return fmt.Errorf("state dir %s: %w", m.StateDir, err)
		}
	}
	m.sync(false)
	return nil
}

// Run polls watched directories until ctx is cancelled, live-updating custom runtimes on changes.
func (m *Manager) Run(ctx context.Context) {
	every := m.PollInterval
	if every <= 0 {
		every = defaultPollEvery
	}
	tick := time.NewTicker(every)
	defer tick.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-tick.C:
			m.sync(true)
		}
	}
}

// WatchDirsList returns every additional watched directory (writable and read-only).
func (m *Manager) WatchDirsList() []string {
	out := make([]string, 0, len(m.WatchDirs)+len(m.ReadOnlyDirs))
	out = append(out, m.WatchDirs...)
	out = append(out, m.ReadOnlyDirs...)
	return out
}

// List returns all discovered custom runtimes sorted by ID.
func (m *Manager) List() []*v1.CustomRuntime {
	m.mu.RLock()
	defer m.mu.RUnlock()
	out := make([]*v1.CustomRuntime, 0, len(m.entries))
	for _, e := range m.entries {
		out = append(out, proto.Clone(e.rec).(*v1.CustomRuntime))
	}
	sort.Slice(out, func(i, j int) bool { return out[i].GetId() < out[j].GetId() })
	return out
}

// Get returns one custom runtime definition by ID.
func (m *Manager) Get(id string) (*v1.CustomRuntime, error) {
	m.mu.RLock()
	e, ok := m.entries[id]
	m.mu.RUnlock()
	if !ok {
		return nil, fmt.Errorf("%w %q", ErrUnknownCustomRuntime, id)
	}
	rec := proto.Clone(e.rec).(*v1.CustomRuntime)
	if rec.GetBundleDir() != "" {
		if files, err := listDirFiles(rec.GetBundleDir(), ""); err == nil {
			rec.Files = files
		}
	}
	return rec, nil
}

// Put validates and writes a custom runtime spec (or raw YAML) into <Dir>/<id>/runtime.yaml
// and refreshes the runtime registry immediately.
func (m *Manager) Put(_ context.Context, req *v1.PutCustomRuntimeRequest) (*v1.CustomRuntime, error) {
	if m.Dir == "" {
		return nil, fmt.Errorf("%w: custom directory is not configured", ErrInvalid)
	}
	spec, rawYAML, err := m.decodeInput(req.GetSpec(), req.GetRawYaml(), req.GetId())
	if err != nil {
		return nil, err
	}
	id := strings.TrimSpace(spec.GetId())
	if m.Runtimes != nil && m.Runtimes.IsBuiltIn(id) {
		return nil, fmt.Errorf("%w: runtime id %q is reserved by a built-in runtime", ErrInvalid, id)
	}
	if errs, _ := runtimes.ValidateCustomSpec(spec); len(errs) > 0 {
		return nil, fmt.Errorf("%w: %s", ErrInvalid, strings.Join(errs, "; "))
	}

	m.mu.RLock()
	existing := m.entries[id]
	m.mu.RUnlock()
	if existing != nil && existing.rec.GetReadOnly() {
		return nil, fmt.Errorf("%w: %s is loaded from read-only directory %s", ErrReadOnly, id, existing.rec.GetSpecPath())
	}

	targetPath := filepath.Join(m.Dir, id, specFileName)
	if existing != nil && existing.rec.GetSpecPath() != "" && !existing.rec.GetReadOnly() {
		targetPath = existing.rec.GetSpecPath()
	}
	if err := os.MkdirAll(filepath.Dir(targetPath), 0o755); err != nil {
		return nil, err
	}
	tmp, err := os.CreateTemp(filepath.Dir(targetPath), ".runtime-*.yaml")
	if err != nil {
		return nil, err
	}
	tmpName := tmp.Name()
	if _, err := tmp.Write([]byte(rawYAML)); err != nil {
		tmp.Close()
		_ = os.Remove(tmpName)
		return nil, err
	}
	if err := tmp.Close(); err != nil {
		_ = os.Remove(tmpName)
		return nil, err
	}
	if err := os.Rename(tmpName, targetPath); err != nil {
		_ = os.Remove(tmpName)
		return nil, err
	}
	m.sync(true)
	return m.Get(id)
}

// Delete removes a writable custom runtime and its bundle directory.
func (m *Manager) Delete(_ context.Context, id string, force bool) (*v1.CustomRuntime, error) {
	id = strings.TrimSpace(id)
	m.mu.RLock()
	e, ok := m.entries[id]
	m.mu.RUnlock()
	if !ok {
		return nil, fmt.Errorf("%w %q", ErrUnknownCustomRuntime, id)
	}
	if e.rec.GetReadOnly() {
		return nil, fmt.Errorf("%w: %s is loaded from read-only directory %s", ErrReadOnly, id, e.rec.GetSpecPath())
	}
	if !force && m.InUse != nil {
		if users := m.InUse(id); len(users) > 0 {
			return nil, fmt.Errorf("%w: %s is referenced by %s (pass force to remove anyway)", ErrInUse, id, strings.Join(users, ", "))
		}
	}
	rec := proto.Clone(e.rec).(*v1.CustomRuntime)
	specPath := rec.GetSpecPath()
	bundleDir := rec.GetBundleDir()
	// Remove the bundle directory when the spec lives inside <root>/<id>/runtime.yaml;
	// remove only the spec file when it is a standalone <root>/<id>.yaml.
	if bundleDir != "" && filepath.Base(bundleDir) == id && filepath.Dir(specPath) == bundleDir {
		if err := os.RemoveAll(bundleDir); err != nil {
			return nil, err
		}
	} else if specPath != "" {
		if err := os.Remove(specPath); err != nil && !errors.Is(err, fs.ErrNotExist) {
			return nil, err
		}
	}
	m.sync(true)
	return rec, nil
}

// Preview validates a custom runtime spec and renders a dry-run command, env, and ports preview.
func (m *Manager) Preview(_ context.Context, req *v1.PreviewCustomRuntimeRequest) (*v1.PreviewCustomRuntimeResponse, error) {
	spec, _, err := m.decodeInput(req.GetSpec(), req.GetRawYaml(), "")
	if err != nil {
		return &v1.PreviewCustomRuntimeResponse{Valid: false, Errors: []string{err.Error()}}, nil
	}
	errs, warnings := runtimes.ValidateCustomSpec(spec)
	if m.Runtimes != nil && m.Runtimes.IsBuiltIn(spec.GetId()) {
		errs = append(errs, fmt.Sprintf("id %q is reserved by a built-in runtime", spec.GetId()))
	}
	if len(errs) > 0 {
		return &v1.PreviewCustomRuntimeResponse{Valid: false, Errors: errs, Warnings: warnings, Resolved: spec}, nil
	}
	bundleDir := filepath.Join(m.Dir, spec.GetId())
	rt, err := runtimes.NewCustomSpecRuntime(spec, bundleDir)
	if err != nil {
		return &v1.PreviewCustomRuntimeResponse{Valid: false, Errors: []string{err.Error()}, Warnings: warnings, Resolved: spec}, nil
	}
	params, err := runtimes.Resolve(rt, req.GetParams())
	if err != nil {
		return &v1.PreviewCustomRuntimeResponse{Valid: false, Errors: []string{err.Error()}, Warnings: warnings, Resolved: spec}, nil
	}
	samplePorts := make(map[string]int, len(spec.GetPorts()))
	portOut := make(map[string]uint32, len(spec.GetPorts()))
	next := 18080
	for _, p := range spec.GetPorts() {
		pnum := int(p.GetPort())
		if pnum == 0 {
			pnum = next
			next++
		}
		samplePorts[p.GetName()] = pnum
		portOut[p.GetName()] = uint32(pnum)
	}
	slotName := cmp.Or(strings.TrimSpace(req.GetSlotName()), spec.GetId())
	in := runtimes.Launch{
		Name:       slotName,
		Params:     params,
		Host:       "127.0.0.1",
		Port:       18080,
		BundleDir:  bundleDir,
		StateDir:   m.SlotStateDir(slotName),
		CacheDir:   filepath.Join(m.StateDir, slotName, "cache"),
		TmpDir:     filepath.Join(m.StateDir, slotName, "tmp"),
		Ports:      samplePorts,
		Artifacts:  map[string]string{"weights_dir": "/path/to/model", "weights": "/path/to/model/weights"},
		Install:    runtimes.Install{Path: "/path/to/binary", Dir: bundleDir},
		InstanceID: "preview",
	}
	cmd, err := rt.Launch(in)
	if err != nil {
		return &v1.PreviewCustomRuntimeResponse{Valid: false, Errors: []string{err.Error()}, Warnings: warnings, Resolved: spec}, nil
	}
	if extra := strings.TrimSpace(req.GetArgs()); extra != "" {
		if err := runtimes.Extend(in, cmd, extra); err != nil {
			return &v1.PreviewCustomRuntimeResponse{Valid: false, Errors: []string{err.Error()}, Warnings: warnings, Resolved: spec}, nil
		}
	}
	var prepArgs []string
	var prepEnv map[string]string
	if runtimes.EffectiveCustomPrepare(spec) != nil {
		prepCmd, _, err := runtimes.RenderCustomPrepare(spec, rt.Params(), bundleDir, in)
		if err != nil {
			return &v1.PreviewCustomRuntimeResponse{Valid: false, Errors: []string{err.Error()}, Warnings: warnings, Resolved: spec}, nil
		}
		if prepCmd != nil {
			prepArgs = redact.Args(append([]string{prepCmd.Command}, prepCmd.Args...))
			prepEnv = redact.Env(prepCmd.Env)
		}
	}
	return &v1.PreviewCustomRuntimeResponse{
		Valid:          true,
		Warnings:       warnings,
		Command:        redact.Args(append([]string{cmd.Command}, cmd.Args...)),
		Env:            redact.Env(cmd.Env),
		Ports:          portOut,
		Resolved:       spec,
		PrepareCommand: prepArgs,
		PrepareEnv:     prepEnv,
	}, nil
}

// SlotStateDir returns the persistent writable workspace directory for a slot or standalone instance.
func (m *Manager) SlotStateDir(slotOrInstance string) string {
	safe := sanitizePathSegment(slotOrInstance)
	if m.StateDir == "" {
		return ""
	}
	return filepath.Join(m.StateDir, safe)
}

// RuntimeBundleDir returns the bundle directory for runtimeID, creating it under Dir when empty.
func (m *Manager) RuntimeBundleDir(runtimeID string) (string, bool, error) {
	m.mu.RLock()
	e, ok := m.entries[runtimeID]
	m.mu.RUnlock()
	if ok {
		return e.rec.GetBundleDir(), e.rec.GetReadOnly(), nil
	}
	if !runtimes.CustomIDPattern.MatchString(runtimeID) {
		return "", false, fmt.Errorf("%w: invalid runtime id %q", ErrInvalid, runtimeID)
	}
	return "", false, fmt.Errorf("%w %q", ErrUnknownCustomRuntime, runtimeID)
}

// ListRuntimeFiles lists files inside a custom runtime's bundle directory.
func (m *Manager) ListRuntimeFiles(runtimeID, prefix string) (string, []*v1.CustomRuntimeFile, error) {
	dir, _, err := m.RuntimeBundleDir(runtimeID)
	if err != nil {
		return "", nil, err
	}
	files, err := listDirFiles(dir, prefix)
	return dir, files, err
}

// ReadRuntimeFile reads a file from a custom runtime's bundle directory.
func (m *Manager) ReadRuntimeFile(runtimeID, rel string, maxBytes uint64) (string, []byte, uint64, bool, bool, error) {
	dir, _, err := m.RuntimeBundleDir(runtimeID)
	if err != nil {
		return "", nil, 0, false, false, err
	}
	return readJailedFile(dir, rel, maxBytes)
}

// PutRuntimeFile writes a file into a writable custom runtime's bundle directory.
func (m *Manager) PutRuntimeFile(runtimeID, rel string, data []byte, executable bool) (*v1.CustomRuntimeFile, error) {
	dir, ro, err := m.RuntimeBundleDir(runtimeID)
	if err != nil {
		return nil, err
	}
	if ro {
		return nil, fmt.Errorf("%w: %s bundle directory is read-only", ErrReadOnly, runtimeID)
	}
	f, err := writeJailedFile(dir, rel, data, executable, m.maxFileBytes())
	if err != nil {
		return nil, err
	}
	if f.GetPath() == specFileName || f.GetPath() == specAltFileName {
		m.sync(true)
	}
	return f, nil
}

// DeleteRuntimeFile deletes a file from a writable custom runtime's bundle directory.
func (m *Manager) DeleteRuntimeFile(runtimeID, rel string) (string, error) {
	dir, ro, err := m.RuntimeBundleDir(runtimeID)
	if err != nil {
		return "", err
	}
	if ro {
		return "", fmt.Errorf("%w: %s bundle directory is read-only", ErrReadOnly, runtimeID)
	}
	clean, err := deleteJailedFile(dir, rel)
	if err != nil {
		return "", err
	}
	if clean == specFileName || clean == specAltFileName {
		m.sync(true)
	}
	return clean, nil
}

// ListSlotFiles lists files inside a slot's persistent workspace directory.
func (m *Manager) ListSlotFiles(slotKey, prefix string) (string, []*v1.CustomRuntimeFile, error) {
	dir := m.SlotStateDir(slotKey)
	if dir == "" {
		return "", nil, fmt.Errorf("%w: state directory is not configured", ErrInvalid)
	}
	files, err := listDirFiles(dir, prefix)
	return dir, files, err
}

// ReadSlotFile reads a file from a slot's persistent workspace directory.
func (m *Manager) ReadSlotFile(slotKey, rel string, maxBytes uint64) (string, []byte, uint64, bool, bool, error) {
	dir := m.SlotStateDir(slotKey)
	if dir == "" {
		return "", nil, 0, false, false, fmt.Errorf("%w: state directory is not configured", ErrInvalid)
	}
	return readJailedFile(dir, rel, maxBytes)
}

// PutSlotFile writes a file into a slot's persistent workspace directory.
func (m *Manager) PutSlotFile(slotKey, rel string, data []byte, executable bool) (*v1.CustomRuntimeFile, error) {
	dir := m.SlotStateDir(slotKey)
	if dir == "" {
		return nil, fmt.Errorf("%w: state directory is not configured", ErrInvalid)
	}
	return writeJailedFile(dir, rel, data, executable, m.maxFileBytes())
}

// DeleteSlotFile removes a file from a slot's persistent workspace directory.
func (m *Manager) DeleteSlotFile(slotKey, rel string) (string, error) {
	dir := m.SlotStateDir(slotKey)
	if dir == "" {
		return "", fmt.Errorf("%w: state directory is not configured", ErrInvalid)
	}
	return deleteJailedFile(dir, rel)
}

func (m *Manager) maxFileBytes() uint64 {
	if m.MaxFileBytes > 0 {
		return m.MaxFileBytes
	}
	return defaultMaxUpload
}

func (m *Manager) decodeInput(spec *v1.CustomRuntimeSpec, rawYAML, idOverride string) (*v1.CustomRuntimeSpec, string, error) {
	if strings.TrimSpace(rawYAML) != "" {
		parsed, err := ParseYAML([]byte(rawYAML))
		if err != nil {
			return nil, "", fmt.Errorf("%w: %v", ErrInvalid, err)
		}
		if parsed.GetId() == "" && strings.TrimSpace(idOverride) != "" {
			parsed.Id = strings.TrimSpace(idOverride)
		}
		return parsed, rawYAML, nil
	}
	if spec == nil {
		return nil, "", fmt.Errorf("%w: provide either spec or raw_yaml", ErrInvalid)
	}
	cloned := proto.Clone(spec).(*v1.CustomRuntimeSpec)
	if cloned.GetId() == "" && strings.TrimSpace(idOverride) != "" {
		cloned.Id = strings.TrimSpace(idOverride)
	}
	encoded, err := MarshalYAML(cloned)
	if err != nil {
		return nil, "", fmt.Errorf("%w: %v", ErrInvalid, err)
	}
	return cloned, string(encoded), nil
}

func (m *Manager) roots() []watchRoot {
	var out []watchRoot
	seen := map[string]bool{}
	add := func(dir string, readOnly, primary bool) {
		dir = strings.TrimSpace(dir)
		if dir == "" {
			return
		}
		abs, err := filepath.Abs(dir)
		if err != nil || seen[abs] {
			return
		}
		seen[abs] = true
		out = append(out, watchRoot{dir: abs, readOnly: readOnly, primary: primary})
	}
	add(m.Dir, false, true)
	for _, d := range m.WatchDirs {
		add(d, false, false)
	}
	for _, d := range m.ReadOnlyDirs {
		add(d, true, false)
	}
	return out
}

type discoveredSpec struct {
	id        string
	specPath  string
	bundleDir string
	readOnly  bool
	raw       []byte
	modTime   time.Time
	hash      string
}

func (m *Manager) scan() map[string]discoveredSpec {
	found := map[string]discoveredSpec{}
	for _, r := range m.roots() {
		entries, err := os.ReadDir(r.dir)
		if err != nil {
			continue
		}
		for _, de := range entries {
			name := de.Name()
			if strings.HasPrefix(name, ".") || strings.HasSuffix(name, ".tmp") || strings.HasSuffix(name, "~") {
				continue
			}
			full := filepath.Join(r.dir, name)
			var specPath, bundleDir, fallbackID string
			if de.IsDir() {
				fallbackID = name
				bundleDir = full
				for _, cand := range []string{specFileName, specAltFileName} {
					p := filepath.Join(full, cand)
					if st, err := os.Stat(p); err == nil && !st.IsDir() {
						specPath = p
						break
					}
				}
				if specPath == "" {
					continue
				}
			} else {
				ext := strings.ToLower(filepath.Ext(name))
				if ext != ".yaml" && ext != ".yml" {
					continue
				}
				fallbackID = strings.TrimSuffix(name, filepath.Ext(name))
				specPath = full
				bundleDir = r.dir
			}
			raw, err := os.ReadFile(specPath)
			if err != nil {
				continue
			}
			st, err := os.Stat(specPath)
			if err != nil {
				continue
			}
			id := fallbackID
			if parsed, err := ParseYAML(raw); err == nil && strings.TrimSpace(parsed.GetId()) != "" {
				id = strings.TrimSpace(parsed.GetId())
			}
			if _, exists := found[id]; exists {
				continue
			}
			sum := sha256.Sum256(raw)
			found[id] = discoveredSpec{
				id:        id,
				specPath:  specPath,
				bundleDir: bundleDir,
				readOnly:  r.readOnly,
				raw:       raw,
				modTime:   st.ModTime(),
				hash:      hex.EncodeToString(sum[:]) + "|" + specPath,
			}
		}
	}
	return found
}

func (m *Manager) sync(publish bool) {
	found := m.scan()
	m.mu.Lock()
	if m.entries == nil {
		m.entries = map[string]*entry{}
	}
	var eventsToSend []struct {
		action v1.EventAction
		rec    *v1.CustomRuntime
	}

	// Remove vanished entries.
	for id, old := range m.entries {
		if _, ok := found[id]; ok {
			continue
		}
		delete(m.entries, id)
		if m.Runtimes != nil {
			m.Runtimes.DeleteCustom(id)
		}
		eventsToSend = append(eventsToSend, struct {
			action v1.EventAction
			rec    *v1.CustomRuntime
		}{action: v1.EventAction_EVENT_ACTION_DELETED, rec: proto.Clone(old.rec).(*v1.CustomRuntime)})
	}

	// Add or update discovered entries.
	for _, id := range sortedDiscoveredIDs(found) {
		d := found[id]
		old, existed := m.entries[id]
		if existed && old.hash == d.hash {
			continue
		}
		gen := uint64(1)
		createdAt := timestamppb.New(d.modTime)
		if existed {
			gen = old.gen + 1
			if old.rec.GetMeta().GetCreatedAt() != nil {
				createdAt = old.rec.GetMeta().GetCreatedAt()
			}
		}
		rec, rt := m.buildRecord(d, gen, createdAt)
		m.entries[id] = &entry{rec: rec, hash: d.hash, gen: gen}
		if m.Runtimes != nil {
			if rt != nil {
				if err := m.Runtimes.SetCustom(rt); err != nil {
					rec.Valid = false
					rec.Error = err.Error()
					rec.Conditions = []*v1.Condition{{
						Type:               condValid,
						Status:             v1.ConditionStatus_CONDITION_STATUS_FALSE,
						Reason:             reasonBuiltIn,
						Message:            err.Error(),
						ObservedGeneration: gen,
						LastTransitionTime: timestamppb.Now(),
					}}
				}
			} else {
				m.Runtimes.DeleteCustom(id)
			}
		}
		action := v1.EventAction_EVENT_ACTION_CREATED
		if existed {
			action = v1.EventAction_EVENT_ACTION_UPDATED
		}
		eventsToSend = append(eventsToSend, struct {
			action v1.EventAction
			rec    *v1.CustomRuntime
		}{action: action, rec: proto.Clone(rec).(*v1.CustomRuntime)})
	}
	m.mu.Unlock()

	for _, ev := range eventsToSend {
		if m.Log != nil {
			if !ev.rec.GetValid() && ev.action != v1.EventAction_EVENT_ACTION_DELETED {
				m.Log.Warn("custom runtime invalid", "id", ev.rec.GetId(), "path", ev.rec.GetSpecPath(), "err", ev.rec.GetError())
			} else {
				m.Log.Info("custom runtime synced", "id", ev.rec.GetId(), "action", ev.action.String(), "path", ev.rec.GetSpecPath())
			}
		}
		if publish && m.Events != nil {
			m.Events.Publish(v1.EventKind_EVENT_KIND_CUSTOM_RUNTIME, ev.action, ev.rec.GetId(), ev.rec)
		}
	}
}

func (m *Manager) buildRecord(d discoveredSpec, gen uint64, createdAt *timestamppb.Timestamp) (*v1.CustomRuntime, runtimes.Runtime) {
	now := timestamppb.Now()
	rec := &v1.CustomRuntime{
		Id:                 d.id,
		RawYaml:            string(d.raw),
		Origin:             "file",
		BundleDir:          d.bundleDir,
		SpecPath:           d.specPath,
		ReadOnly:           d.readOnly,
		ObservedGeneration: gen,
		Meta: &v1.ObjectMeta{
			Generation: gen,
			CreatedAt:  createdAt,
			UpdatedAt:  timestamppb.New(d.modTime),
		},
	}
	spec, err := ParseYAML(d.raw)
	if err != nil {
		rec.Valid = false
		rec.Error = err.Error()
		rec.Conditions = []*v1.Condition{{
			Type:               condValid,
			Status:             v1.ConditionStatus_CONDITION_STATUS_FALSE,
			Reason:             reasonInvalidSpec,
			Message:            err.Error(),
			ObservedGeneration: gen,
			LastTransitionTime: now,
		}}
		return rec, nil
	}
	if strings.TrimSpace(spec.GetId()) == "" {
		spec.Id = d.id
	}
	rec.Spec = spec
	rt, err := runtimes.NewCustomSpecRuntime(spec, d.bundleDir)
	if err != nil {
		rec.Valid = false
		rec.Error = err.Error()
		rec.Conditions = []*v1.Condition{{
			Type:               condValid,
			Status:             v1.ConditionStatus_CONDITION_STATUS_FALSE,
			Reason:             reasonInvalidSpec,
			Message:            err.Error(),
			ObservedGeneration: gen,
			LastTransitionTime: now,
		}}
		return rec, nil
	}
	rec.Valid = true
	rec.Conditions = []*v1.Condition{{
		Type:               condValid,
		Status:             v1.ConditionStatus_CONDITION_STATUS_TRUE,
		Reason:             reasonValid,
		ObservedGeneration: gen,
		LastTransitionTime: now,
	}}
	return rec, rt
}

func sortedDiscoveredIDs(m map[string]discoveredSpec) []string {
	ids := make([]string, 0, len(m))
	for id := range m {
		ids = append(ids, id)
	}
	slices.Sort(ids)
	return ids
}

func sanitizePathSegment(s string) string {
	s = strings.TrimSpace(s)
	var b strings.Builder
	for _, r := range s {
		switch {
		case (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') || r == '-' || r == '_' || r == '.':
			b.WriteRune(r)
		default:
			b.WriteByte('_')
		}
	}
	out := strings.Trim(b.String(), ".")
	if out == "" {
		return "default"
	}
	return out
}
