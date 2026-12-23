package pull

import (
	"context"
	"errors"
	"strings"
	"testing"

	v1 "github.com/lotekrelay/nebu/pkg/proto/nebu/v1"
	"github.com/lotekrelay/nebu/pkg/store"
)

// A lone file lands as a component, later files join it, the full set makes a model and files outside the group join it
func TestFilePullsJoinTheGroup(t *testing.T) {
	ctx := context.Background()
	first, second := "tiny-Q4_K_M-00001-of-00002.gguf", "tiny-Q4_K_M-00002-of-00002.gguf"
	files := map[string][]byte{first: fixture(40), second: fixture(41), "README.md": []byte("# tiny")}
	site := newMirror(t, "org/model", files)
	p := testPuller(t, ctx, []*v1.Source{{Id: "mirror", Kind: v1.SourceKind_SOURCE_KIND_MIRROR, Config: map[string]string{"endpoint": site.srv.URL}}})
	task, err := p.Pull(ctx, &v1.PullRequest{SourceId: "mirror", Repo: "org/model", Paths: []string{second}})
	done, logs := finish(t, ctx, p, task, err)
	if done.GetState() != v1.TaskState_TASK_STATE_SUCCEEDED {
		t.Fatalf("%s\n%s", done.GetError(), strings.Join(logs, "\n"))
	}
	if done.GetTitle() != "pull org/model "+second || done.GetLabels()["path"] != second || done.GetLabels()["files"] != "1" || done.GetLabels()["group"] != "Q4_K_M" {
		t.Fatalf("task %s %v", done.GetTitle(), done.GetLabels())
	}
	if !hasLine(logs, "org/model Q4_K_M holds 1 of 2 files, kept as a component until the rest land") {
		t.Fatalf("the partial group is noted:\n%s", strings.Join(logs, "\n"))
	}
	m, err := p.Store.ReadManifest("mirror", "org/model", "Q4_K_M")
	if err != nil {
		t.Fatal(err)
	}
	if len(m.GetArtifacts()) != 1 || m.GetArtifacts()[0].GetArtifact().GetPath() != second || m.GetDescriptor_().GetKind() != v1.ModelKind_MODEL_KIND_COMPONENT || m.GetRuntimes() != 0 || !p.Store.HasBlob(digestOf(files[second])) {
		t.Fatalf("one file as a component: %v", m)
	}
	if p.Store.HasBlob(digestOf(files[first])) {
		t.Fatal("the file not asked for does not land")
	}
	task, err = p.Pull(ctx, &v1.PullRequest{SourceId: "mirror", Repo: "org/model", Paths: []string{first, first}})
	done, logs = finish(t, ctx, p, task, err)
	if done.GetState() != v1.TaskState_TASK_STATE_SUCCEEDED {
		t.Fatalf("%s\n%s", done.GetError(), strings.Join(logs, "\n"))
	}
	m, err = p.Store.ReadManifest("mirror", "org/model", "Q4_K_M")
	if err != nil {
		t.Fatal(err)
	}
	if len(m.GetArtifacts()) != 2 || m.GetBytes() != 81 || m.GetDescriptor_() != nil || m.GetRuntimes() != 0 {
		t.Fatalf("the second file completes the group, with no descriptor to read from the fixture: %v", m)
	}
	for _, sa := range m.GetArtifacts() {
		if !p.Store.HasBlob(sa.GetDigest()) || !strings.HasPrefix(sa.GetPath(), m.GetPath()) {
			t.Fatalf("%s stays linked: %v", sa.GetArtifact().GetPath(), sa)
		}
	}
	task, err = p.Pull(ctx, &v1.PullRequest{SourceId: "mirror", Repo: "org/model", Paths: []string{"README.md"}})
	done, logs = finish(t, ctx, p, task, err)
	if done.GetState() != v1.TaskState_TASK_STATE_SUCCEEDED {
		t.Fatalf("%s\n%s", done.GetError(), strings.Join(logs, "\n"))
	}
	if done.GetLabels()["group"] != "Q4_K_M" {
		t.Fatalf("a file no group holds joins the stored one: %v", done.GetLabels())
	}
	m, err = p.Store.ReadManifest("mirror", "org/model", "Q4_K_M")
	if err != nil {
		t.Fatal(err)
	}
	if len(m.GetArtifacts()) != 3 || m.GetBytes() != 87 || m.GetDescriptor_() != nil || m.GetRuntimes() != 0 || !p.Store.HasBlob(digestOf(files["README.md"])) {
		t.Fatalf("the file joins the complete group without demoting it: %v", m)
	}
	if _, err := p.Pull(ctx, &v1.PullRequest{SourceId: "mirror", Repo: "org/model", Paths: []string{"missing.bin"}}); err == nil || !strings.Contains(err.Error(), "org/model has no file missing.bin") {
		t.Fatalf("a file the repo lacks is refused: %v", err)
	}
	if _, err := p.Pull(ctx, &v1.PullRequest{SourceId: "mirror", Repo: "org/model", Group: "Q8_0", Paths: []string{first}}); err == nil || !strings.Contains(err.Error(), "Q8_0") {
		t.Fatalf("a group the repo lacks is refused: %v", err)
	}
}

// Files of a repository without weight groups land together under the default group as a component
func TestFilePullsLandWithoutWeightGroups(t *testing.T) {
	ctx := context.Background()
	files := map[string][]byte{"README.md": []byte("# tiny"), "LICENSE": []byte("MIT")}
	site := newMirror(t, "org/docs", files)
	p := testPuller(t, ctx, []*v1.Source{{Id: "mirror", Kind: v1.SourceKind_SOURCE_KIND_MIRROR, Config: map[string]string{"endpoint": site.srv.URL}}})
	task, err := p.Pull(ctx, &v1.PullRequest{SourceId: "mirror", Repo: "org/docs", Paths: []string{"LICENSE", "README.md"}})
	done, logs := finish(t, ctx, p, task, err)
	if done.GetState() != v1.TaskState_TASK_STATE_SUCCEEDED {
		t.Fatalf("%s\n%s", done.GetError(), strings.Join(logs, "\n"))
	}
	if done.GetTitle() != "pull org/docs 2 files" || done.GetLabels()["group"] != "default" || done.GetLabels()["files"] != "2" {
		t.Fatalf("task %s %v", done.GetTitle(), done.GetLabels())
	}
	if !hasLine(logs, "org/docs has no weight group, its files are kept under default") {
		t.Fatalf("the landing is noted:\n%s", strings.Join(logs, "\n"))
	}
	m, err := p.Store.ReadManifest("mirror", "org/docs", "default")
	if err != nil {
		t.Fatal(err)
	}
	if len(m.GetArtifacts()) != 2 || m.GetBytes() != 9 || m.GetDescriptor_().GetKind() != v1.ModelKind_MODEL_KIND_COMPONENT || m.GetRuntimes() != 0 {
		t.Fatalf("two files as a component: %v", m)
	}
	for _, sa := range m.GetArtifacts() {
		if !p.Store.HasBlob(sa.GetDigest()) || !strings.HasPrefix(sa.GetPath(), m.GetPath()) {
			t.Fatalf("%s is linked: %v", sa.GetArtifact().GetPath(), sa)
		}
	}
}

// A file pull takes the file from a member before the source and joins the files already stored
func TestFilePullsLandFromAMember(t *testing.T) {
	ctx := context.Background()
	first, second := "tiny-Q4_K_M-00001-of-00002.gguf", "tiny-Q4_K_M-00002-of-00002.gguf"
	files := map[string][]byte{first: fixture(40), second: fixture(41)}
	site := newMirror(t, "org/model", files)
	a := newMember(t, "a")
	a.hold(t, "mirror", "org/model", "Q4_K_M", files, llamaDescriptor("Q4_K_M"))
	p := testPuller(t, ctx, []*v1.Source{{Id: "mirror", Kind: v1.SourceKind_SOURCE_KIND_MIRROR, Config: map[string]string{"endpoint": site.srv.URL}}})
	p.Mesh = &fakeMesh{members: []*member{a}}
	task, err := p.Pull(ctx, &v1.PullRequest{SourceId: "mirror", Repo: "org/model", Paths: []string{first}})
	done, logs := finish(t, ctx, p, task, err)
	if done.GetState() != v1.TaskState_TASK_STATE_SUCCEEDED {
		t.Fatalf("%s\n%s", done.GetError(), strings.Join(logs, "\n"))
	}
	if !hasLine(logs, first+" verified "+digestOf(files[first])+" from a") {
		t.Fatalf("the member serves the file:\n%s", strings.Join(logs, "\n"))
	}
	m, err := p.Store.ReadManifest("mirror", "org/model", "Q4_K_M")
	if err != nil {
		t.Fatal(err)
	}
	if len(m.GetArtifacts()) != 1 || m.GetDescriptor_().GetKind() != v1.ModelKind_MODEL_KIND_COMPONENT || m.GetRuntimes() != 0 {
		t.Fatalf("one file as a component: %v", m)
	}
	task, err = p.Pull(ctx, &v1.PullRequest{SourceId: "mirror", Repo: "org/model", Paths: []string{second}})
	done, logs = finish(t, ctx, p, task, err)
	if done.GetState() != v1.TaskState_TASK_STATE_SUCCEEDED {
		t.Fatalf("%s\n%s", done.GetError(), strings.Join(logs, "\n"))
	}
	m, err = p.Store.ReadManifest("mirror", "org/model", "Q4_K_M")
	if err != nil {
		t.Fatal(err)
	}
	if len(m.GetArtifacts()) != 2 || m.GetDescriptor_().GetKind() == v1.ModelKind_MODEL_KIND_COMPONENT || m.GetRuntimes() == 0 || store.DescriptorDigest(m.GetDescriptor_()) == "" {
		t.Fatalf("the second file completes the group: %v", m)
	}
}

// The free space the store keeps is kept from weights. A provider's model lands as a reference a few bytes long, so a
// disk below that floor still takes it, while weights are refused in words naming the floor
func TestProviderReferenceLandsBelowTheFreeFloor(t *testing.T) {
	ctx := context.Background()
	weights := "tiny-Q4_K_M.gguf"
	site := newMirror(t, "org/model", map[string][]byte{weights: fixture(40)})
	p := testPuller(t, ctx, []*v1.Source{
		{Id: "mirror", Kind: v1.SourceKind_SOURCE_KIND_MIRROR, Config: map[string]string{"endpoint": site.srv.URL}},
		{Id: "lab", Kind: v1.SourceKind_SOURCE_KIND_OPENAI_COMPATIBLE, Config: map[string]string{"endpoint": "http://127.0.0.1:1/v1"}},
	})
	// More than any disk has free
	p.MinFree.Store(1 << 62)
	if _, err := p.Pull(ctx, &v1.PullRequest{SourceId: "mirror", Repo: "org/model"}); !errors.Is(err, store.ErrNoRoom) || !strings.Contains(err.Error(), "kept free") {
		t.Fatalf("weights below the floor: %v", err)
	}
	task, err := p.Pull(ctx, &v1.PullRequest{SourceId: "lab", Repo: "gpt-6.1-terra"})
	done, logs := finish(t, ctx, p, task, err)
	if done.GetState() != v1.TaskState_TASK_STATE_SUCCEEDED {
		t.Fatalf("a provider's reference below the floor: %s\n%s", done.GetError(), strings.Join(logs, "\n"))
	}
	m, err := p.Store.ReadManifest("lab", "gpt-6.1-terra", "openai")
	if err != nil {
		t.Fatal(err)
	}
	if m.GetFormatId() != "openai" || m.GetDescriptor_().GetMetadata()["relay.model"] != "gpt-6.1-terra" || m.GetDescriptor_().GetMetadata()["relay.endpoint"] != "http://127.0.0.1:1/v1" {
		t.Fatalf("stored reference %v", m)
	}
}
