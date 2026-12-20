package services

import (
	"context"
	"errors"

	"connectrpc.com/connect"

	"github.com/nickheyer/nebu/internal/bench"
	v1 "github.com/nickheyer/nebu/pkg/proto/nebu/v1"
	"github.com/nickheyer/nebu/pkg/proto/nebu/v1/nebuv1connect"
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
	return replyBench(&v1.RunBenchmarkResponse{Benchmark: run, Task: task}, err)
}

// ListBenchmarks returns persisted benchmark runs newest first with cursor pagination.
func (s *BenchmarkService) ListBenchmarks(ctx context.Context, req *connect.Request[v1.ListBenchmarksRequest]) (*connect.Response[v1.ListBenchmarksResponse], error) {
	if s.benchmarks == nil {
		return nil, benchUnavailable()
	}
	runs, next, err := s.benchmarks.List(ctx, req.Msg)
	return replyBench(&v1.ListBenchmarksResponse{Benchmarks: runs, NextCursor: next}, err)
}

// GetBenchmark fetches one persisted benchmark run by ID.
func (s *BenchmarkService) GetBenchmark(ctx context.Context, req *connect.Request[v1.GetBenchmarkRequest]) (*connect.Response[v1.GetBenchmarkResponse], error) {
	if s.benchmarks == nil {
		return nil, benchUnavailable()
	}
	run, err := s.benchmarks.Get(ctx, req.Msg.GetId())
	return replyBench(&v1.GetBenchmarkResponse{Benchmark: run}, err)
}

// DeleteBenchmark removes one finished benchmark run by ID.
func (s *BenchmarkService) DeleteBenchmark(ctx context.Context, req *connect.Request[v1.DeleteBenchmarkRequest]) (*connect.Response[v1.DeleteBenchmarkResponse], error) {
	if s.benchmarks == nil {
		return nil, benchUnavailable()
	}
	run, err := s.benchmarks.Delete(ctx, req.Msg.GetId())
	return replyBench(&v1.DeleteBenchmarkResponse{Benchmark: run}, err)
}

// CompareBenchmarks computes an A/B comparison between baseline and candidate runs.
func (s *BenchmarkService) CompareBenchmarks(ctx context.Context, req *connect.Request[v1.CompareBenchmarksRequest]) (*connect.Response[v1.CompareBenchmarksResponse], error) {
	if s.benchmarks == nil {
		return nil, benchUnavailable()
	}
	cmp, err := s.benchmarks.Compare(ctx, req.Msg.GetBaselineId(), req.Msg.GetCandidateId())
	return replyBench(&v1.CompareBenchmarksResponse{Comparison: cmp}, err)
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
	case errors.Is(err, bench.ErrBenchmark):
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
