package custom

import (
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"strings"

	v1 "github.com/lotekrelay/nebu/pkg/proto/nebu/v1"
	"google.golang.org/protobuf/types/known/timestamppb"
)

const defaultReadCap = 1 << 20

// ErrPathEscape is returned when a requested relative file path escapes its jail root.
var ErrPathEscape = errors.New("path escapes workspace root")

// ErrFileTooLarge is returned when a written file exceeds the configured upload cap.
var ErrFileTooLarge = errors.New("file exceeds size limit")

// resolveJailed resolves rel strictly beneath root, rejecting absolute paths, traversal,
// NUL bytes, and symlinks pointing outside root.
func resolveJailed(root, rel string) (string, string, error) {
	if strings.ContainsRune(rel, '\x00') {
		return "", "", fmt.Errorf("%w: invalid NUL byte", ErrPathEscape)
	}
	clean := filepath.Clean(strings.ReplaceAll(strings.TrimSpace(rel), "\\", "/"))
	if clean == "." || clean == "" {
		return "", "", fmt.Errorf("%w: file path is required", ErrPathEscape)
	}
	if filepath.IsAbs(clean) || strings.HasPrefix(clean, "/") || clean == ".." || strings.HasPrefix(clean, "../") {
		return "", "", fmt.Errorf("%w: %q", ErrPathEscape, rel)
	}
	absRoot, err := filepath.Abs(root)
	if err != nil {
		return "", "", err
	}
	realRoot := absRoot
	if resolved, err := filepath.EvalSymlinks(absRoot); err == nil {
		realRoot = resolved
	}
	target := filepath.Join(realRoot, clean)
	// Walk existing ancestor path to verify no symlink escapes realRoot.
	probe := target
	for {
		if resolved, err := filepath.EvalSymlinks(probe); err == nil {
			if !withinDir(realRoot, resolved) {
				return "", "", fmt.Errorf("%w: symlink points outside root", ErrPathEscape)
			}
			break
		}
		parent := filepath.Dir(probe)
		if parent == probe || !withinDir(realRoot, parent) {
			break
		}
		probe = parent
	}
	if !withinDir(realRoot, target) {
		return "", "", fmt.Errorf("%w: %q", ErrPathEscape, rel)
	}
	return target, filepath.ToSlash(clean), nil
}

func withinDir(root, candidate string) bool {
	if candidate == root {
		return true
	}
	prefix := root
	if !strings.HasSuffix(prefix, string(filepath.Separator)) {
		prefix += string(filepath.Separator)
	}
	return strings.HasPrefix(candidate, prefix)
}

func listDirFiles(root, prefix string) ([]*v1.CustomRuntimeFile, error) {
	info, err := os.Stat(root)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	if !info.IsDir() {
		return nil, nil
	}
	absRoot, err := filepath.Abs(root)
	if err != nil {
		return nil, err
	}
	realRoot := absRoot
	if resolved, err := filepath.EvalSymlinks(absRoot); err == nil {
		realRoot = resolved
	}
	cleanPrefix := strings.TrimPrefix(filepath.ToSlash(strings.TrimSpace(prefix)), "/")
	var out []*v1.CustomRuntimeFile
	err = filepath.WalkDir(realRoot, func(path string, d fs.DirEntry, werr error) error {
		if werr != nil {
			return nil
		}
		if path == realRoot {
			return nil
		}
		if d.Type()&os.ModeSymlink != 0 {
			if target, err := filepath.EvalSymlinks(path); err != nil || !withinDir(realRoot, target) {
				if d.IsDir() {
					return filepath.SkipDir
				}
				return nil
			}
		}
		rel, err := filepath.Rel(realRoot, path)
		if err != nil {
			return nil
		}
		slash := filepath.ToSlash(rel)
		if cleanPrefix != "" && !strings.HasPrefix(slash, cleanPrefix) {
			return nil
		}
		fi, err := d.Info()
		if err != nil {
			return nil
		}
		out = append(out, &v1.CustomRuntimeFile{
			Path:       slash,
			SizeBytes:  uint64(max(fi.Size(), 0)),
			Dir:        d.IsDir(),
			Executable: !d.IsDir() && fi.Mode().Perm()&0o111 != 0,
			ModifiedAt: timestamppb.New(fi.ModTime()),
		})
		return nil
	})
	if err != nil {
		return nil, err
	}
	sort.Slice(out, func(i, j int) bool { return out[i].GetPath() < out[j].GetPath() })
	return out, nil
}

func readJailedFile(root, rel string, maxBytes uint64) (cleanPath string, data []byte, total uint64, truncated bool, execBit bool, err error) {
	target, clean, err := resolveJailed(root, rel)
	if err != nil {
		return "", nil, 0, false, false, err
	}
	fi, err := os.Stat(target)
	if err != nil {
		return "", nil, 0, false, false, err
	}
	if fi.IsDir() {
		return "", nil, 0, false, false, fmt.Errorf("%s is a directory", clean)
	}
	f, err := os.Open(target)
	if err != nil {
		return "", nil, 0, false, false, err
	}
	defer f.Close()
	capBytes := maxBytes
	if capBytes == 0 {
		capBytes = defaultReadCap
	}
	raw, err := io.ReadAll(io.LimitReader(f, int64(capBytes)+1))
	if err != nil {
		return "", nil, 0, false, false, err
	}
	if uint64(len(raw)) > capBytes {
		raw = raw[:capBytes]
		truncated = true
	}
	return clean, raw, uint64(max(fi.Size(), 0)), truncated, fi.Mode().Perm()&0o111 != 0, nil
}

func writeJailedFile(root, rel string, data []byte, executable bool, maxBytes uint64) (*v1.CustomRuntimeFile, error) {
	if maxBytes > 0 && uint64(len(data)) > maxBytes {
		return nil, fmt.Errorf("%w: %d bytes exceeds %d", ErrFileTooLarge, len(data), maxBytes)
	}
	if err := os.MkdirAll(root, 0o755); err != nil {
		return nil, err
	}
	target, clean, err := resolveJailed(root, rel)
	if err != nil {
		return nil, err
	}
	if err := os.MkdirAll(filepath.Dir(target), 0o755); err != nil {
		return nil, err
	}
	mode := os.FileMode(0o644)
	if executable {
		mode = 0o755
	}
	tmp, err := os.CreateTemp(filepath.Dir(target), ".nebu-write-*")
	if err != nil {
		return nil, err
	}
	tmpName := tmp.Name()
	if _, err := tmp.Write(data); err != nil {
		tmp.Close()
		_ = os.Remove(tmpName)
		return nil, err
	}
	if err := tmp.Chmod(mode); err != nil {
		tmp.Close()
		_ = os.Remove(tmpName)
		return nil, err
	}
	if err := tmp.Close(); err != nil {
		_ = os.Remove(tmpName)
		return nil, err
	}
	if err := os.Rename(tmpName, target); err != nil {
		_ = os.Remove(tmpName)
		return nil, err
	}
	fi, err := os.Stat(target)
	if err != nil {
		return nil, err
	}
	return &v1.CustomRuntimeFile{
		Path:       clean,
		SizeBytes:  uint64(max(fi.Size(), 0)),
		Executable: executable,
		ModifiedAt: timestamppb.New(fi.ModTime()),
	}, nil
}

func deleteJailedFile(root, rel string) (string, error) {
	target, clean, err := resolveJailed(root, rel)
	if err != nil {
		return "", err
	}
	if err := os.RemoveAll(target); err != nil {
		return "", err
	}
	return clean, nil
}
