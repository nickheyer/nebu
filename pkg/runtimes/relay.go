package runtimes

import (
	"fmt"
	"net"
	"regexp"
	"strconv"
	"time"

	"github.com/lotekrelay/nebu/pkg/estimate"
	"github.com/lotekrelay/nebu/pkg/formats/relay"
	v1 "github.com/lotekrelay/nebu/pkg/proto/nebu/v1"
	"github.com/lotekrelay/nebu/pkg/text"
	"github.com/lotekrelay/nebu/pkg/triage"
)

// Relay serves a provider's models through nebu's own relay, one runtime per API since the gateway picks its codec by runtime id
type Relay struct {
	BaseRuntime
	Speaks v1.ApiFlavor
}

// The relay of each API
func relays() []Runtime {
	return []Runtime{Relay{Speaks: v1.ApiFlavor_API_FLAVOR_OPENAI}, Relay{Speaks: v1.ApiFlavor_API_FLAVOR_ANTHROPIC}}
}

func (r Relay) ID() string { return "relay-" + text.Enum(r.Speaks) }

func (r Relay) Name() string { return "Relay (" + r.apiName() + " API)" }

func (r Relay) Description() string {
	return "Serves a provider's models over the " + r.apiName() + " API, each request carrying the caller's own credential"
}

func (r Relay) apiName() string {
	if r.Speaks == v1.ApiFlavor_API_FLAVOR_ANTHROPIC {
		return "Anthropic"
	}
	return "OpenAI"
}

func (r Relay) Formats() []string       { return []string{text.Enum(r.Speaks)} }
func (Relay) Kind() v1.ModelKind        { return v1.ModelKind_MODEL_KIND_LANGUAGE }
func (r Relay) API() v1.ApiFlavor       { return r.Speaks }
func (Relay) Remote() bool              { return true }
func (Relay) StopGrace() time.Duration  { return 5 * time.Second }
func (Relay) Policy() *estimate.Policy  { return nil }

// The nebu binary itself, which the daemon adopts at start
func (Relay) Methods() []Method {
	return []Method{{ID: "adopt", Description: "The nebu binary, adopted by the daemon at start", Kind: v1.InstallKind_INSTALL_KIND_ADOPTED, Binaries: []string{"nebu"}}}
}

// Runs nebu relay toward the endpoint and model id the stored reference names
func (r Relay) Launch(in Launch) (*Command, error) {
	meta := in.Descriptor.GetMetadata()
	endpoint, model := meta[relay.KeyEndpoint], meta[relay.KeyModel]
	if endpoint == "" || model == "" {
		return nil, fmt.Errorf("%w: the stored model names no endpoint or model id, pull it again", ErrParam)
	}
	if api := meta[relay.KeyAPI]; api != text.Enum(r.Speaks) {
		return nil, fmt.Errorf("%w: the stored model is served over the %s API, run it on relay-%s", ErrParam, api, api)
	}
	args := []string{"relay", "--listen", net.JoinHostPort(in.Host, strconv.Itoa(in.Port)), "--upstream", endpoint, "--model", model, "--served", in.Name}
	return &Command{Command: in.Install.Path, Args: args, Env: map[string]string{}, Params: map[string]string{}}, nil
}

func (Relay) Health() Health {
	return Health{Path: "/health", Interval: 5 * time.Second, SlowAfter: 30 * time.Second}
}

func (r Relay) LaunchSeat(in Launch) (*Command, error) { return seatLaunch(r, in, false) }

// The context and reasoning efforts the provider reports, text in and out
func (Relay) Inventory(in Launch, _ map[string]string) (*v1.RuntimeInventory, error) {
	inv := &v1.RuntimeInventory{ContextLength: uint32(trained(in)), Modalities: []string{"text"}}
	meta := in.Descriptor.GetMetadata()
	listed, standard := relay.Efforts(meta)
	toggle := relay.Toggle(meta)
	if len(listed) > 0 || toggle {
		rc := &v1.ReasoningCapabilities{ReadsEffort: len(listed) > 0, DefaultEffort: standard, Toggle: toggle}
		about := map[string]string{}
		for _, l := range listed {
			rc.Efforts = append(rc.Efforts, l.Level)
			if l.Description != "" {
				about[l.Level] = l.Description
			}
		}
		if len(about) > 0 {
			rc.EffortDescriptions = about
		}
		inv.Reasoning = rc
	}
	return inv, nil
}

// Go names the address it could not bind
var goBindRe = regexp.MustCompile(`listen tcp [^ ]*:(\d+): bind: address already in use`)

func (Relay) PortRule() triage.Rule {
	return triage.Rule{
		ID:      portRuleID,
		Summary: "the relay found its port taken by another process",
		Hint:    "reserve another port and launch again",
		Match: func(line string) (map[string]string, bool) {
			if m := goBindRe.FindStringSubmatch(line); m != nil {
				return map[string]string{"port": m[1]}, true
			}
			return nil, false
		},
	}
}
