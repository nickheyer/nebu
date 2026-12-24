package db

import (
	"context"
	"database/sql"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	v1 "github.com/lotekrelay/nebu/pkg/proto/nebu/v1"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"
)

func TestTraceCompressionAndLegacyCompat(t *testing.T) {
	ctx := context.Background()
	d, _ := open(t)

	bigReq := `{"model":"qwen","messages":[` + strings.Repeat(`{"role":"user","content":"the quick brown fox jumps over the lazy dog "},`, 500) + `{"role":"user","content":"end"}]}`
	bigResp := strings.Repeat("assistant response token stream line\n", 1000)
	want := fullTrace("gz-1", "chat", traceBase)
	want.Request = bigReq
	want.UpstreamRequest = bigReq
	want.Response = bigResp
	want.Reasoning = bigResp

	if err := d.PutTrace(ctx, "alice", want); err != nil {
		t.Fatal(err)
	}
	got, err := d.GetTrace(ctx, "alice", false, "gz-1")
	if err != nil {
		t.Fatal(err)
	}
	if !proto.Equal(got, want) {
		t.Fatalf("round-trip mismatch after gzip compression")
	}

	// Stored payload bytes should be at least 5x smaller than uncompressed text.
	storedBytes, err := d.TraceStorageBytes(ctx)
	if err != nil {
		t.Fatal(err)
	}
	rawLen := uint64(len(bigReq)*2 + len(bigResp)*2)
	if storedBytes >= rawLen/5 {
		t.Fatalf("expected strong compression: stored=%d raw=%d", storedBytes, rawLen)
	}

	// Insert a legacy uncompressed TEXT row directly and verify GetTrace reads it and CompressLegacyTraces compresses it.
	bare := proto.Clone(want).(*v1.Trace)
	bare.Id = "legacy-1"
	bare.Request, bare.UpstreamRequest, bare.Response, bare.Reasoning = "", "", "", ""
	recBytes, err := proto.Marshal(bare)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := d.sql.ExecContext(ctx, `INSERT INTO traces (id, owner, route, kind, started_at, record, request, upstream_request, response, reasoning) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		"legacy-1", "alice", "chat", int32(v1.TraceKind_TRACE_KIND_CHAT), traceTime(traceBase.Add(time.Second)), recBytes, bigReq, bigReq, bigResp, bigResp); err != nil {
		t.Fatal(err)
	}

	gotLegacy, err := d.GetTrace(ctx, "alice", false, "legacy-1")
	if err != nil {
		t.Fatal(err)
	}
	if gotLegacy.GetRequest() != bigReq || gotLegacy.GetResponse() != bigResp {
		t.Fatalf("legacy uncompressed trace did not read cleanly")
	}

	stBefore, err := d.Stats(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if stBefore.LegacyUncompressedTraceRows != 1 {
		t.Fatalf("LegacyUncompressedTraceRows = %d, want 1", stBefore.LegacyUncompressedTraceRows)
	}

	n, err := d.CompressLegacyTraces(ctx, 50)
	if err != nil {
		t.Fatal(err)
	}
	if n != 1 {
		t.Fatalf("CompressLegacyTraces updated %d rows, want 1", n)
	}
	// Second pass is a no-op.
	n2, err := d.CompressLegacyTraces(ctx, 50)
	if err != nil || n2 != 0 {
		t.Fatalf("second CompressLegacyTraces = (%d, %v), want (0, nil)", n2, err)
	}
	gotLegacyAfter, err := d.GetTrace(ctx, "alice", false, "legacy-1")
	if err != nil {
		t.Fatal(err)
	}
	if gotLegacyAfter.GetRequest() != bigReq || gotLegacyAfter.GetResponse() != bigResp {
		t.Fatalf("legacy trace corrupted after CompressLegacyTraces")
	}
}

func TestPruneTraceBodiesAndBudget(t *testing.T) {
	ctx := context.Background()
	d, _ := open(t)

	// Use high-entropy-ish distinct payload per trace so stored size is predictable.
	mkBody := func(seed int, size int) string {
		var b strings.Builder
		b.Grow(size)
		for b.Len() < size {
			fmt.Fprintf(&b, "%08x", (seed*1103515245+b.Len()*12345)&0x7fffffff)
		}
		return b.String()[:size]
	}

	for i := range 6 {
		tr := fullTrace(fmt.Sprintf("tr-%02d", i), "chat", traceBase.Add(time.Duration(i)*time.Hour))
		tr.Request = mkBody(i*3+1, 8000)
		tr.Response = mkBody(i*3+2, 8000)
		tr.ToolCalls = []*v1.TraceToolCall{{Id: "c1", Name: "run", Arguments: mkBody(i*3+3, 5000), Result: mkBody(i*3+4, 5000)}}
		if err := d.PutTrace(ctx, "alice", tr); err != nil {
			t.Fatal(err)
		}
	}

	// Prune bodies older than +2h (tr-00, tr-01): metadata stays, bodies + large tool results cleared.
	stripped, err := d.PruneTraceBodies(ctx, traceBase.Add(2*time.Hour))
	if err != nil {
		t.Fatal(err)
	}
	if stripped != 2 {
		t.Fatalf("PruneTraceBodies stripped %d, want 2", stripped)
	}
	t0, err := d.GetTrace(ctx, "alice", false, "tr-00")
	if err != nil {
		t.Fatal(err)
	}
	if t0.GetRequest() != "" || t0.GetResponse() != "" || t0.GetToolCalls()[0].GetResult() != "" {
		t.Fatalf("expected bodies and large tool payload stripped on tr-00")
	}
	if t0.GetRoute() != "chat" || t0.GetPromptTokens() != 120 {
		t.Fatalf("expected metadata preserved on tr-00, got route=%q tokens=%d", t0.GetRoute(), t0.GetPromptTokens())
	}
	t2, err := d.GetTrace(ctx, "alice", false, "tr-02")
	if err != nil || t2.GetRequest() == "" {
		t.Fatalf("expected tr-02 to keep bodies, err=%v", err)
	}

	// Enforce a tight byte budget that forces stripping remaining bodies first.
	beforeBytes, err := d.TraceStorageBytes(ctx)
	if err != nil {
		t.Fatal(err)
	}
	s2, del2, err := d.EnforceTraceBudget(ctx, beforeBytes/3)
	if err != nil {
		t.Fatal(err)
	}
	if s2 == 0 {
		t.Fatalf("expected EnforceTraceBudget to strip bodies, got stripped=%d deleted=%d", s2, del2)
	}
	afterBytes, err := d.TraceStorageBytes(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if afterBytes > beforeBytes/3 {
		t.Fatalf("after EnforceTraceBudget bytes=%d still above budget=%d", afterBytes, beforeBytes/3)
	}

	// Enforce an ultra-tight budget that forces deleting oldest rows too.
	_, del3, err := d.EnforceTraceBudget(ctx, 500)
	if err != nil {
		t.Fatal(err)
	}
	if del3 == 0 {
		t.Fatalf("expected EnforceTraceBudget to evict oldest traces when metadata exceeds budget")
	}
}

func TestFreshDBIncrementalReclaimAndLegacyCompact(t *testing.T) {
	ctx := context.Background()

	// 1. Fresh DB starts with auto_vacuum = incremental and Reclaim shrinks file on disk.
	d, _ := open(t)
	st, err := d.Stats(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if st.AutoVacuum != "incremental" {
		t.Fatalf("fresh DB auto_vacuum = %q, want incremental", st.AutoVacuum)
	}

	// Insert ~2 MiB of incompressible trace payloads so file grows visibly.
	chunk := make([]byte, 32*1024)
	for i := range chunk {
		chunk[i] = byte('a' + ((i*37 + i/7) % 26))
	}
	// Make genuinely high-entropy payload by mixing LCG bytes in ASCII printable range.
	mkIncompressible := func(seed uint32, n int) string {
		b := make([]byte, n)
		x := seed | 1
		for i := range b {
			x = x*1664525 + 1013904223
			b[i] = byte(33 + (x>>24)%90)
		}
		return string(b)
	}
	for i := range 60 {
		tr := &v1.Trace{
			Id:        fmt.Sprintf("big-%03d", i),
			Route:     "chat",
			Kind:      v1.TraceKind_TRACE_KIND_CHAT,
			StartedAt: timestamppb.New(traceBase.Add(time.Duration(i) * time.Second)),
			Request:   mkIncompressible(uint32(i+1), 32*1024),
		}
		if err := d.PutTrace(ctx, "alice", tr); err != nil {
			t.Fatal(err)
		}
	}
	_ = d.CheckpointTruncate(ctx)
	grown, err := d.Stats(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if grown.FileBytes < 1<<20 {
		t.Fatalf("expected DB to grow >= 1 MiB, got %d", grown.FileBytes)
	}

	if _, err := d.PruneTraces(ctx, traceBase.Add(time.Hour)); err != nil {
		t.Fatal(err)
	}
	reclaimed, err := d.Reclaim(ctx, 0)
	if err != nil {
		t.Fatal(err)
	}
	if reclaimed == 0 {
		t.Fatalf("expected Reclaim to free pages on incremental DB")
	}
	shrunk, err := d.Stats(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if shrunk.FileBytes >= grown.FileBytes/2 {
		t.Fatalf("expected file to shrink substantially: before=%d after=%d", grown.FileBytes, shrunk.FileBytes)
	}

	// 2. Simulate a legacy auto_vacuum=NONE DB (like an existing production DB), create a pre-migrate backup,
	// and verify Compact switches it to INCREMENTAL, shrinks it, and prunes backups.
	legacyPath := filepath.Join(t.TempDir(), "legacy.db")
	raw, err := sql.Open("sqlite", "file:"+legacyPath+"?_pragma=auto_vacuum(NONE)&_pragma=journal_mode(WAL)")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := raw.Exec(`CREATE TABLE t (id INTEGER PRIMARY KEY, payload BLOB)`); err != nil {
		t.Fatal(err)
	}
	raw.Close()

	legacy, err := Open(legacyPath)
	if err != nil {
		t.Fatal(err)
	}
	defer legacy.Close()
	// Confirm legacy DB remained auto_vacuum=none because page_count > 0 before Open.
	lst, err := legacy.Stats(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if lst.AutoVacuum != "none" {
		t.Fatalf("legacy DB auto_vacuum = %q, want none", lst.AutoVacuum)
	}
	// Bloat then delete rows so freelist is large.
	for i := range 40 {
		tr := &v1.Trace{
			Id:        fmt.Sprintf("l-%03d", i),
			Route:     "chat",
			StartedAt: timestamppb.New(traceBase.Add(time.Duration(i) * time.Second)),
			Request:   mkIncompressible(uint32(i+100), 32*1024),
		}
		if err := legacy.PutTrace(ctx, "alice", tr); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := legacy.PruneTraces(ctx, traceBase.Add(time.Hour)); err != nil {
		t.Fatal(err)
	}
	_ = legacy.CheckpointTruncate(ctx)
	// Plant a fake pre-migrate backup file (in addition to any pre-baseline created by Open).
	bakPath := legacyPath + ".pre-migrate.20260101T000000"
	if err := os.WriteFile(bakPath, make([]byte, 4096), 0o600); err != nil {
		t.Fatal(err)
	}

	// InspectFile read-only check.
	insp, err := InspectFile(ctx, legacyPath)
	if err != nil {
		t.Fatal(err)
	}
	if insp.AutoVacuum != "none" || len(insp.Backups) < 1 || insp.BackupBytes < 4096 {
		t.Fatalf("InspectFile = %+v", insp)
	}

	res, err := legacy.Compact(ctx, CompactOptions{EnableIncremental: true, PruneBackups: true})
	if err != nil {
		t.Fatal(err)
	}
	if !res.Vacuumed || !res.IncrementalEnabled || res.RemovedBackups != len(insp.Backups) || res.FreedBackupBytes != insp.BackupBytes {
		t.Fatalf("Compact result = %+v", res)
	}
	afterLegacy, err := legacy.Stats(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if afterLegacy.AutoVacuum != "incremental" {
		t.Fatalf("after Compact auto_vacuum = %q, want incremental", afterLegacy.AutoVacuum)
	}
	if afterLegacy.FileBytes >= res.BeforeBytes/2 {
		t.Fatalf("expected legacy DB to shrink: before=%d after=%d", res.BeforeBytes, afterLegacy.FileBytes)
	}
}

func TestTrimAndPruneTaskLogs(t *testing.T) {
	ctx := context.Background()
	d, _ := open(t)

	task := &v1.Task{
		Id:        "task-big",
		Kind:      "build",
		Title:     "build runtime",
		State:     v1.TaskState_TASK_STATE_SUCCEEDED,
		CreatedAt: timestamppb.New(traceBase),
	}
	if err := d.PutTask(ctx, task); err != nil {
		t.Fatal(err)
	}
	lines := make([]string, 50)
	for i := range lines {
		lines[i] = fmt.Sprintf("line-%02d", i)
	}
	if err := d.AppendTaskLogs(ctx, task.Id, 0, lines); err != nil {
		t.Fatal(err)
	}

	removed, err := d.PruneTaskLogs(ctx, 10)
	if err != nil {
		t.Fatal(err)
	}
	if removed != 40 {
		t.Fatalf("PruneTaskLogs removed %d, want 40", removed)
	}
	_, kept, err := d.GetTask(ctx, task.Id)
	if err != nil {
		t.Fatal(err)
	}
	if len(kept) != 10 || kept[0] != "line-40" || kept[9] != "line-49" {
		t.Fatalf("kept logs = %v, want line-40..line-49", kept)
	}
}
