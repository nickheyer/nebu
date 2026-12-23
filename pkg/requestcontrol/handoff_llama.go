package requestcontrol

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"sync"

	"github.com/lotekrelay/nebu/pkg/datalayer"
	"github.com/lotekrelay/nebu/pkg/scheduling/framework"
)

const (
	// llama.cpp's saved slot file, decode answering while the prefill seat warms a spare decode slot
	HandoffLlamaSlot = "llamacpp-slot"
	// Where a llama.cpp server saves and restores slots
	slotsPath = "/slots/"
)

func init() {
	RegisterHandoff(HandoffLlamaSlot, func() Handoff { return &slotWarm{slots: newSlotPool()} })
}

// The llama.cpp handoff, decode answering at once while prefill warms a spare decode slot beside it
type slotWarm struct {
	slots *slotPool
}

func (*slotWarm) TypedName() framework.TypedName {
	return framework.TypedName{Type: HandoffLlamaSlot, Name: HandoffLlamaSlot}
}

func (h *slotWarm) Relay(ctx context.Context, r Relay, prefill, decode []datalayer.Endpoint) (*http.Response, datalayer.Endpoint, error) {
	resp, ep, err := r.Send(ctx, r.Body(), decode)
	if err != nil {
		return nil, nil, err
	}
	r.Relayed(RelayWarmPending, nil)
	done := make(chan error, 1)
	seat := prefill[0]
	go func() { done <- h.warm(r, seat, ep) }()
	resp.Body = &warmBody{ReadCloser: resp.Body, ctx: ctx, done: done, r: r, prefill: seat, decode: ep}
	return resp, ep, nil
}

// Prefills the prompt, saves the slot, moves its file to the decode node and restores it into a spare slot
func (h *slotWarm) warm(r Relay, prefill, decode datalayer.Endpoint) error {
	files := r.SlotFiles()
	if files == nil {
		return errors.New("this node belongs to no mesh, so no slot file can move between seats")
	}
	ctx, cancel := context.WithTimeout(context.Background(), HandoffTimeout)
	defer cancel()
	pseat, dseat := prefill.Labels()[datalayer.LabelInstance], decode.Labels()[datalayer.LabelInstance]
	ps, ok := h.slots.take(pseat, slotsOf(prefill))
	if !ok {
		return fmt.Errorf("%w on the prefill seat", errSlotsBusy)
	}
	defer h.slots.give(pseat, ps)
	ds, ok := h.slots.take(dseat, slotsOf(decode))
	if !ok {
		return fmt.Errorf("%w on the decode seat", errSlotsBusy)
	}
	defer h.slots.give(dseat, ds)
	pbody, err := withFields(r.Path(), r.Body(), map[string]any{"max_tokens": 1, "max_completion_tokens": 1, "stream": false, "id_slot": ps, "cache_prompt": true})
	if err != nil {
		return err
	}
	if err := r.Post(ctx, prefill, r.Path(), pbody); err != nil {
		return fmt.Errorf("prefill: %w", err)
	}
	file := "relay-" + r.TraceID() + ".bin"
	save, err := json.Marshal(map[string]string{"filename": file})
	if err != nil {
		return err
	}
	if err := r.Post(ctx, prefill, slotsPath+strconv.Itoa(ps)+"?action=save", save); err != nil {
		return fmt.Errorf("slot save: %w", err)
	}
	formation, from, to := prefill.Labels()[datalayer.LabelFormation], prefill.Labels()[datalayer.LabelNode], decode.Labels()[datalayer.LabelNode]
	moved := files.MoveSlotTo(ctx, formation, to, from, file)
	if from != to {
		dropSlotFile(r, files, from, formation, file)
	}
	if moved != nil {
		if from == to {
			dropSlotFile(r, files, to, formation, file)
		}
		return fmt.Errorf("slot move: %w", moved)
	}
	restored := r.Post(ctx, decode, slotsPath+strconv.Itoa(ds)+"?action=restore", save)
	dropSlotFile(r, files, to, formation, file)
	if restored != nil {
		return fmt.Errorf("slot restore: %w", restored)
	}
	return nil
}

// Removes a relay's slot file from a node on its own deadline
func dropSlotFile(r Relay, files SlotFiles, nodeID, formationID, file string) {
	ctx, cancel := context.WithTimeout(context.Background(), HandoffTimeout)
	defer cancel()
	if err := files.DropSlotOn(ctx, nodeID, formationID, file); err != nil {
		r.Warn("relay slot file not removed", "node", nodeID, "formation", formationID, "file", file, "err", err)
	}
}

// Decode's answer, whose close waits for the slot warm and records its outcome unless the request ends first
type warmBody struct {
	io.ReadCloser
	ctx             context.Context
	done            chan error
	r               Relay
	prefill, decode datalayer.Endpoint
	once            sync.Once
}

func (b *warmBody) Close() error {
	err := b.ReadCloser.Close()
	b.once.Do(func() {
		select {
		case werr := <-b.done:
			if werr != nil {
				b.warnFailed(werr)
				b.r.Relayed(RelayWarmFailed, nil)
				return
			}
			b.r.Relayed(RelayWarm, nil)
		case <-b.ctx.Done():
			go func() {
				if werr := <-b.done; werr != nil {
					b.warnFailed(werr)
				}
			}()
		}
	})
	return err
}

func (b *warmBody) warnFailed(err error) {
	b.r.Warn("relay slot warm failed", "prefill", b.prefill.Address().String(), "decode", b.decode.Address().String(), "err", err)
}

// Sequence slots an endpoint serves at once, from its capacity attribute
func slotsOf(ep datalayer.Endpoint) int {
	n, _ := datalayer.Attribute[int](ep, datalayer.CollectorCapacity)
	return max(n, 1)
}

// Returned when every slot of a llama.cpp relay seat has a warm in flight
var errSlotsBusy = errors.New("every relay slot is in use")

// Sequence slots in use on each llama.cpp relay seat, one warm per slot
type slotPool struct {
	mu   sync.Mutex
	used map[string]map[int]bool
}

func newSlotPool() *slotPool { return &slotPool{used: map[string]map[int]bool{}} }

// Takes a free slot of the seat's n, false when every one is in use
func (p *slotPool) take(seat string, n int) (int, bool) {
	p.mu.Lock()
	defer p.mu.Unlock()
	held, ok := p.used[seat]
	if !ok {
		held = map[int]bool{}
		p.used[seat] = held
	}
	for id := range max(n, 1) {
		if !held[id] {
			held[id] = true
			return id, true
		}
	}
	return 0, false
}

// Returns a slot to the seat
func (p *slotPool) give(seat string, id int) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if held, ok := p.used[seat]; ok {
		delete(held, id)
		if len(held) == 0 {
			delete(p.used, seat)
		}
	}
}
