package requestcontrol

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"

	"github.com/lotekrelay/nebu/pkg/datalayer"
	"github.com/lotekrelay/nebu/pkg/scheduling/framework"
)

// vLLM's NIXL connector, the prefill answer's kv_transfer_params sent on to decode
const HandoffNIXL = "nixl"

func init() {
	RegisterHandoff(HandoffNIXL, func() Handoff { return nixl{} })
}

// The vLLM handoff, the prefill seat answering with connector parameters the decode request carries
type nixl struct{}

func (nixl) TypedName() framework.TypedName {
	return framework.TypedName{Type: HandoffNIXL, Name: HandoffNIXL}
}

func (nixl) Relay(ctx context.Context, r Relay, prefill, decode []datalayer.Endpoint) (*http.Response, datalayer.Endpoint, error) {
	pbody, err := withFields(r.Path(), r.Body(), map[string]any{
		"max_tokens": 1, "max_completion_tokens": 1, "stream": false,
		"kv_transfer_params": map[string]any{"do_remote_decode": true, "do_remote_prefill": false, "remote_engine_id": nil, "remote_block_ids": nil, "remote_host": nil, "remote_port": nil},
	})
	if err != nil {
		return nil, nil, err
	}
	answer, err := r.Whole(ctx, pbody, prefill)
	if err != nil {
		return nil, nil, r.PrefillFailed(err)
	}
	var probe struct {
		KV map[string]any `json:"kv_transfer_params"`
	}
	if err := json.Unmarshal(answer, &probe); err != nil || probe.KV == nil {
		return nil, nil, r.PrefillFailed(errors.New("the prefill seat answered without kv_transfer_params"))
	}
	probe.KV["do_remote_prefill"], probe.KV["do_remote_decode"] = true, false
	dbody, err := withFields(r.Path(), r.Body(), map[string]any{"kv_transfer_params": probe.KV})
	if err != nil {
		return nil, nil, err
	}
	r.Relayed(RelayBoth, dbody)
	return r.Send(ctx, dbody, decode)
}
