package services

import (
	"context"
	"errors"

	"connectrpc.com/connect"

	"github.com/lotekrelay/nebu/internal/bench"
	v1 "github.com/lotekrelay/nebu/pkg/proto/nebu/v1"
	"github.com/lotekrelay/nebu/pkg/proto/nebu/v1/nebuv1connect"
)

var _ nebuv1connect.BenchmarkServiceHandler = (*BenchmarkService)(nil)

// BenchmarkService exposes online benchmarks, offline parameter sweeps, and comparisons over Connect.
type BenchmarkService struct {
	benchmarks *bench.Manager
}

// NewBenchmarkService constructs a BenchmarkService backed by m.
func NewBenchmarkService(m *bench.Manager) *BenchmarkService {
	return &BenchmarkService{benchmarks: m}
}

// RunBenchmark validates req and starts an online suite or offline sweep as a background task.
func (s *BenchmarkService) RunBenchmark(ctx context.Context, req *connect.Request[v1.RunBenchmarkRequest]) (*connect.Response[v1.RunBenchmarkResponse], error) {
	if s.benchmarks == nil {
		return nil, benchUnavailable()
	}
	run, task, err := s.benchmarks.Run(ctx, req.Msg)
	return replyBench(&v1.RunBenchmarkResponse{Benchmark: bench.Sanitize(run), Task: task}, err)
}

// PreviewBenchmark resolves commands, sweep points, inherited slot settings, defaults, affinity,
// and warnings without persisting or executing anything.
func (s *BenchmarkService) PreviewBenchmark(ctx context.Context, req *connect.Request[v1.PreviewBenchmarkRequest]) (*connect.Response[v1.PreviewBenchmarkResponse], error) {
	if s.benchmarks == nil {
		return nil, benchUnavailable()
	}
	resp, err := s.benchmarks.Preview(ctx, req.Msg)
	return replyBench(bench.SanitizePreview(resp), err)
}

// ListBenchmarks returns persisted benchmark runs newest first with cursor pagination.
func (s *BenchmarkService) ListBenchmarks(ctx context.Context, req *connect.Request[v1.ListBenchmarksRequest]) (*connect.Response[v1.ListBenchmarksResponse], error) {
	if s.benchmarks == nil {
		return nil, benchUnavailable()
	}
	runs, next, err := s.benchmarks.List(ctx, req.Msg)
	sanitized := make([]*v1.BenchmarkRun, len(runs))
	for i, r := range runs {
		sanitized[i] = bench.Sanitize(r)
	}
	return replyBench(&v1.ListBenchmarksResponse{Benchmarks: sanitized, NextCursor: next}, err)
}

// GetBenchmark fetches one persisted benchmark run by ID.
func (s *BenchmarkService) GetBenchmark(ctx context.Context, req *connect.Request[v1.GetBenchmarkRequest]) (*connect.Response[v1.GetBenchmarkResponse], error) {
	if s.benchmarks == nil {
		return nil, benchUnavailable()
	}
	run, err := s.benchmarks.Get(ctx, req.Msg.GetId())
	return replyBench(&v1.GetBenchmarkResponse{Benchmark: bench.Sanitize(run)}, err)
}

// DeleteBenchmark removes one finished benchmark run by ID.
func (s *BenchmarkService) DeleteBenchmark(ctx context.Context, req *connect.Request[v1.DeleteBenchmarkRequest]) (*connect.Response[v1.DeleteBenchmarkResponse], error) {
	if s.benchmarks == nil {
		return nil, benchUnavailable()
	}
	run, err := s.benchmarks.Delete(ctx, req.Msg.GetId())
	return replyBench(&v1.DeleteBenchmarkResponse{Benchmark: bench.Sanitize(run)}, err)
}

// CompareBenchmarks computes a normalized A/B comparison between baseline and candidate runs.
func (s *BenchmarkService) CompareBenchmarks(ctx context.Context, req *connect.Request[v1.CompareBenchmarksRequest]) (*connect.Response[v1.CompareBenchmarksResponse], error) {
	if s.benchmarks == nil {
		return nil, benchUnavailable()
	}
	cmp, err := s.benchmarks.CompareWithOptions(ctx, req.Msg.GetBaselineId(), req.Msg.GetCandidateId(), bench.CompareOptions{
		MatchDimensions: req.Msg.GetMatchDimensions(),
		IgnoreParams:    req.Msg.GetIgnoreParams(),
		BaselineFilter:  req.Msg.GetBaselineFilter(),
		CandidateFilter: req.Msg.GetCandidateFilter(),
	})
	if err != nil {
		return nil, wrapBench(err)
	}
	cmp = bench.SanitizeComparison(cmp)
	if req.Msg.GetCompact() {
		cmp = bench.CompactComparison(cmp)
	}
	if fields := req.Msg.GetFields(); len(fields) > 0 {
		cmp, err = bench.SelectComparisonFields(cmp, fields)
		if err != nil {
			return nil, wrapBench(err)
		}
	}
	return replyBench(&v1.CompareBenchmarksResponse{Comparison: cmp}, nil)
}

// GetBenchmarkTelemetry returns persisted hardware telemetry timeseries samples and phase spans.
func (s *BenchmarkService) GetBenchmarkTelemetry(ctx context.Context, req *connect.Request[v1.GetBenchmarkTelemetryRequest]) (*connect.Response[v1.GetBenchmarkTelemetryResponse], error) {
	if s.benchmarks == nil {
		return nil, benchUnavailable()
	}
	resp, err := s.benchmarks.Telemetry(ctx, req.Msg)
	return replyBench(resp, err)
}

// RankBenchmarks evaluates and ranks candidate configurations across one or more runs subject to constraints.
func (s *BenchmarkService) RankBenchmarks(ctx context.Context, req *connect.Request[v1.RankBenchmarksRequest]) (*connect.Response[v1.RankBenchmarksResponse], error) {
	if s.benchmarks == nil {
		return nil, benchUnavailable()
	}
	resp, err := s.benchmarks.Rank(ctx, req.Msg)
	return replyBench(resp, err)
}

// ExportBenchmark builds a reproducible redacted JSON or ZIP benchmark bundle.
func (s *BenchmarkService) ExportBenchmark(ctx context.Context, req *connect.Request[v1.ExportBenchmarkRequest]) (*connect.Response[v1.ExportBenchmarkResponse], error) {
	if s.benchmarks == nil {
		return nil, benchUnavailable()
	}
	resp, err := s.benchmarks.Export(ctx, req.Msg)
	return replyBench(resp, err)
}

func benchUnavailable() error {
	return connect.NewError(connect.CodeUnavailable, errors.New("benchmark service is unavailable"))
}

func wrapBench(err error) error {
	switch {
	case err == nil:
		return nil
	case errors.Is(err, bench.ErrUnknownBenchmark):
		return connect.NewError(connect.CodeNotFound, err)
	case errors.Is(err, bench.ErrBenchmarkBusy):
		return connect.NewError(connect.CodeFailedPrecondition, err)
	case errors.Is(err, bench.ErrBenchmark), errors.Is(err, bench.ErrInvalidField):
		return connect.NewError(connect.CodeInvalidArgument, err)
	}
	return wrap(err)
}

func replyBench[R any](msg *R, err error) (*connect.Response[R], error) {
	if err != nil {
		return nil, wrapBench(err)
	}
	return connect.NewResponse(msg), nil
}
