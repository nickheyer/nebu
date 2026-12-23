package requestcontrol

import (
	"context"
	"encoding/binary"
	"fmt"
	"io"
	"math/rand/v2"
	"net/http"
	"strconv"

	"github.com/lotekrelay/nebu/pkg/datalayer"
	"github.com/lotekrelay/nebu/pkg/scheduling/framework"
)

const (
	// SGLang's bootstrap room, both seats taking the request at once with the prefill seat's bootstrap address
	HandoffSGLangBootstrap = "sglang-bootstrap"
	// The label a prefill endpoint carries its SGLang bootstrap port under
	LabelBootstrapPort = "bootstrap-port"
)

func init() {
	RegisterHandoff(HandoffSGLangBootstrap, func() Handoff { return bootstrap{} })
}

// The SGLang handoff, both seats taking the request at once with the prefill seat's bootstrap address and room
type bootstrap struct{}

func (bootstrap) TypedName() framework.TypedName {
	return framework.TypedName{Type: HandoffSGLangBootstrap, Name: HandoffSGLangBootstrap}
}

func (bootstrap) Relay(ctx context.Context, r Relay, prefill, decode []datalayer.Endpoint) (*http.Response, datalayer.Endpoint, error) {
	seat := prefill[0]
	port, err := strconv.Atoi(seat.Labels()[LabelBootstrapPort])
	if err != nil || port <= 0 {
		return nil, nil, r.PrefillFailed(fmt.Errorf("prefill seat %s carries no %s label", seat.Address(), LabelBootstrapPort))
	}
	var b [8]byte
	binary.LittleEndian.PutUint64(b[:], rand.Uint64())
	fields := map[string]any{"bootstrap_host": seat.Address().Host, "bootstrap_port": port, "bootstrap_room": binary.LittleEndian.Uint64(b[:]) >> 1}
	dbody, err := withFields(r.Path(), r.Body(), fields)
	if err != nil {
		return nil, nil, err
	}
	fields["stream"], fields["max_tokens"], fields["max_completion_tokens"] = false, 1, 1
	pbody, err := withFields(r.Path(), r.Body(), fields)
	if err != nil {
		return nil, nil, err
	}
	pctx, pcancel := context.WithTimeout(ctx, HandoffTimeout)
	defer pcancel()
	prefilled := make(chan error, 1)
	go func() {
		_, err := r.Beside(pctx, pbody, seat)
		prefilled <- err
	}()
	dctx, dcancel := context.WithCancel(ctx)
	resp, ep, err := r.Send(dctx, dbody, decode)
	perr := <-prefilled
	if err != nil {
		dcancel()
		return nil, nil, err
	}
	if perr != nil {
		resp.Body.Close()
		dcancel()
		return nil, nil, r.PrefillFailed(perr)
	}
	context.AfterFunc(ctx, dcancel)
	resp.Body = &cancelBody{ReadCloser: resp.Body, cancel: dcancel}
	r.Relayed(RelayBoth, dbody)
	return resp, ep, nil
}

// Cancels a request's context once its body is closed
type cancelBody struct {
	io.ReadCloser
	cancel context.CancelFunc
}

func (b *cancelBody) Close() error {
	err := b.ReadCloser.Close()
	b.cancel()
	return err
}
