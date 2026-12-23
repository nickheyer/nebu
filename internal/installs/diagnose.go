package installs

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/lotekrelay/nebu/pkg/proc"
	v1 "github.com/lotekrelay/nebu/pkg/proto/nebu/v1"
	"github.com/lotekrelay/nebu/pkg/redact"
	"github.com/lotekrelay/nebu/pkg/runtimes"
)

const (
	diagnoseTimeout        = 20 * time.Second
	diagnoseMaxOutputBytes = 256 << 10
)

// InspectInstall runs a read-only allowlisted diagnostic query against an installed runtime binary
// or returns persisted capabilities without launching a model or benchmark.
func (m *Manager) InspectInstall(ctx context.Context, req *v1.InspectInstallRequest) (*v1.InspectInstallResponse, error) {
	if req == nil {
		return nil, fmt.Errorf("%w: request is nil", runtimes.ErrParam)
	}
	in, err := m.resolveInspectInstall(ctx, req.GetInstallId(), req.GetRuntimeId())
	if err != nil {
		return nil, err
	}
	rt, err := m.Runtimes.Get(in.GetRuntimeId())
	if err != nil {
		return nil, err
	}

	targets := runtimes.DiagnosticsFor(rt)
	if len(targets) == 0 {
		return nil, fmt.Errorf("%w: runtime %s exposes no diagnostic targets", runtimes.ErrParam, rt.ID())
	}

	available := make([]*v1.DiagnosticTargetInfo, 0, len(targets))
	targetNames := make([]string, 0, len(targets))
	for _, t := range targets {
		targetNames = append(targetNames, t.Name)
		bin, ok := resolvedTargetForListing(in, t)
		queries := make([]*v1.DiagnosticQueryInfo, 0, len(t.Queries)+1)
		queries = append(queries, &v1.DiagnosticQueryInfo{
			Name:        runtimes.QueryCapabilities,
			Description: "Return persisted install facts and available diagnostic targets without running a subprocess",
		})
		for _, q := range t.Queries {
			queries = append(queries, &v1.DiagnosticQueryInfo{
				Name:        q.Name,
				Args:        slices.Clone(q.Args),
				Description: q.Description,
			})
		}
		info := &v1.DiagnosticTargetInfo{
			Name:        t.Name,
			Description: t.Description,
			Available:   ok,
			Queries:     queries,
		}
		if ok {
			info.Binary = bin
		}
		available = append(available, info)
	}

	targetName := normalizeDiagName(req.GetTarget())
	if targetName == "" {
		targetName = targets[0].Name
	}
	var selectedTarget *runtimes.DiagnosticTarget
	for i := range targets {
		if normalizeDiagName(targets[i].Name) == targetName {
			selectedTarget = &targets[i]
			break
		}
	}
	if selectedTarget == nil {
		return nil, fmt.Errorf("%w: unsupported diagnostic target %q for runtime %s (supported: %s)",
			runtimes.ErrParam, req.GetTarget(), rt.ID(), strings.Join(targetNames, ", "))
	}

	queryName := normalizeDiagName(req.GetQuery())
	if queryName == "" {
		queryName = runtimes.QueryCapabilities
	}

	resp := &v1.InspectInstallResponse{
		InstallId:        in.GetId(),
		RuntimeId:        in.GetRuntimeId(),
		Target:           selectedTarget.Name,
		Query:            queryName,
		Facts:            redact.Params(in.GetFacts()),
		AvailableTargets: available,
	}

	if queryName == runtimes.QueryCapabilities {
		if bin, ok := resolvedTargetForListing(in, *selectedTarget); ok {
			resp.Binary = bin
		}
		if selectedTarget.Name == "bench" {
			if rawCaps := strings.TrimSpace(in.GetFacts()[runtimes.FactBenchCaps]); rawCaps != "" {
				if caps, err := runtimes.DecodeBenchCapabilities(rawCaps); err == nil && caps != nil {
					if formatted, err := json.MarshalIndent(caps, "", "  "); err == nil {
						resp.Stdout = redact.String(string(formatted))
						resp.StdoutBytes = uint64(len(resp.Stdout))
					}
				}
			}
		}
		return resp, nil
	}

	var selectedQuery *runtimes.DiagnosticQuery
	validQueries := make([]string, 0, len(selectedTarget.Queries)+1)
	validQueries = append(validQueries, runtimes.QueryCapabilities)
	for i := range selectedTarget.Queries {
		validQueries = append(validQueries, selectedTarget.Queries[i].Name)
		if normalizeDiagName(selectedTarget.Queries[i].Name) == queryName {
			selectedQuery = &selectedTarget.Queries[i]
		}
	}
	if selectedQuery == nil {
		return nil, fmt.Errorf("%w: unsupported diagnostic query %q for target %s on runtime %s (supported: %s)",
			runtimes.ErrParam, req.GetQuery(), selectedTarget.Name, rt.ID(), strings.Join(validQueries, ", "))
	}
	resp.Query = selectedQuery.Name

	bin, err := resolveDiagnosticBinary(in, *selectedTarget)
	if err != nil {
		return nil, err
	}

	timeout := selectedQuery.Timeout
	if timeout <= 0 {
		timeout = diagnoseTimeout
	}
	dctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	cmd := exec.CommandContext(dctx, bin, selectedQuery.Args...)
	cmd.Dir = cmp.Or(in.GetDir(), filepath.Dir(bin))
	env := proc.WithLibraryDir(proc.Environ(), in.GetDir())
	cmd.Env = proc.WithLibraryDir(env, filepath.Dir(bin))

	stdout := &limitedBuffer{limit: diagnoseMaxOutputBytes}
	stderr := &limitedBuffer{limit: diagnoseMaxOutputBytes}
	cmd.Stdout = stdout
	cmd.Stderr = stderr

	started := time.Now()
	runErr := proc.Run(cmd)
	resp.DurationMs = uint64(time.Since(started).Milliseconds())

	var exitCode int32
	if runErr != nil {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		if errors.Is(dctx.Err(), context.DeadlineExceeded) {
			return nil, dctx.Err()
		}
		var exitErr *exec.ExitError
		if !errors.As(runErr, &exitErr) {
			return nil, fmt.Errorf("run diagnostic %s %s: %w", selectedTarget.Name, selectedQuery.Name, runErr)
		}
		exitCode = int32(exitErr.ExitCode())
	}

	resp.Binary = bin
	resp.Command = append([]string{bin}, selectedQuery.Args...)
	resp.ExitCode = exitCode
	resp.Stdout = redact.String(stdout.text())
	resp.Stderr = redact.String(stderr.text())
	resp.StdoutTruncated = stdout.truncated
	resp.StderrTruncated = stderr.truncated
	resp.StdoutBytes = stdout.total
	resp.StderrBytes = stderr.total
	return resp, nil
}

// WithinArtifactDir reports whether target resolves inside the install's artifact directory.
// It fails closed if target or any symlink along it cannot be resolved.
func WithinArtifactDir(in *v1.Install, target string) bool {
	roots, cand, ok := artifactContainmentCheck(in, target)
	if !ok {
		return false
	}
	real, err := filepath.EvalSymlinks(cand)
	if err != nil {
		return false
	}
	return pathInsideAny(filepath.Clean(real), roots)
}

func artifactContainmentCheck(in *v1.Install, target string) (roots []string, cand string, ok bool) {
	if in == nil || strings.TrimSpace(target) == "" {
		return nil, "", false
	}
	addRoot := func(d string) {
		d = strings.TrimSpace(d)
		if d == "" {
			return
		}
		if abs, err := filepath.Abs(d); err == nil {
			d = abs
		}
		d = filepath.Clean(d)
		if !slices.Contains(roots, d) {
			roots = append(roots, d)
		}
		if real, err := filepath.EvalSymlinks(d); err == nil {
			real = filepath.Clean(real)
			if !slices.Contains(roots, real) {
				roots = append(roots, real)
			}
		}
	}
	addRoot(in.GetDir())
	if strings.TrimSpace(in.GetPath()) != "" {
		addRoot(filepath.Dir(in.GetPath()))
	}
	if len(roots) == 0 {
		return nil, "", false
	}

	cand = strings.TrimSpace(target)
	if abs, err := filepath.Abs(cand); err == nil {
		cand = abs
	}
	cand = filepath.Clean(cand)
	if !pathInsideAny(cand, roots) {
		return nil, "", false
	}
	return roots, cand, true
}

// allowedManagedBinary reports whether target is permitted to run for a managed install.
// In addition to files strictly inside the artifact directory, it allows Python virtualenv
// interpreters whose pyvenv.cfg lives inside the artifact directory and whose symlink resolves
// to a python executable.
func allowedManagedBinary(in *v1.Install, target string) bool {
	if WithinArtifactDir(in, target) {
		return true
	}
	return isVenvInterpreter(in, target)
}

func isVenvInterpreter(in *v1.Install, target string) bool {
	_, cand, ok := artifactContainmentCheck(in, target)
	if !ok {
		return false
	}
	if !strings.HasPrefix(strings.ToLower(filepath.Base(cand)), "python") {
		return false
	}
	parent := filepath.Dir(cand)
	parentBase := filepath.Base(parent)
	if !strings.EqualFold(parentBase, "bin") && !strings.EqualFold(parentBase, "scripts") {
		return false
	}
	cfg := filepath.Join(filepath.Dir(parent), "pyvenv.cfg")
	if !WithinArtifactDir(in, cfg) {
		return false
	}
	cfgInfo, err := os.Stat(cfg)
	if err != nil || cfgInfo.IsDir() {
		return false
	}
	real, err := filepath.EvalSymlinks(cand)
	if err != nil {
		return false
	}
	realInfo, err := os.Stat(real)
	if err != nil || realInfo.IsDir() {
		return false
	}
	return strings.HasPrefix(strings.ToLower(filepath.Base(real)), "python")
}

func (m *Manager) resolveInspectInstall(ctx context.Context, installID, runtimeID string) (*v1.Install, error) {
	installID = strings.TrimSpace(installID)
	runtimeID = strings.TrimSpace(runtimeID)
	if installID != "" {
		in, err := m.Get(ctx, installID)
		if err != nil {
			return nil, err
		}
		if runtimeID != "" && in.GetRuntimeId() != runtimeID {
			return nil, fmt.Errorf("%w: install %s belongs to runtime %s, not %s",
				runtimes.ErrParam, in.GetId(), in.GetRuntimeId(), runtimeID)
		}
		return in, nil
	}
	if runtimeID != "" {
		return m.Default(ctx, runtimeID)
	}
	return nil, fmt.Errorf("%w: install_id or runtime_id is required", runtimes.ErrParam)
}

func isManagedInstall(in *v1.Install) bool {
	if in == nil {
		return false
	}
	return in.GetKind() == v1.InstallKind_INSTALL_KIND_BUILT || in.GetKind() == v1.InstallKind_INSTALL_KIND_PREBUILT
}

func resolveDiagnosticBinary(in *v1.Install, target runtimes.DiagnosticTarget) (string, error) {
	if target.Resolve == nil {
		return "", fmt.Errorf("%w: diagnostic target %q has no binary resolver", runtimes.ErrParam, target.Name)
	}
	bin := strings.TrimSpace(target.Resolve(in))
	if bin == "" {
		return "", fmt.Errorf("%w: diagnostic target %q binary is not present for install %s", runtimes.ErrParam, target.Name, in.GetId())
	}
	if isManagedInstall(in) && !allowedManagedBinary(in, bin) {
		if _, lerr := os.Lstat(bin); errors.Is(lerr, os.ErrNotExist) {
			if _, _, lexicalOK := artifactContainmentCheck(in, bin); lexicalOK {
				return "", fmt.Errorf("%w: diagnostic target %q binary %s is not an executable file", runtimes.ErrParam, target.Name, bin)
			}
		}
		return "", fmt.Errorf("%w: diagnostic target %q binary %s is outside install artifact directory %s",
			runtimes.ErrParam, target.Name, bin, cmp.Or(in.GetDir(), filepath.Dir(in.GetPath())))
	}
	info, err := os.Stat(bin)
	if err != nil || info.IsDir() {
		return "", fmt.Errorf("%w: diagnostic target %q binary %s is not an executable file", runtimes.ErrParam, target.Name, bin)
	}
	return bin, nil
}

func resolvedTargetForListing(in *v1.Install, target runtimes.DiagnosticTarget) (string, bool) {
	bin, err := resolveDiagnosticBinary(in, target)
	if err != nil {
		return "", false
	}
	return bin, true
}

func pathInsideAny(p string, roots []string) bool {
	for _, r := range roots {
		rel, err := filepath.Rel(r, p)
		if err == nil && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
			return true
		}
	}
	return false
}

func normalizeDiagName(s string) string {
	return strings.ReplaceAll(strings.ToLower(strings.TrimSpace(s)), "-", "_")
}

type limitedBuffer struct {
	buf       bytes.Buffer
	limit     int
	total     uint64
	truncated bool
}

func (b *limitedBuffer) Write(p []byte) (int, error) {
	b.total += uint64(len(p))
	if b.buf.Len() < b.limit {
		room := b.limit - b.buf.Len()
		if len(p) <= room {
			b.buf.Write(p)
		} else {
			b.buf.Write(p[:room])
			b.truncated = true
		}
	} else if len(p) > 0 {
		b.truncated = true
	}
	return len(p), nil
}

func (b *limitedBuffer) text() string {
	return strings.ToValidUTF8(b.buf.String(), "")
}
