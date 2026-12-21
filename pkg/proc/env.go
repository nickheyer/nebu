package proc

import (
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
)

// Hide excludes the named environment variables from every child environment returned by [Environ].
func Hide(names ...string) {
	hiddenMu.Lock()
	defer hiddenMu.Unlock()
	for _, n := range names {
		if n = strings.TrimSpace(n); n != "" {
			hidden[strings.ToUpper(n)] = true
		}
	}
}

// Environ returns the process environment with daemon settings and variables registered via [Hide] removed.
func Environ() []string {
	hiddenMu.Lock()
	defer hiddenMu.Unlock()
	all := os.Environ()
	out := make([]string, 0, len(all))
	for _, kv := range all {
		name, _, _ := strings.Cut(kv, "=")
		upper := strings.ToUpper(name)
		if strings.HasPrefix(upper, ownPrefix) || hidden[upper] {
			continue
		}
		out = append(out, kv)
	}
	return out
}

// WithLibraryDir returns env with dir prepended to the platform dynamic library search path.
// On Darwin it updates DYLD_LIBRARY_PATH; on other Unix platforms it updates LD_LIBRARY_PATH.
// It returns env unchanged when dir is empty or on Windows, and avoids duplicate entries.
func WithLibraryDir(env []string, dir string) []string {
	return withLibraryDir(env, dir, runtime.GOOS, os.PathListSeparator)
}

// Prefix of the daemon's own settings, which no child receives.
const ownPrefix = "NEBU_"

var (
	hiddenMu sync.Mutex
	hidden   = map[string]bool{}
)

func libraryPathVar(goos string) string {
	switch goos {
	case "windows":
		return ""
	case "darwin":
		return "DYLD_LIBRARY_PATH"
	default:
		return "LD_LIBRARY_PATH"
	}
}

func withLibraryDir(env []string, dir, goos string, sep rune) []string {
	dir = strings.TrimSpace(dir)
	if dir == "" {
		return env
	}
	key := libraryPathVar(goos)
	if key == "" {
		return env
	}
	cleanDir := filepath.Clean(dir)
	sepStr := string(sep)

	var existing []string
	out := make([]string, 0, len(env)+1)
	insertAt := -1
	for _, kv := range env {
		name, val, ok := strings.Cut(kv, "=")
		if ok && name == key {
			if insertAt < 0 {
				insertAt = len(out)
				out = append(out, "")
			}
			if val != "" {
				existing = append(existing, strings.Split(val, sepStr)...)
			}
			continue
		}
		out = append(out, kv)
	}

	parts := make([]string, 0, len(existing)+1)
	parts = append(parts, cleanDir)
	seen := map[string]bool{cleanDir: true}
	for _, item := range existing {
		item = strings.TrimSpace(item)
		if item == "" {
			continue
		}
		norm := filepath.Clean(item)
		if seen[norm] {
			continue
		}
		seen[norm] = true
		parts = append(parts, item)
	}
	entry := key + "=" + strings.Join(parts, sepStr)
	if insertAt >= 0 {
		out[insertAt] = entry
		return out
	}
	return append(out, entry)
}
