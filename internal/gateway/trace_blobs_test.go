package gateway

import (
	"context"
	"encoding/base64"
	"log/slog"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/lotekrelay/nebu/internal/db"
	"github.com/lotekrelay/nebu/pkg/events"
	v1 "github.com/lotekrelay/nebu/pkg/proto/nebu/v1"
	"google.golang.org/protobuf/types/known/timestamppb"
)

type staticClock time.Time

func (c staticClock) Now() time.Time { return time.Time(c) }

func TestStripTraceBlobs(t *testing.T) {
	rawPNG := make([]byte, 1024)
	for i := range rawPNG {
		rawPNG[i] = byte(i)
	}
	b64 := base64.StdEncoding.EncodeToString(rawPNG)

	cases := []struct {
		name     string
		in       string
		wantSub  string
		wantGone string
	}{
		{
			name:     "openai vision data URL",
			in:       `{"model":"v","messages":[{"role":"user","content":[{"type":"image_url","image_url":{"url":"data:image/png;base64,` + b64 + `"}}]}]}`,
			wantSub:  `(image/png, 1024 bytes)`,
			wantGone: b64[:64],
		},
		{
			name:     "anthropic base64 image block",
			in:       `{"model":"c","messages":[{"role":"user","content":[{"type":"image","source":{"type":"base64","media_type":"image/jpeg","data":"` + b64 + `"}}]}]}`,
			wantSub:  `(image/jpeg, 1024 bytes)`,
			wantGone: b64[:64],
		},
		{
			name:     "openai input_audio",
			in:       `{"model":"a","messages":[{"role":"user","content":[{"type":"input_audio","input_audio":{"data":"` + b64 + `","format":"wav"}}]}]}`,
			wantSub:  `(audio/wav, 1024 bytes)`,
			wantGone: b64[:64],
		},
		{
			name:     "image generation b64_json response",
			in:       `{"created":1,"data":[{"b64_json":"` + b64 + `"}]}`,
			wantSub:  `(base64, 1024 bytes)`,
			wantGone: b64[:64],
		},
		{
			name:     "media ref_images array",
			in:       `{"prompt":"cat","ref_images":["https://example.com/a.png","` + b64 + `"]}`,
			wantSub:  `https://example.com/a.png`,
			wantGone: b64[:64],
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := string(stripTraceBlobs([]byte(tc.in)))
			if !strings.Contains(got, tc.wantSub) {
				t.Fatalf("got %s, want substring %q", got, tc.wantSub)
			}
			if strings.Contains(got, tc.wantGone) {
				t.Fatalf("blob was not scrubbed from %s", got)
			}
		})
	}

	// Plain chat JSON without blobs returns the same slice untouched.
	plain := []byte(`{"model":"qwen","messages":[{"role":"user","content":"hello world"}]}`)
	if got := stripTraceBlobs(plain); string(got) != string(plain) {
		t.Fatalf("plain payload altered: %s", got)
	}
}

func TestRecorderBodyRetentionBudgetAndMetadataOnly(t *testing.T) {
	ctx := context.Background()
	store, err := db.Open(filepath.Join(t.TempDir(), "nebu.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { store.Close() })

	now := time.Date(2026, 12, 24, 12, 0, 0, 0, time.UTC)
	clk := staticClock(now)

	// 1. Metadata-only mode drops bodies and tool payloads while preserving metadata.
	metaRec := newRecorder(store, events.New(), slog.New(slog.DiscardHandler), clk, 8)
	metaRec.setPolicy(tracePolicy{retention: 24 * time.Hour, bodyRetention: -1})
	tr := &v1.Trace{
		Id:        "meta-1",
		Route:     "chat",
		StartedAt: timestamppb.New(now),
		Request:   `{"messages":[{"role":"user","content":"secret body"}]}`,
		Response:  "secret response",
		ToolCalls: []*v1.TraceToolCall{{Id: "c1", Name: "search", Arguments: `{"q":"x"}`, Result: "res"}},
	}
	metaRec.stopped = true
	metaRec.finish(tr, "alice", metaRec.start(tr, "alice"))
	gotMeta, err := store.GetTrace(ctx, "alice", false, "meta-1")
	if err != nil {
		t.Fatal(err)
	}
	if gotMeta.GetRequest() != "" || gotMeta.GetResponse() != "" || gotMeta.GetToolCalls()[0].GetResult() != "" {
		t.Fatalf("metadata-only mode kept bodies: %+v", gotMeta)
	}
	if gotMeta.GetRoute() != "chat" || gotMeta.GetToolCalls()[0].GetName() != "search" {
		t.Fatalf("metadata-only mode lost metadata: %+v", gotMeta)
	}

	// 2. Prune strips bodies older than bodyRetention while keeping metadata until retention.
	rec := newRecorder(store, events.New(), slog.New(slog.DiscardHandler), clk, 8)
	rec.setPolicy(tracePolicy{retention: 168 * time.Hour, bodyRetention: 24 * time.Hour, maxBytes: 1 << 30})
	oldTr := &v1.Trace{
		Id:        "old-48h",
		Route:     "chat",
		StartedAt: timestamppb.New(now.Add(-48 * time.Hour)),
		Request:   "old request body",
		Response:  "old response body",
	}
	freshTr := &v1.Trace{
		Id:        "fresh-1h",
		Route:     "chat",
		StartedAt: timestamppb.New(now.Add(-1 * time.Hour)),
		Request:   "fresh request body",
		Response:  "fresh response body",
	}
	if err := store.PutTrace(ctx, "alice", oldTr); err != nil {
		t.Fatal(err)
	}
	if err := store.PutTrace(ctx, "alice", freshTr); err != nil {
		t.Fatal(err)
	}
	rec.prune(168 * time.Hour)

	gotOld, err := store.GetTrace(ctx, "alice", false, "old-48h")
	if err != nil {
		t.Fatal(err)
	}
	if gotOld.GetRequest() != "" || gotOld.GetResponse() != "" {
		t.Fatalf("expected bodies stripped on 48h old trace, got req=%q resp=%q", gotOld.GetRequest(), gotOld.GetResponse())
	}
	gotFresh, err := store.GetTrace(ctx, "alice", false, "fresh-1h")
	if err != nil || gotFresh.GetRequest() != "fresh request body" {
		t.Fatalf("expected 1h trace bodies preserved, got %+v, err=%v", gotFresh, err)
	}
}
