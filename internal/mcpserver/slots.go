package mcpserver

import (
	"context"
	"fmt"
	"strings"

	"connectrpc.com/connect"
	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/lotekrelay/nebu/internal/instances"
	"github.com/lotekrelay/nebu/pkg/affinity"
	v1 "github.com/lotekrelay/nebu/pkg/proto/nebu/v1"
	"google.golang.org/protobuf/proto"
)

type aliasIn struct {
	Name          string `json:"name" jsonschema:"extra model name for the slot"`
	InheritSlotID string `json:"inherit_slot_id,omitempty" jsonschema:"slot id to take limits and tools from"`
}

type affinityIn struct {
	CPUPolicy         *string `json:"cpu_policy,omitempty" jsonschema:"none, gpu-local, or all"`
	MemoryPolicy      *string `json:"memory_policy,omitempty" jsonschema:"none, bind, preferred, or interleave"`
	PhysicalCoresOnly *bool   `json:"physical_cores_only,omitempty" jsonschema:"restrict CPU affinity to one logical CPU per physical core"`
	NumaNode          *string `json:"numa_node,omitempty" jsonschema:"auto (from GPU PCIe locality), or node ID/list such as 0 or 0,1"`
	CacheDomains      *string `json:"cache_domains,omitempty" jsonschema:"CCD/L3 cache domain IDs within the selected NUMA node(s), such as 0 or 0-3"`
	Strict            *bool   `json:"strict,omitempty" jsonschema:"fail launch when requested CPU affinity or memory policy cannot be applied"`
}

// apply overlays supplied affinity fields onto base, validates the result, and normalizes it.
func (in *affinityIn) apply(base *v1.Affinity) (*v1.Affinity, error) {
	if in == nil {
		return base, nil
	}
	aff := &v1.Affinity{}
	if base != nil {
		aff = proto.Clone(base).(*v1.Affinity)
	}
	if in.CPUPolicy != nil {
		p, err := affinity.ParseCPUPolicy(*in.CPUPolicy)
		if err != nil {
			return nil, err
		}
		aff.CpuPolicy = p
	}
	if in.MemoryPolicy != nil {
		p, err := affinity.ParseMemoryPolicy(*in.MemoryPolicy)
		if err != nil {
			return nil, err
		}
		aff.MemoryPolicy = p
	}
	if in.PhysicalCoresOnly != nil {
		aff.PhysicalCoresOnly = *in.PhysicalCoresOnly
	}
	if in.NumaNode != nil {
		aff.NumaNode = *in.NumaNode
	}
	if in.CacheDomains != nil {
		aff.CacheDomains = *in.CacheDomains
	}
	if in.Strict != nil {
		aff.Strict = *in.Strict
	}
	if err := affinity.Validate(aff); err != nil {
		return nil, err
	}
	return affinity.Normalize(aff), nil
}

type slotIn struct {
	Description   *string           `json:"description,omitempty"`
	RuntimeID     *string           `json:"runtime_id,omitempty" jsonschema:"runtime for every launch in the slot"`
	InstallID     *string           `json:"install_id,omitempty" jsonschema:"install for every launch in the slot"`
	Params        map[string]string `json:"params,omitempty" jsonschema:"Runtime parameters such as n_ctx and server environment variables as env.NAME. Supplied values update saved settings. Omitted settings are preserved. An empty value removes a setting."`
	ResetParams   bool              `json:"reset_params,omitempty" jsonschema:"Clear saved parameters before applying the supplied values"`
	Args          *string           `json:"args,omitempty" jsonschema:"extra arguments for the runtime's server command"`
	Placement     string            `json:"placement,omitempty" jsonschema:"auto, device, or host"`
	Affinity      *affinityIn       `json:"affinity,omitempty" jsonschema:"process-level CPU affinity, CCD/L3 cache domain, and NUMA memory placement policy; omitted fields are preserved on update"`
	DeviceIDs     []string          `json:"device_ids,omitempty" jsonschema:"devices the slot may use"`
	PoolBytes     map[string]uint64 `json:"pool_bytes,omitempty" jsonschema:"byte limit per memory pool, by pool id"`
	Policy        *policyIn         `json:"policy,omitempty"`
	ToolServers   []string          `json:"tool_servers,omitempty" jsonschema:"tool servers for requests on the slot's route"`
	MutatingTools *bool             `json:"mutating_tools,omitempty"`
	Aliases       []aliasIn         `json:"aliases,omitempty"`
}

type createSlotIn struct {
	Name string `json:"name" jsonschema:"model name clients send"`
	slotIn
}

type updateSlotIn struct {
	ID   string `json:"id" jsonschema:"slot id or name"`
	Name string `json:"name,omitempty" jsonschema:"new name"`
	slotIn
	Relaunch bool `json:"relaunch,omitempty" jsonschema:"launch the slot's model again with the new settings now, in place of waiting for its next launch"`
}

type relaunchSlotIn struct {
	ID         string `json:"id" jsonschema:"slot id or name"`
	DrainFirst bool   `json:"drain_first,omitempty" jsonschema:"stop a running model before the new launch even when both would fit side by side"`
}

type getSlotIn struct {
	ID string `json:"id" jsonschema:"slot id or name"`
	fullIn
}

type deleteSlotIn struct {
	ID    string `json:"id" jsonschema:"slot id or name"`
	Force bool   `json:"force,omitempty" jsonschema:"stop the running model first"`
}

// The placement a name stands for, the one held when empty
func placementOf(name string, held v1.Placement) (v1.Placement, error) {
	switch strings.ToLower(name) {
	case "":
		return held, nil
	case "auto":
		return v1.Placement_PLACEMENT_UNSPECIFIED, nil
	case "device":
		return v1.Placement_PLACEMENT_DEVICE, nil
	case "host":
		return v1.Placement_PLACEMENT_HOST, nil
	}
	return 0, fmt.Errorf("placement must be auto, device, or host, not %q", name)
}

// Lays the settings a call names over a slot's, each one it leaves out staying as it is
func (in slotIn) over(s *v1.Slot) error {
	placement, err := placementOf(in.Placement, s.GetPlacement())
	if err != nil {
		return err
	}
	s.Placement = placement
	if in.Affinity != nil {
		aff, err := in.Affinity.apply(s.GetAffinity())
		if err != nil {
			return err
		}
		s.Affinity = aff
	}
	if in.Description != nil {
		s.Description = *in.Description
	}
	if in.RuntimeID != nil {
		s.RuntimeId = *in.RuntimeID
	}
	if in.InstallID != nil {
		s.InstallId = *in.InstallID
	}
	if in.ResetParams {
		s.Params = nil
	}
	for name, value := range in.Params {
		if value == "" {
			delete(s.Params, name)
			continue
		}
		if s.Params == nil {
			s.Params = map[string]string{}
		}
		s.Params[name] = value
	}
	if in.Args != nil {
		s.Args = *in.Args
	}
	if in.DeviceIDs != nil {
		s.DeviceIds = in.DeviceIDs
	}
	if in.PoolBytes != nil {
		s.PoolBytes = in.PoolBytes
	}
	if p := in.Policy; p != nil {
		s.Policy = &v1.Policy{MaxInFlight: p.MaxInFlight, RequestsPerSecond: p.RequestsPerSecond, Burst: p.Burst, RequestTimeoutMs: p.RequestTimeoutMs, UpstreamTimeoutMs: p.UpstreamTimeoutMs}
	}
	if in.ToolServers != nil || in.MutatingTools != nil {
		profile := &v1.Profile{ToolServers: s.GetProfile().GetToolServers(), MutatingTools: s.GetProfile().GetMutatingTools()}
		if in.ToolServers != nil {
			profile.ToolServers = in.ToolServers
		}
		if in.MutatingTools != nil {
			profile.MutatingTools = *in.MutatingTools
		}
		s.Profile = profile
	}
	if in.Aliases != nil {
		s.Aliases = nil
		for _, a := range in.Aliases {
			s.Aliases = append(s.Aliases, &v1.SlotAlias{Name: a.Name, InheritSlotId: a.InheritSlotID})
		}
	}
	return nil
}

// Adds the tools creating, changing and deleting slots
func (n *nebu) addSlotTools(s *mcp.Server) {
	mcp.AddTool(s, &mcp.Tool{Name: "create_slot", Description: "Creates an empty slot, a named reservation of devices and memory"}, func(ctx context.Context, _ *mcp.CallToolRequest, in createSlotIn) (*mcp.CallToolResult, any, error) {
		slot := &v1.Slot{}
		if err := in.over(slot); err != nil {
			return nil, nil, err
		}
		req, err := checked(&v1.CreateSlotRequest{Name: in.Name, Description: slot.GetDescription(), DeviceIds: slot.GetDeviceIds(), RuntimeId: slot.GetRuntimeId(), InstallId: slot.GetInstallId(), Params: slot.GetParams(), Args: slot.GetArgs(), Placement: slot.GetPlacement(), Affinity: slot.GetAffinity(), PoolBytes: slot.GetPoolBytes(), Policy: slot.GetPolicy(), Profile: slot.GetProfile(), Aliases: slot.GetAliases()})
		if err != nil {
			return nil, nil, err
		}
		r, err := n.slots.CreateSlot(ctx, req)
		return n.as(false)(msgOf(r, err))
	})
	mcp.AddTool(s, &mcp.Tool{Name: "get_slot", Description: "Reads one slot with the settings it launches with and the instance in it", Annotations: &mcp.ToolAnnotations{ReadOnlyHint: true}}, func(ctx context.Context, _ *mcp.CallToolRequest, in getSlotIn) (*mcp.CallToolResult, any, error) {
		r, err := n.slots.GetSlot(ctx, connect.NewRequest(&v1.GetSlotRequest{Id: in.ID}))
		return n.as(in.Full)(msgOf(r, err))
	})
	mcp.AddTool(s, &mcp.Tool{Name: "update_slot", Description: "Updates the supplied slot settings and preserves the rest. Launch settings apply on the next launch. Set relaunch to apply them now and return the launch task."}, func(ctx context.Context, _ *mcp.CallToolRequest, in updateSlotIn) (*mcp.CallToolResult, any, error) {
		cur, err := n.slots.GetSlot(ctx, connect.NewRequest(&v1.GetSlotRequest{Id: in.ID}))
		if err != nil {
			return nil, nil, unwrap(err)
		}
		slot := proto.Clone(cur.Msg.GetSlot()).(*v1.Slot)
		if err := in.over(slot); err != nil {
			return nil, nil, err
		}
		req, err := checked(&v1.UpdateSlotRequest{Id: slot.GetId(), Name: in.Name, Description: slot.GetDescription(), DeviceIds: slot.GetDeviceIds(), MemoryBytes: slot.GetMemoryBytes(), RuntimeId: slot.GetRuntimeId(), InstallId: slot.GetInstallId(), Params: slot.GetParams(), Args: slot.GetArgs(), Placement: slot.GetPlacement(), Affinity: slot.GetAffinity(), PoolBytes: slot.GetPoolBytes(), Policy: slot.GetPolicy(), Profile: slot.GetProfile(), Aliases: slot.GetAliases()})
		if err != nil {
			return nil, nil, err
		}
		r, err := n.slots.UpdateSlot(ctx, req)
		if err != nil || !in.Relaunch {
			return n.as(false)(msgOf(r, err))
		}
		launched, err := n.relaunch(ctx, slot.GetId(), false)
		if err != nil {
			return nil, nil, fmt.Errorf("the settings are saved, but the launch did not start: %w", unwrap(err))
		}
		return n.as(false)(launched, nil)
	})
	mcp.AddTool(s, &mcp.Tool{Name: "relaunch_slot", Description: "Relaunches a running, stopped or failed slot model using the current slot settings. Returns the slot and task, plus a new instance if none was running. If both models fit in memory, the running model serves requests until its replacement is ready."}, func(ctx context.Context, _ *mcp.CallToolRequest, in relaunchSlotIn) (*mcp.CallToolResult, any, error) {
		return n.as(false)(n.relaunch(ctx, in.ID, in.DrainFirst))
	})
	mcp.AddTool(s, &mcp.Tool{Name: "delete_slot", Description: "Deletes a slot and its routes", Annotations: &mcp.ToolAnnotations{DestructiveHint: ptr(true)}}, func(ctx context.Context, _ *mcp.CallToolRequest, in deleteSlotIn) (*mcp.CallToolResult, any, error) {
		r, err := n.slots.DeleteSlot(ctx, connect.NewRequest(&v1.DeleteSlotRequest{Id: in.ID, Force: in.Force}))
		return n.as(false)(msgOf(r, err))
	})
}

// Launches the model a slot holds again on the slot's settings: in place of the one running, which keeps serving until the new one does when both fit, or afresh when none runs
func (n *nebu) relaunch(ctx context.Context, id string, drainFirst bool) (proto.Message, error) {
	cur, err := n.slots.GetSlot(ctx, connect.NewRequest(&v1.GetSlotRequest{Id: id}))
	if err != nil {
		return nil, err
	}
	slot, held := cur.Msg.GetSlot(), cur.Msg.GetSlot().GetRequest()
	if held.GetRepo() == "" {
		return nil, fmt.Errorf("slot %s holds no model to launch, run one in it with run_model", slot.GetName())
	}
	live := slot.GetFormationId() != "" || cur.Msg.GetInstance() != nil && !instances.Terminal(cur.Msg.GetInstance().GetState())
	if !live {
		return msgOf(n.slots.RelaunchSlot(ctx, connect.NewRequest(&v1.RelaunchSlotRequest{Id: slot.GetId()})))
	}
	return msgOf(n.slots.RestartSlot(ctx, connect.NewRequest(&v1.RestartSlotRequest{Id: slot.GetId(), DrainFirst: drainFirst})))
}
