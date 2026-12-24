package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/lotekrelay/nebu/internal/db"
	v1 "github.com/lotekrelay/nebu/pkg/proto/nebu/v1"
	"google.golang.org/protobuf/types/known/timestamppb"
)

func TestDBStatsAndCompactCLI(t *testing.T) {
	dir := t.TempDir()
	dbPath := filepath.Join(dir, "nebu.db")
	store, err := db.Open(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	old := time.Now().Add(-72 * time.Hour)
	for i := range 20 {
		tr := &v1.Trace{
			Id:        fmt.Sprintf("tr-%02d", i),
			Route:     "chat",
			Kind:      v1.TraceKind_TRACE_KIND_CHAT,
			StartedAt: timestamppb.New(old.Add(time.Duration(i) * time.Minute)),
			Request:   strings.Repeat("prompt payload ", 4000),
			Response:  strings.Repeat("reply payload ", 4000),
		}
		if err := store.PutTrace(ctx, "alice", tr); err != nil {
			t.Fatal(err)
		}
	}
	if err := store.Close(); err != nil {
		t.Fatal(err)
	}

	var stdout, stderr bytes.Buffer
	code := Main([]string{"--json", "db", "stats", "--file", dbPath}, &stdout, &stderr)
	if code != 0 {
		t.Fatalf("db stats exit=%d stderr=%s", code, stderr.String())
	}
	var st db.StorageStats
	if err := json.Unmarshal(stdout.Bytes(), &st); err != nil {
		t.Fatalf("parse db stats json: %v\n%s", err, stdout.String())
	}
	if st.TraceRows != 20 || st.TraceBodyRows != 20 {
		t.Fatalf("unexpected stats: traces=%d bodyRows=%d", st.TraceRows, st.TraceBodyRows)
	}

	stdout.Reset()
	stderr.Reset()
	code = Main([]string{"--json", "db", "compact", "--file", dbPath, "--prune-bodies", "24h", "--full"}, &stdout, &stderr)
	if code != 0 {
		t.Fatalf("db compact exit=%d stderr=%s", code, stderr.String())
	}
	var out dbCompactOutput
	if err := json.Unmarshal(stdout.Bytes(), &out); err != nil {
		t.Fatalf("parse db compact json: %v\n%s", err, stdout.String())
	}
	if out.StrippedBodies != 20 || out.Compact == nil || !out.Compact.Vacuumed {
		t.Fatalf("unexpected compact result: %+v", out)
	}
}
