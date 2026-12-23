package services

import (
	"context"
	"errors"
	"net/http"

	"connectrpc.com/connect"
	"github.com/lotekrelay/nebu/internal/auth"
	"github.com/lotekrelay/nebu/internal/db"
	"github.com/lotekrelay/nebu/internal/morpheus"
	v1 "github.com/lotekrelay/nebu/pkg/proto/nebu/v1"
	"github.com/lotekrelay/nebu/pkg/proto/nebu/v1/nebuv1connect"
)

var _ nebuv1connect.MorpheusServiceHandler = (*MorpheusService)(nil)

// Serves daemon-managed Morpheus operator sessions, live streaming, and persisted history.
type MorpheusService struct {
	morpheus *morpheus.Manager
	guard    *auth.Guard
}

func NewMorpheusService(m *morpheus.Manager, guard *auth.Guard) *MorpheusService {
	return &MorpheusService{morpheus: m, guard: guard}
}

func (s *MorpheusService) identity(h http.Header) auth.Identity {
	if s.guard == nil {
		return auth.Identity{}
	}
	id, _ := s.guard.Identify(h)
	return id
}

func wrapMorpheus(err error) error {
	switch {
	case err == nil:
		return nil
	case errors.Is(err, morpheus.ErrNotFound), db.IsNotFound(err):
		return connect.NewError(connect.CodeNotFound, err)
	case errors.Is(err, morpheus.ErrInvalid), errors.Is(err, db.ErrInvalidCursor):
		return connect.NewError(connect.CodeInvalidArgument, err)
	case errors.Is(err, morpheus.ErrBusy):
		return connect.NewError(connect.CodeFailedPrecondition, err)
	}
	return wrap(err)
}

func replyMorpheus[R any](msg *R, err error) (*connect.Response[R], error) {
	if err != nil {
		return nil, wrapMorpheus(err)
	}
	return connect.NewResponse(msg), nil
}

func (s *MorpheusService) ListMorpheusSessions(ctx context.Context, req *connect.Request[v1.ListMorpheusSessionsRequest]) (*connect.Response[v1.ListMorpheusSessionsResponse], error) {
	sessions, next, err := s.morpheus.List(ctx, s.identity(req.Header()), req.Msg)
	return replyMorpheus(&v1.ListMorpheusSessionsResponse{Sessions: sessions, NextCursor: next}, err)
}

func (s *MorpheusService) GetMorpheusSession(ctx context.Context, req *connect.Request[v1.GetMorpheusSessionRequest]) (*connect.Response[v1.GetMorpheusSessionResponse], error) {
	session, err := s.morpheus.Get(ctx, s.identity(req.Header()), req.Msg.GetId())
	return replyMorpheus(&v1.GetMorpheusSessionResponse{Session: session}, err)
}

func (s *MorpheusService) SendMorpheusMessage(ctx context.Context, req *connect.Request[v1.SendMorpheusMessageRequest]) (*connect.Response[v1.SendMorpheusMessageResponse], error) {
	session, err := s.morpheus.Send(ctx, s.identity(req.Header()), req.Msg)
	return replyMorpheus(&v1.SendMorpheusMessageResponse{Session: session}, err)
}

func (s *MorpheusService) WatchMorpheusSession(ctx context.Context, req *connect.Request[v1.WatchMorpheusSessionRequest], stream *connect.ServerStream[v1.WatchMorpheusSessionResponse]) error {
	return wrapMorpheus(s.morpheus.Watch(ctx, s.identity(req.Header()), req.Msg.GetId(), func(ev *v1.MorpheusEvent) error {
		return stream.Send(&v1.WatchMorpheusSessionResponse{Event: ev})
	}))
}

func (s *MorpheusService) ApproveMorpheusToolCall(ctx context.Context, req *connect.Request[v1.ApproveMorpheusToolCallRequest]) (*connect.Response[v1.ApproveMorpheusToolCallResponse], error) {
	session, err := s.morpheus.Approve(ctx, s.identity(req.Header()), req.Msg)
	return replyMorpheus(&v1.ApproveMorpheusToolCallResponse{Session: session}, err)
}

func (s *MorpheusService) StopMorpheusSession(ctx context.Context, req *connect.Request[v1.StopMorpheusSessionRequest]) (*connect.Response[v1.StopMorpheusSessionResponse], error) {
	return replyMorpheus(&v1.StopMorpheusSessionResponse{}, s.morpheus.Stop(ctx, s.identity(req.Header()), req.Msg.GetId()))
}

func (s *MorpheusService) CloseMorpheusSession(ctx context.Context, req *connect.Request[v1.CloseMorpheusSessionRequest]) (*connect.Response[v1.CloseMorpheusSessionResponse], error) {
	return replyMorpheus(&v1.CloseMorpheusSessionResponse{}, s.morpheus.CloseLive(ctx, s.identity(req.Header()), req.Msg.GetId()))
}

func (s *MorpheusService) RetryMorpheusTurn(ctx context.Context, req *connect.Request[v1.RetryMorpheusTurnRequest]) (*connect.Response[v1.RetryMorpheusTurnResponse], error) {
	session, err := s.morpheus.Retry(ctx, s.identity(req.Header()), req.Msg)
	return replyMorpheus(&v1.RetryMorpheusTurnResponse{Session: session}, err)
}

func (s *MorpheusService) RenameMorpheusSession(ctx context.Context, req *connect.Request[v1.RenameMorpheusSessionRequest]) (*connect.Response[v1.RenameMorpheusSessionResponse], error) {
	session, err := s.morpheus.Rename(ctx, s.identity(req.Header()), req.Msg.GetId(), req.Msg.GetTitle())
	return replyMorpheus(&v1.RenameMorpheusSessionResponse{Session: session}, err)
}

func (s *MorpheusService) DeleteMorpheusSession(ctx context.Context, req *connect.Request[v1.DeleteMorpheusSessionRequest]) (*connect.Response[v1.DeleteMorpheusSessionResponse], error) {
	return replyMorpheus(&v1.DeleteMorpheusSessionResponse{}, s.morpheus.Delete(ctx, s.identity(req.Header()), req.Msg.GetId()))
}
