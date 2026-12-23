// Package store keeps blobs, manifests, and a stable link tree.
package store

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	v1 "github.com/lotekrelay/nebu/pkg/proto/nebu/v1"
	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"
)

const (
	blobsDir      = "blobs"
	manifestsDir  = "manifests"
	modelsDir     = "models"
	partialSuffix = ".partial"
	stateSuffix   = ".partial.json"
	manifestExt   = ".json"
	digestPrefix  = "sha256:"
	blobPrefix    = "sha256-"
	adaptersDir   = "adapters"
	preparedDir   = "prepared"
)

// Returned when a model is not in the store
var (
	ErrNotStored = errors.New("model not stored")
	ErrNoRoom    = errors.New("no room in the store")
)

// Store rooted at one directory
type Store struct {
	root string
	mu   sync.Mutex
	// Key locks held or waited for, each gone again once its last holder lets go
	locks map[string]*keyLock
	// Every manifest by key, read from disk once and kept current by each write and removal
	index   map[string]*v1.StoredModel
	indexMu sync.Mutex
	// Pulls hold a shared lock until their manifests exist. Sweeps hold it exclusively.
	sweep sync.RWMutex
	// Reserved bytes for active pulls, counted against the cap.
	reserved uint64
	// Blob capacity target, zero for unlimited.
	MaxBytes atomic.Uint64
	// Where formation stages keep the tensors their heads stream to them, one directory per
	// formation. They count toward the limit and are collected with the blobs.
	CacheDir string
	// Whether a formation's tensor cache is still wanted, nil keeps every one
	KeepCache func(formationID string) bool
	// Digests held outside any manifest, which a sweep keeps, nil for none
	Refs func() ([]string, error)
}

// Opens or creates a store
func Open(root string) (*Store, error) {
	abs, err := filepath.Abs(root)
	if err != nil {
		return nil, err
	}
	for _, dir := range []string{blobsDir, manifestsDir, modelsDir} {
		if err := os.MkdirAll(filepath.Join(abs, dir), 0o755); err != nil {
			return nil, err
		}
	}
	return &Store{root: abs, locks: map[string]*keyLock{}}, nil
}

// Returns the store root
func (s *Store) Root() string { return s.root }

// Formats a hex sha256 as a digest
func Digest(hex string) string { return digestPrefix + strings.ToLower(hex) }

// Returns the hex part of a digest
func Hex(digest string) string { return strings.TrimPrefix(digest, digestPrefix) }

// Path of a complete blob
func (s *Store) BlobPath(digest string) string {
	return filepath.Join(s.root, blobsDir, blobPrefix+Hex(digest))
}

// Size on disk of a complete blob
func (s *Store) BlobSize(digest string) (uint64, error) {
	fi, err := os.Stat(s.BlobPath(digest))
	if err != nil {
		return 0, err
	}
	return uint64(fi.Size()), nil
}

// Path of a partial download keyed by name
func (s *Store) PartialPath(key string) string {
	return filepath.Join(s.root, blobsDir, key+partialSuffix)
}

// Reports whether a complete blob exists
func (s *Store) HasBlob(digest string) bool {
	info, err := os.Stat(s.BlobPath(digest))
	return err == nil && info.Mode().IsRegular()
}

// Moves a verified partial into place
func (s *Store) Commit(partial, digest string) error {
	dest := s.BlobPath(digest)
	if s.HasBlob(digest) {
		return os.Remove(partial)
	}
	return os.Rename(partial, dest)
}

// Writes bytes as a blob and answers the digest they live under, one already there left as it is
func (s *Store) PutBlob(data []byte) (string, error) {
	sum := sha256.Sum256(data)
	digest := Digest(hex.EncodeToString(sum[:]))
	if s.HasBlob(digest) {
		return digest, nil
	}
	tmp, err := os.CreateTemp(filepath.Join(s.root, blobsDir), "put-*"+partialSuffix)
	if err != nil {
		return "", err
	}
	if _, err := tmp.Write(data); err != nil {
		tmp.Close()
		os.Remove(tmp.Name())
		return "", err
	}
	if err := tmp.Close(); err != nil {
		os.Remove(tmp.Name())
		return "", err
	}
	if err := s.Commit(tmp.Name(), digest); err != nil {
		os.Remove(tmp.Name())
		return "", err
	}
	return digest, nil
}

// Removes a blob no manifest names, answering whether it was there
func (s *Store) Release(digest string) (bool, error) {
	referenced, err := s.referenced()
	if err != nil {
		return false, err
	}
	path := s.BlobPath(digest)
	if referenced[filepath.Base(path)] {
		return false, nil
	}
	err = os.Remove(path)
	if errors.Is(err, fs.ErrNotExist) {
		return false, nil
	}
	return err == nil, err
}

// Adopts a local file by hard link, else copy
func (s *Store) Adopt(path, digest string) error {
	if s.HasBlob(digest) {
		return nil
	}
	dest := s.BlobPath(digest)
	if err := os.Link(path, dest); err == nil {
		return nil
	}
	tmp := dest + partialSuffix
	src, err := os.Open(path)
	if err != nil {
		return err
	}
	defer src.Close()
	dst, err := os.Create(tmp)
	if err != nil {
		return err
	}
	if _, err := io.Copy(dst, src); err != nil {
		dst.Close()
		os.Remove(tmp)
		return err
	}
	if err := dst.Close(); err != nil {
		return err
	}
	return os.Rename(tmp, dest)
}

// Removes a blob, ignoring absence
func (s *Store) RemoveBlob(digest string) error {
	err := os.Remove(s.BlobPath(digest))
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	return err
}

// A key's lock with the count of goroutines holding or waiting for it
type keyLock struct {
	sync.Mutex
	holders int
}

// Serializes work on a key and returns the unlock, the key forgotten once nobody holds it
func (s *Store) Lock(key string) func() {
	s.mu.Lock()
	l, ok := s.locks[key]
	if !ok {
		l = &keyLock{}
		s.locks[key] = l
	}
	l.holders++
	s.mu.Unlock()
	l.Lock()
	return func() {
		l.Unlock()
		s.mu.Lock()
		l.holders--
		if l.holders == 0 {
			delete(s.locks, key)
		}
		s.mu.Unlock()
	}
}

// Blocks sweeps until the pull writes its manifest. Returns the release function.
func (s *Store) Hold() func() {
	s.sweep.RLock()
	return s.sweep.RUnlock
}

// Stable key for a stored model
func Key(source, repo, group string) string {
	return strings.Join([]string{source, repo, group}, "/")
}

func (s *Store) manifestPath(source, repo, group string) (string, error) {
	rel, err := safeJoin(source, repo, group+manifestExt)
	if err != nil {
		return "", err
	}
	return filepath.Join(s.root, manifestsDir, rel), nil
}

// Directory holding the links of every stored model
func (s *Store) ModelsDir() string { return filepath.Join(s.root, modelsDir) }

// Directory holding the links of one stored model
func (s *Store) GroupDir(source, repo, group string) (string, error) {
	rel, err := safeJoin(source, repo, group)
	if err != nil {
		return "", err
	}
	return filepath.Join(s.root, modelsDir, rel), nil
}

// Writes a manifest atomically
func (s *Store) WriteManifest(m *v1.StoredModel) error {
	path, err := s.manifestPath(m.GetSourceId(), m.GetRepo(), m.GetGroup())
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return err
	}
	data, err := protojson.MarshalOptions{Multiline: true, Indent: "  "}.Marshal(m)
	if err != nil {
		return err
	}
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, data, 0o644); err != nil {
		return err
	}
	if err := os.Rename(tmp, path); err != nil {
		return err
	}
	s.indexMu.Lock()
	if s.index != nil {
		s.index[Key(m.GetSourceId(), m.GetRepo(), m.GetGroup())] = proto.Clone(m).(*v1.StoredModel)
	}
	s.indexMu.Unlock()
	return nil
}

// Reads one manifest
func (s *Store) ReadManifest(source, repo, group string) (*v1.StoredModel, error) {
	if _, err := s.manifestPath(source, repo, group); err != nil {
		return nil, err
	}
	s.indexMu.Lock()
	defer s.indexMu.Unlock()
	if err := s.loadLocked(); err != nil {
		return nil, err
	}
	m, ok := s.index[Key(source, repo, group)]
	if !ok {
		return nil, fmt.Errorf("%w: %s", ErrNotStored, Key(source, repo, group))
	}
	return proto.Clone(m).(*v1.StoredModel), nil
}

// Lists every manifest sorted by key
func (s *Store) ListManifests() ([]*v1.StoredModel, error) {
	s.indexMu.Lock()
	defer s.indexMu.Unlock()
	if err := s.loadLocked(); err != nil {
		return nil, err
	}
	out := make([]*v1.StoredModel, 0, len(s.index))
	for _, m := range s.index {
		out = append(out, proto.Clone(m).(*v1.StoredModel))
	}
	sort.Slice(out, func(i, j int) bool {
		return Key(out[i].GetSourceId(), out[i].GetRepo(), out[i].GetGroup()) < Key(out[j].GetSourceId(), out[j].GetRepo(), out[j].GetGroup())
	})
	return out, nil
}

// Reads every manifest on disk into the index unless it is loaded, with the index lock held
func (s *Store) loadLocked() error {
	if s.index != nil {
		return nil
	}
	index := map[string]*v1.StoredModel{}
	root := filepath.Join(s.root, manifestsDir)
	err := filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() || !strings.HasSuffix(path, manifestExt) {
			return err
		}
		data, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		m := &v1.StoredModel{}
		if err := protojson.Unmarshal(data, m); err != nil {
			return fmt.Errorf("%s: %w", path, err)
		}
		index[Key(m.GetSourceId(), m.GetRepo(), m.GetGroup())] = m
		return nil
	})
	if err != nil {
		return err
	}
	s.index = index
	return nil
}

// Marks a model used now, so eviction takes it last
func (s *Store) Touch(source, repo, group string) (*v1.StoredModel, error) {
	m, err := s.ReadManifest(source, repo, group)
	if err != nil {
		return nil, err
	}
	m.UsedAt = timestamppb.Now()
	return m, s.WriteManifest(m)
}

// Evicts unprotected models by least recent use and returns the removed entries. No cap disables
// eviction. Oversized pulls may exceed the target after all eligible models are removed.
func (s *Store) Evict(need uint64, keep func(*v1.StoredModel) bool) ([]*v1.StoredModel, func(), error) {
	release := func() {}
	if s.MaxBytes.Load() == 0 {
		return nil, release, nil
	}
	// Reserve capacity so concurrent pulls cannot claim the same space.
	s.mu.Lock()
	s.reserved += need
	s.mu.Unlock()
	release = func() {
		s.mu.Lock()
		s.reserved -= min(need, s.reserved)
		s.mu.Unlock()
	}
	used, err := s.committed()
	if err != nil || used <= s.MaxBytes.Load() {
		return nil, release, err
	}
	// Include reservations for active pulls.
	s.sweep.Lock()
	defer s.sweep.Unlock()
	if used, err = s.committed(); err != nil || used <= s.MaxBytes.Load() {
		return nil, release, err
	}
	manifests, err := s.ListManifests()
	if err != nil {
		return nil, release, err
	}
	// Caches of formations that ended go before any model.
	freed, err := s.collectCaches()
	if err != nil {
		return nil, release, err
	}
	used -= min(freed, used)
	// Evict least recently used models first, using pull time for unrun models.
	sort.SliceStable(manifests, func(i, j int) bool { return LastUse(manifests[i]).Before(LastUse(manifests[j])) })
	var removed []*v1.StoredModel
	for _, m := range manifests {
		if used <= s.MaxBytes.Load() {
			break
		}
		// Wait for starting runs before checking whether the model is protected.
		unlock := s.Lock(Key(m.GetSourceId(), m.GetRepo(), m.GetGroup()))
		if keep != nil && keep(m) {
			unlock()
			continue
		}
		_, err := s.RemoveManifest(m.GetSourceId(), m.GetRepo(), m.GetGroup())
		unlock()
		if err != nil {
			return removed, release, err
		}
		removed = append(removed, m)
		freed, err := s.dropOrphans(m)
		if err != nil {
			return removed, release, err
		}
		used -= min(freed, used)
	}
	return removed, release, nil
}

// Bytes eviction would free for a pull of the requested size: the models not kept and the tensor
// caches of formations that ended, up to what the pull needs under the cap
func (s *Store) Evictable(need uint64, keep func(*v1.StoredModel) bool) (uint64, error) {
	if s.MaxBytes.Load() == 0 {
		return 0, nil
	}
	used, err := s.committed()
	if err != nil {
		return 0, err
	}
	if used+need <= s.MaxBytes.Load() {
		return 0, nil
	}
	manifests, err := s.ListManifests()
	if err != nil {
		return 0, err
	}
	var idle uint64
	for _, m := range manifests {
		if keep == nil || !keep(m) {
			idle += m.GetBytes()
		}
	}
	caches, err := s.tensorCaches()
	if err != nil {
		return 0, err
	}
	for _, c := range caches {
		if !s.keepCache(c.formationID) {
			idle += c.bytes
		}
	}
	return min(idle, used+need-s.MaxBytes.Load()), nil
}

// Blob bytes on disk, the tensor caches stages keep, plus what pulls in flight have reserved
func (s *Store) committed() (uint64, error) {
	used, err := s.blobBytes()
	if err != nil {
		return 0, err
	}
	caches, err := s.tensorCaches()
	if err != nil {
		return 0, err
	}
	for _, c := range caches {
		used += c.bytes
	}
	s.mu.Lock()
	used += s.reserved
	s.mu.Unlock()
	return used, nil
}

// Last run time, falling back to pull time.
func LastUse(m *v1.StoredModel) time.Time {
	if m.GetUsedAt() != nil {
		return m.GetUsedAt().AsTime()
	}
	return m.GetPulledAt().AsTime()
}

// Removes the blobs of a removed model that no manifest still names, returning the bytes freed
func (s *Store) dropOrphans(m *v1.StoredModel) (uint64, error) {
	referenced, err := s.referenced()
	if err != nil {
		return 0, err
	}
	var freed uint64
	for _, a := range m.GetArtifacts() {
		path := s.BlobPath(a.GetDigest())
		info, err := os.Stat(path)
		if err != nil || referenced[filepath.Base(path)] {
			continue
		}
		if err := os.Remove(path); err != nil {
			return freed, err
		}
		freed += uint64(info.Size())
	}
	return freed, nil
}

// Names the blob files every manifest points at
func (s *Store) referenced() (map[string]bool, error) {
	s.indexMu.Lock()
	defer s.indexMu.Unlock()
	if err := s.loadLocked(); err != nil {
		return nil, err
	}
	out := map[string]bool{}
	for _, m := range s.index {
		for _, a := range m.GetArtifacts() {
			out[filepath.Base(s.BlobPath(a.GetDigest()))] = true
		}
	}
	return out, nil
}

func (s *Store) blobBytes() (uint64, error) {
	st, err := s.Status()
	return st.GetBlobBytes(), err
}

// Removes a manifest, its link directory, its adapter link, and anything runtimes prepared from it
func (s *Store) RemoveManifest(source, repo, group string) (*v1.StoredModel, error) {
	m, err := s.ReadManifest(source, repo, group)
	if err != nil {
		return nil, err
	}
	path, _ := s.manifestPath(source, repo, group)
	if err := os.Remove(path); err != nil && !errors.Is(err, os.ErrNotExist) {
		return nil, err
	}
	dir, _ := s.GroupDir(source, repo, group)
	if err := os.RemoveAll(dir); err != nil {
		return nil, err
	}
	if prepared, err := safeJoin(source, repo, group); err == nil {
		full := filepath.Join(s.root, preparedDir, prepared)
		if err := os.RemoveAll(full); err != nil {
			return nil, err
		}
		s.pruneEmpty(filepath.Dir(full), filepath.Join(s.root, preparedDir))
	}
	s.pruneEmpty(filepath.Dir(path), filepath.Join(s.root, manifestsDir))
	s.pruneEmpty(filepath.Dir(dir), filepath.Join(s.root, modelsDir))
	s.indexMu.Lock()
	delete(s.index, Key(source, repo, group))
	s.indexMu.Unlock()
	return m, nil
}

// Creates the runtime's derived-file directory, retained until the stored group is removed.
func (s *Store) PreparedDir(source, repo, group, runtimeID string) (string, error) {
	rel, err := safeJoin(source, repo, group, runtimeID)
	if err != nil {
		return "", err
	}
	dir := filepath.Join(s.root, preparedDir, rel)
	return dir, os.MkdirAll(dir, 0o755)
}

// Creates a relative symlink to a blob, returning the path
func (s *Store) Link(source, repo, group, rel, digest string) (string, error) {
	dir, err := s.GroupDir(source, repo, group)
	if err != nil {
		return "", err
	}
	clean, err := safeJoin(rel)
	if err != nil {
		return "", err
	}
	link := filepath.Join(dir, clean)
	if err := os.MkdirAll(filepath.Dir(link), 0o755); err != nil {
		return "", err
	}
	target, err := filepath.Rel(filepath.Dir(link), s.BlobPath(digest))
	if err != nil {
		return "", err
	}
	if existing, err := os.Readlink(link); err == nil && existing == target {
		return link, nil
	}
	if err := os.Remove(link); err != nil && !errors.Is(err, os.ErrNotExist) {
		return "", err
	}
	if err := os.Symlink(target, link); err != nil {
		return "", err
	}
	return link, nil
}

// Removes links under a stored group's directory that its manifest no longer names
func (s *Store) PruneLinks(m *v1.StoredModel) error {
	keep := map[string]bool{}
	for _, sa := range m.GetArtifacts() {
		keep[sa.GetPath()] = true
	}
	return filepath.WalkDir(m.GetPath(), func(path string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() || keep[path] || d.Type()&fs.ModeSymlink == 0 {
			return err
		}
		if err := os.Remove(path); err != nil {
			return err
		}
		s.pruneEmpty(filepath.Dir(path), m.GetPath())
		return nil
	})
}

// Removes blobs no manifest references, once pulls in flight have landed
func (s *Store) Gc(partials bool) (*v1.GcResponse, error) {
	s.sweep.Lock()
	defer s.sweep.Unlock()
	referenced, err := s.referenced()
	if err != nil {
		return nil, err
	}
	if s.Refs != nil {
		held, err := s.Refs()
		if err != nil {
			return nil, err
		}
		for _, digest := range held {
			referenced[filepath.Base(s.BlobPath(digest))] = true
		}
	}
	entries, err := os.ReadDir(filepath.Join(s.root, blobsDir))
	if err != nil {
		return nil, err
	}
	resp := &v1.GcResponse{}
	for _, e := range entries {
		name := e.Name()
		partial := strings.HasSuffix(name, partialSuffix) || strings.HasSuffix(name, stateSuffix)
		if partial && !partials {
			continue
		}
		if !partial && (referenced[name] || !strings.HasPrefix(name, blobPrefix)) {
			continue
		}
		info, err := e.Info()
		if errors.Is(err, fs.ErrNotExist) {
			continue
		}
		if err != nil {
			return nil, err
		}
		if err := os.Remove(filepath.Join(s.root, blobsDir, name)); err != nil {
			return nil, err
		}
		resp.Removed++
		resp.FreedBytes += uint64(info.Size())
	}
	freed, err := s.collectCaches()
	if err != nil {
		return nil, err
	}
	if freed > 0 {
		resp.Removed++
		resp.FreedBytes += freed
	}
	return resp, nil
}

// One formation's tensor cache on disk
type tensorCache struct {
	formationID string
	path        string
	bytes       uint64
}

// The tensor caches stages keep, with their sizes. A file gone between the listing and its stat
// holds no bytes; any other failure to read a cache is the caller's to report.
func (s *Store) tensorCaches() ([]tensorCache, error) {
	if s.CacheDir == "" {
		return nil, nil
	}
	entries, err := os.ReadDir(s.CacheDir)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var out []tensorCache
	for _, e := range entries {
		if !e.IsDir() {
			continue
		}
		c := tensorCache{formationID: e.Name(), path: filepath.Join(s.CacheDir, e.Name())}
		err := filepath.WalkDir(c.path, func(_ string, d fs.DirEntry, err error) error {
			if errors.Is(err, fs.ErrNotExist) {
				return nil
			}
			if err != nil {
				return err
			}
			if d.IsDir() {
				return nil
			}
			info, err := d.Info()
			if errors.Is(err, fs.ErrNotExist) {
				return nil
			}
			if err != nil {
				return err
			}
			c.bytes += uint64(info.Size())
			return nil
		})
		if err != nil {
			return nil, fmt.Errorf("tensor cache %s: %w", c.formationID, err)
		}
		out = append(out, c)
	}
	return out, nil
}

// Whether a formation's tensor cache is still wanted
func (s *Store) keepCache(formationID string) bool {
	return s.KeepCache != nil && s.KeepCache(formationID)
}

// Removes the tensor caches of formations no longer wanted and returns the bytes freed
func (s *Store) collectCaches() (uint64, error) {
	caches, err := s.tensorCaches()
	if err != nil {
		return 0, err
	}
	var freed uint64
	for _, c := range caches {
		if s.keepCache(c.formationID) {
			continue
		}
		if err := os.RemoveAll(c.path); err != nil {
			return freed, err
		}
		freed += c.bytes
	}
	return freed, nil
}

// Counts models, blobs, and partials
func (s *Store) Status() (*v1.StoreStatus, error) {
	s.indexMu.Lock()
	err := s.loadLocked()
	models := len(s.index)
	s.indexMu.Unlock()
	if err != nil {
		return nil, err
	}
	st := &v1.StoreStatus{Path: s.root, Models: uint64(models), MaxBytes: s.MaxBytes.Load()}
	entries, err := os.ReadDir(filepath.Join(s.root, blobsDir))
	if err != nil {
		return nil, err
	}
	for _, e := range entries {
		info, err := e.Info()
		if errors.Is(err, fs.ErrNotExist) {
			continue
		}
		if err != nil {
			return nil, err
		}
		switch {
		case strings.HasSuffix(e.Name(), partialSuffix), strings.HasSuffix(e.Name(), stateSuffix):
			st.Partials++
			st.PartialBytes += uint64(info.Size())
		case strings.HasPrefix(e.Name(), blobPrefix):
			st.Blobs++
			st.BlobBytes += uint64(info.Size())
		}
	}
	caches, err := s.tensorCaches()
	if err != nil {
		return nil, err
	}
	for _, c := range caches {
		st.Caches++
		st.CacheBytes += c.bytes
	}
	return st, nil
}

func (s *Store) pruneEmpty(dir, stop string) {
	for dir != stop && strings.HasPrefix(dir, stop) {
		if err := os.Remove(dir); err != nil {
			return
		}
		dir = filepath.Dir(dir)
	}
}

// Joins segments piecewise, rejecting .. anywhere, stricter than a Rel check for link paths
func safeJoin(segments ...string) (string, error) {
	var parts []string
	for _, seg := range segments {
		for _, piece := range strings.Split(filepath.ToSlash(seg), "/") {
			if piece == "" || piece == "." {
				continue
			}
			if piece == ".." {
				return "", fmt.Errorf("path %q escapes the store", seg)
			}
			parts = append(parts, piece)
		}
	}
	if len(parts) == 0 {
		return "", fmt.Errorf("empty path")
	}
	return filepath.Join(parts...), nil
}
