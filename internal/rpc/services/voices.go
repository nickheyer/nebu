package services

import (
	"context"
	"net/http"

	"connectrpc.com/connect"
	"github.com/lotekrelay/nebu/internal/auth"
	"github.com/lotekrelay/nebu/internal/chats"
	"github.com/lotekrelay/nebu/internal/db"
	"github.com/lotekrelay/nebu/internal/voices"
	v1 "github.com/lotekrelay/nebu/pkg/proto/nebu/v1"
	"github.com/lotekrelay/nebu/pkg/proto/nebu/v1/nebuv1connect"
)

var _ nebuv1connect.VoiceServiceHandler = (*VoiceService)(nil)

// The gateway's ready routes that speak and that transcribe.
type SpeechRoutes interface {
	SpeechRoutes() []*v1.SpeechRoute
	Transcribers() []*v1.TranscriptionRoute
	// The routes a request naming none is served by, empty when nothing is ready to
	DefaultSpeechRoute() string
	DefaultTranscriptionRoute() string
}

// Serves each account's voices and the ones shared with everyone
type VoiceService struct {
	voices *voices.Manager
	routes SpeechRoutes
	guard  *auth.Guard
}

func NewVoiceService(m *voices.Manager, routes SpeechRoutes, guard *auth.Guard) *VoiceService {
	return &VoiceService{voices: m, routes: routes, guard: guard}
}

// The account behind the request's credential, and whether it may share voices with every account
func (s *VoiceService) caller(h http.Header) (db.ChatOwner, bool) {
	id, _ := s.guard.Identify(h)
	return chats.OwnerOf(id), !s.guard.Enabled() || id.Allows(v1.Scope_SCOPE_OPERATE)
}

func (s *VoiceService) ListVoices(ctx context.Context, req *connect.Request[v1.ListVoicesRequest]) (*connect.Response[v1.ListVoicesResponse], error) {
	owner, _ := s.caller(req.Header())
	list, err := s.voices.List(ctx, owner)
	if err != nil {
		return nil, wrap(err)
	}
	list = match(list, req.Msg.GetQuery(), func(v *v1.Voice) []string { return []string{v.GetName(), v.GetModel(), v.GetDescription()} })
	return reply(&v1.ListVoicesResponse{Voices: list}, nil)
}

func (s *VoiceService) GetVoice(ctx context.Context, req *connect.Request[v1.GetVoiceRequest]) (*connect.Response[v1.GetVoiceResponse], error) {
	owner, _ := s.caller(req.Header())
	v, err := s.voices.Get(ctx, owner, req.Msg.GetId())
	return reply(&v1.GetVoiceResponse{Voice: v}, err)
}

func (s *VoiceService) CreateVoice(ctx context.Context, req *connect.Request[v1.CreateVoiceRequest]) (*connect.Response[v1.CreateVoiceResponse], error) {
	owner, share := s.caller(req.Header())
	v, err := s.voices.Create(voices.WithCallerHeaders(ctx, req.Header()), owner, req.Msg.GetVoice(), req.Msg.GetSample(), req.Msg.GetText(), share)
	return reply(&v1.CreateVoiceResponse{Voice: v}, err)
}

func (s *VoiceService) UpdateVoice(ctx context.Context, req *connect.Request[v1.UpdateVoiceRequest]) (*connect.Response[v1.UpdateVoiceResponse], error) {
	owner, share := s.caller(req.Header())
	v, err := s.voices.Update(voices.WithCallerHeaders(ctx, req.Header()), owner, req.Msg.GetVoice(), req.Msg.GetSample(), share)
	return reply(&v1.UpdateVoiceResponse{Voice: v}, err)
}

func (s *VoiceService) DeleteVoice(ctx context.Context, req *connect.Request[v1.DeleteVoiceRequest]) (*connect.Response[v1.DeleteVoiceResponse], error) {
	owner, _ := s.caller(req.Header())
	return reply(&v1.DeleteVoiceResponse{}, s.voices.Delete(ctx, owner, req.Msg.GetId()))
}

func (s *VoiceService) GetVoiceSample(ctx context.Context, req *connect.Request[v1.GetVoiceSampleRequest]) (*connect.Response[v1.GetVoiceSampleResponse], error) {
	owner, _ := s.caller(req.Header())
	sample, data, err := s.voices.Sample(ctx, owner, req.Msg.GetId())
	return reply(&v1.GetVoiceSampleResponse{Sample: sample, Data: data}, err)
}

func (s *VoiceService) PreviewVoice(ctx context.Context, req *connect.Request[v1.PreviewVoiceRequest]) (*connect.Response[v1.PreviewVoiceResponse], error) {
	owner, _ := s.caller(req.Header())
	clip, sample, err := s.voices.Preview(voices.WithCallerHeaders(ctx, req.Header()), owner, req.Msg.GetVoice(), req.Msg.GetSample(), req.Msg.GetText())
	return reply(&v1.PreviewVoiceResponse{Audio: clip, Sample: sample}, err)
}

func (s *VoiceService) TranscribeSample(ctx context.Context, req *connect.Request[v1.TranscribeSampleRequest]) (*connect.Response[v1.TranscribeSampleResponse], error) {
	text, sample, model, err := s.voices.Transcribe(voices.WithCallerHeaders(ctx, req.Header()), req.Msg.GetSample(), req.Msg.GetLanguage())
	return reply(&v1.TranscribeSampleResponse{Text: text, Sample: sample, Model: model}, err)
}

func (s *VoiceService) ListSpeechRoutes(context.Context, *connect.Request[v1.ListSpeechRoutesRequest]) (*connect.Response[v1.ListSpeechRoutesResponse], error) {
	out := &v1.ListSpeechRoutesResponse{}
	if s.routes != nil {
		out.Speech, out.Transcribers = s.routes.SpeechRoutes(), s.routes.Transcribers()
		out.DefaultSpeech, out.DefaultTranscription = s.routes.DefaultSpeechRoute(), s.routes.DefaultTranscriptionRoute()
	}
	if s.voices != nil && s.voices.Defaults != nil {
		out.DefaultVoice = s.voices.Defaults().GetVoice()
	}
	return reply(out, nil)
}
