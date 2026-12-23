package db

import (
	"context"
	"database/sql"
	"strings"

	v1 "github.com/lotekrelay/nebu/pkg/proto/nebu/v1"
	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/proto"
)

// Stores a seat block as JSON, empty for a solo instance
func seatCol(s *v1.SeatSpec) (string, error) {
	if s == nil {
		return "", nil
	}
	raw, err := protojson.Marshal(s)
	return string(raw), err
}

// Scans a seat block back, nil when the column is empty
type seatAt struct{ s *v1.SeatSpec }

func (a *seatAt) Scan(v any) error {
	a.s = nil
	raw, _ := v.(string)
	if raw == "" {
		return nil
	}
	s := &v1.SeatSpec{}
	if err := protojson.Unmarshal([]byte(raw), s); err != nil {
		return err
	}
	a.s = s
	return nil
}

// Scans a comma separated list of node ids or effort levels
type spanAt struct{ ids []string }

func (a *spanAt) Scan(v any) error {
	a.ids = nil
	raw, _ := v.(string)
	if raw != "" {
		a.ids = strings.Split(raw, ",")
	}
	return nil
}

// Stores data parallel ranks as JSON inside an instance wrapper, empty text when there are none
func ranksCol(list []*v1.InstanceRank) (string, error) {
	if len(list) == 0 {
		return "", nil
	}
	data, err := protojson.Marshal(&v1.Instance{Ranks: list})
	return string(data), err
}

// Reads ranks stored by ranksCol, none for empty text
func ranksOf(s string) ([]*v1.InstanceRank, error) {
	wrapped := &v1.Instance{}
	if err := unmarshalJSON(s, wrapped); err != nil {
		return nil, err
	}
	return wrapped.GetRanks(), nil
}

// Stores extended MemoryPlan fields as JSON, empty when none are populated.
func planDetailCol(p *v1.MemoryPlan) string {
	if p == nil {
		return ""
	}
	extra := &v1.MemoryPlan{
		RequestedParams:    p.GetRequestedParams(),
		RecommendedParams:  p.GetRecommendedParams(),
		EffectiveParams:    p.GetEffectiveParams(),
		DeviceExpertLayers: p.GetDeviceExpertLayers(),
		HostExpertLayers:   p.GetHostExpertLayers(),
		AgainstFree:        p.GetAgainstFree(),
		CacheRatio:         p.GetCacheRatio(),
		ReserveBytes:       p.GetReserveBytes(),
		Remote:             p.GetRemote(),
		Projected:          p.GetProjected(),
	}
	if proto.Size(extra) == 0 {
		return ""
	}
	return messageCol(extra)
}

// Inserts or replaces an instance with every child row
func (d *DB) PutInstance(ctx context.Context, in *v1.Instance) error {
	return d.tx(ctx, func(exec execFn) error {
		id := in.GetId()
		seat, err := seatCol(in.GetSeat())
		if err != nil {
			return err
		}
		conditions, err := conditionsCol(in.GetConditions())
		if err != nil {
			return err
		}
		ranks, err := ranksCol(in.GetRanks())
		if err != nil {
			return err
		}
		if err := exec(`INSERT OR REPLACE INTO instances (id, name, source_id, repo, weight_group, runtime_id, install_id, endpoint, state, pid, error, task_id, desired_running, created_at, ready_at, stopped_at, slot_id, seat, transport, generation, observed_generation, restarts, last_health_at, healthy, conditions, ranks, inventory, affinity, allocation) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
			id, in.GetName(), in.GetSourceId(), in.GetRepo(), in.GetGroup(), in.GetRuntimeId(), in.GetInstallId(), in.GetEndpoint(), enumCol(in.GetState()), in.GetPid(), in.GetError(), in.GetTaskId(), boolCol(in.GetDesiredRunning()), stamp(in.GetCreatedAt().AsTime()), timeCol(in.GetReadyAt()), timeCol(in.GetStoppedAt()), in.GetSlotId(), seat, in.GetTransport(),
			int64(in.GetGeneration()), int64(in.GetObservedGeneration()), in.GetRestarts(), timeCol(in.GetLastHealthAt()), boolCol(in.GetHealthy()), conditions, ranks, messageCol(in.GetInventory()), messageCol(in.GetAffinity()), messageCol(in.GetAllocation())); err != nil {
			return err
		}
		if err := clearChildren(exec, "instance_id", id, "instance_params", "instance_command", "instance_requests", "instance_request_params", "instance_plans", "instance_plan_pools", "instance_plan_placements", "instance_plan_params", "instance_measurements", "instance_triage", "instance_templates"); err != nil {
			return err
		}
		if tp := in.GetTemplate(); tp != nil {
			if err := exec(`INSERT INTO instance_templates (instance_id, source, tools, error, efforts, reads_effort, thinking, thinking_switch, reasoning_error) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?)`,
				id, tp.GetSource(), enumCol(tp.GetTools()), tp.GetError(), strings.Join(tp.GetEfforts(), ","), boolCol(tp.GetReadsEffort()), enumCol(tp.GetThinking()), tp.GetThinkingSwitch(), tp.GetReasoningError()); err != nil {
				return err
			}
		}
		if err := putMap(exec, `INSERT INTO instance_params (instance_id, name, value) VALUES (?, ?, ?)`, id, in.GetParams()); err != nil {
			return err
		}
		for i, arg := range in.GetCommand() {
			if err := exec(`INSERT INTO instance_command (instance_id, position, arg) VALUES (?, ?, ?)`, id, i, arg); err != nil {
				return err
			}
		}
		if req := in.GetRequest(); req != nil {
			reqSeat, err := seatCol(req.GetSeat())
			if err != nil {
				return err
			}
			if err := exec(`INSERT INTO instance_requests (instance_id, source_id, repo, weight_group, runtime_id, install_id, name, slot_id, span, shape, seat, profile, args, route_policy, route_profile, idle_unload_seconds, snapshot) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
				id, req.GetSourceId(), req.GetRepo(), req.GetGroup(), req.GetRuntimeId(), req.GetInstallId(), req.GetName(), req.GetSlotId(), strings.Join(req.GetSpan(), ","), enumCol(req.GetShape()), reqSeat, enumCol(req.GetProfile()), req.GetArgs(), messageCol(req.GetPolicy()), profileCol(req.GetRouteProfile()), req.GetIdleUnloadSeconds(), boolCol(req.GetSnapshot())); err != nil {
				return err
			}
			if err := putMap(exec, `INSERT INTO instance_request_params (instance_id, name, value) VALUES (?, ?, ?)`, id, req.GetParams()); err != nil {
				return err
			}
		}
		if plan := in.GetPlan(); plan != nil {
			if err := exec(`INSERT INTO instance_plans (instance_id, verdict, weights_bytes, cache_bytes, overhead_bytes, detail, overhead_delta, serving_bytes, compute_bytes, detail_json) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
				id, enumCol(plan.GetVerdict()), int64(plan.GetWeightsBytes()), int64(plan.GetCacheBytes()), int64(plan.GetOverheadBytes()), plan.GetDetail(), plan.GetOverheadDelta(), int64(plan.GetServingBytes()), int64(plan.GetComputeBytes()), planDetailCol(plan)); err != nil {
				return err
			}
			for i, p := range plan.GetPools() {
				if err := exec(`INSERT INTO instance_plan_pools (instance_id, position, pool_id, kind, used_bytes, capacity_bytes) VALUES (?, ?, ?, ?, ?, ?)`,
					id, i, p.GetPoolId(), enumCol(p.GetKind()), int64(p.GetUsedBytes()), int64(p.GetCapacityBytes())); err != nil {
					return err
				}
			}
			// Disk-only placements have no memory pool.
			for i, p := range append(append([]*v1.GroupPlacement{}, plan.GetPlacements()...), plan.GetSkipped()...) {
				if err := exec(`INSERT INTO instance_plan_placements (instance_id, position, kind, pool_id, bytes, count) VALUES (?, ?, ?, ?, ?, ?)`,
					id, i, enumCol(p.GetKind()), p.GetPoolId(), int64(p.GetBytes()), p.GetCount()); err != nil {
					return err
				}
			}
			if err := putMap(exec, `INSERT INTO instance_plan_params (instance_id, name, value) VALUES (?, ?, ?)`, id, plan.GetParams()); err != nil {
				return err
			}
		}
		for i, m := range in.GetMeasurements() {
			if err := exec(`INSERT INTO instance_measurements (instance_id, position, key, bytes, line) VALUES (?, ?, ?, ?, ?)`, id, i, m.GetKey(), int64(m.GetBytes()), m.GetLine()); err != nil {
				return err
			}
		}
		for i, h := range in.GetTriage() {
			if err := exec(`INSERT INTO instance_triage (instance_id, position, rule_id, summary, hint, line) VALUES (?, ?, ?, ?, ?, ?)`, id, i, h.GetId(), h.GetSummary(), h.GetHint(), h.GetLine()); err != nil {
				return err
			}
		}
		return nil
	})
}

// Lists every instance oldest first with all child rows
func (d *DB) ListInstances(ctx context.Context) ([]*v1.Instance, error) {
	out, err := list(ctx, d, `SELECT id, name, source_id, repo, weight_group, runtime_id, install_id, endpoint, state, pid, error, task_id, desired_running, created_at, ready_at, stopped_at, slot_id, seat, transport, generation, observed_generation, restarts, last_health_at, healthy, conditions, ranks, inventory, affinity, allocation FROM instances ORDER BY created_at, id`, func(rows *sql.Rows) (*v1.Instance, error) {
		in := &v1.Instance{}
		var seat seatAt
		var generation, observed int64
		var conditions, ranks, inventory, affinityCol, allocationCol string
		if err := rows.Scan(&in.Id, &in.Name, &in.SourceId, &in.Repo, &in.Group, &in.RuntimeId, &in.InstallId, &in.Endpoint, enumAt[v1.InstanceState]{&in.State}, &in.Pid, &in.Error, &in.TaskId, (*flag)(&in.DesiredRunning), at{&in.CreatedAt}, at{&in.ReadyAt}, at{&in.StoppedAt}, &in.SlotId, &seat, &in.Transport,
			&generation, &observed, &in.Restarts, at{&in.LastHealthAt}, (*flag)(&in.Healthy), &conditions, &ranks, &inventory, &affinityCol, &allocationCol); err != nil {
			return nil, err
		}
		in.Seat = seat.s
		if inventory != "" {
			in.Inventory = &v1.RuntimeInventory{}
			if err := unmarshalJSON(inventory, in.Inventory); err != nil {
				return nil, err
			}
		}
		if affinityCol != "" {
			in.Affinity = &v1.AffinityReport{}
			if err := unmarshalJSON(affinityCol, in.Affinity); err != nil {
				return nil, err
			}
		}
		if allocationCol != "" {
			in.Allocation = &v1.AllocationComparison{}
			if err := unmarshalJSON(allocationCol, in.Allocation); err != nil {
				return nil, err
			}
		}
		in.Generation, in.ObservedGeneration = uint64(generation), uint64(observed)
		var err error
		if in.Conditions, err = conditionsOf(conditions); err != nil {
			return nil, err
		}
		in.Ranks, err = ranksOf(ranks)
		return in, err
	})
	if err != nil {
		return nil, err
	}
	for _, in := range out {
		if err := d.fillInstance(ctx, in); err != nil {
			return nil, err
		}
	}
	return out, nil
}

func (d *DB) fillInstance(ctx context.Context, in *v1.Instance) error {
	id := in.GetId()
	var err error
	if in.Params, err = d.stringMap(ctx, `SELECT name, value FROM instance_params WHERE instance_id = ? ORDER BY name`, id); err != nil {
		return err
	}
	if in.Command, err = d.strings(ctx, `SELECT arg FROM instance_command WHERE instance_id = ? ORDER BY position`, id); err != nil {
		return err
	}
	requests, err := list(ctx, d, `SELECT source_id, repo, weight_group, runtime_id, install_id, name, slot_id, span, shape, seat, profile, args, route_policy, route_profile, idle_unload_seconds, snapshot FROM instance_requests WHERE instance_id = ?`, func(rows *sql.Rows) (*v1.RunRequest, error) {
		req := &v1.RunRequest{}
		var span spanAt
		var seat seatAt
		var policy policyAt
		var profile profileAt
		err := rows.Scan(&req.SourceId, &req.Repo, &req.Group, &req.RuntimeId, &req.InstallId, &req.Name, &req.SlotId, &span, enumAt[v1.Shape]{&req.Shape}, &seat, enumAt[v1.PlanProfile]{&req.Profile}, &req.Args, &policy, &profile, &req.IdleUnloadSeconds, (*flag)(&req.Snapshot))
		req.Span, req.Seat, req.Policy, req.RouteProfile = span.ids, seat.s, policy.p, profile.p
		return req, err
	}, id)
	if err != nil {
		return err
	}
	if len(requests) > 0 {
		in.Request = requests[0]
		if in.Request.Params, err = d.stringMap(ctx, `SELECT name, value FROM instance_request_params WHERE instance_id = ? ORDER BY name`, id); err != nil {
			return err
		}
	}
	plans, err := list(ctx, d, `SELECT verdict, weights_bytes, cache_bytes, overhead_bytes, detail, overhead_delta, serving_bytes, compute_bytes, detail_json FROM instance_plans WHERE instance_id = ?`, func(rows *sql.Rows) (*v1.MemoryPlan, error) {
		plan := &v1.MemoryPlan{}
		var detailJSON string
		if err := rows.Scan(enumAt[v1.FitVerdict]{&plan.Verdict}, &plan.WeightsBytes, &plan.CacheBytes, &plan.OverheadBytes, &plan.Detail, &plan.OverheadDelta, &plan.ServingBytes, &plan.ComputeBytes, &detailJSON); err != nil {
			return nil, err
		}
		if detailJSON != "" {
			extra := &v1.MemoryPlan{}
			if err := unmarshalJSON(detailJSON, extra); err != nil {
				return nil, err
			}
			plan.RequestedParams = extra.GetRequestedParams()
			plan.RecommendedParams = extra.GetRecommendedParams()
			plan.EffectiveParams = extra.GetEffectiveParams()
			plan.DeviceExpertLayers = extra.GetDeviceExpertLayers()
			plan.HostExpertLayers = extra.GetHostExpertLayers()
			plan.AgainstFree = extra.GetAgainstFree()
			plan.CacheRatio = extra.GetCacheRatio()
			plan.ReserveBytes = extra.GetReserveBytes()
			plan.Remote = extra.GetRemote()
			plan.Projected = extra.GetProjected()
		}
		return plan, nil
	}, id)
	if err != nil {
		return err
	}
	if len(plans) > 0 {
		plan := plans[0]
		if plan.Pools, err = list(ctx, d, `SELECT pool_id, kind, used_bytes, capacity_bytes FROM instance_plan_pools WHERE instance_id = ? ORDER BY position`, func(rows *sql.Rows) (*v1.PoolUsage, error) {
			p := &v1.PoolUsage{}
			return p, rows.Scan(&p.PoolId, enumAt[v1.PoolKind]{&p.Kind}, &p.UsedBytes, &p.CapacityBytes)
		}, id); err != nil {
			return err
		}
		placed, err := list(ctx, d, `SELECT kind, pool_id, bytes, count FROM instance_plan_placements WHERE instance_id = ? ORDER BY position`, func(rows *sql.Rows) (*v1.GroupPlacement, error) {
			p := &v1.GroupPlacement{}
			return p, rows.Scan(enumAt[v1.TensorGroupKind]{&p.Kind}, &p.PoolId, &p.Bytes, &p.Count)
		}, id)
		if err != nil {
			return err
		}
		for _, p := range placed {
			if p.GetPoolId() == "" {
				plan.Skipped = append(plan.Skipped, p)
			} else {
				plan.Placements = append(plan.Placements, p)
			}
		}
		if plan.Params, err = d.stringMap(ctx, `SELECT name, value FROM instance_plan_params WHERE instance_id = ? ORDER BY name`, id); err != nil {
			return err
		}
		in.Plan = plan
	}
	if in.Measurements, err = list(ctx, d, `SELECT key, bytes, line FROM instance_measurements WHERE instance_id = ? ORDER BY position`, func(rows *sql.Rows) (*v1.Measurement, error) {
		m := &v1.Measurement{}
		return m, rows.Scan(&m.Key, &m.Bytes, &m.Line)
	}, id); err != nil {
		return err
	}
	if in.Triage, err = list(ctx, d, `SELECT rule_id, summary, hint, line FROM instance_triage WHERE instance_id = ? ORDER BY position`, func(rows *sql.Rows) (*v1.TriageHit, error) {
		h := &v1.TriageHit{}
		return h, rows.Scan(&h.Id, &h.Summary, &h.Hint, &h.Line)
	}, id); err != nil {
		return err
	}
	templates, err := list(ctx, d, `SELECT source, tools, error, efforts, reads_effort, thinking, thinking_switch, reasoning_error FROM instance_templates WHERE instance_id = ?`, func(rows *sql.Rows) (*v1.ChatTemplate, error) {
		tp := &v1.ChatTemplate{}
		var efforts spanAt
		err := rows.Scan(&tp.Source, enumAt[v1.ToolSupport]{&tp.Tools}, &tp.Error, &efforts, (*flag)(&tp.ReadsEffort), enumAt[v1.Thinking]{&tp.Thinking}, &tp.ThinkingSwitch, &tp.ReasoningError)
		tp.Efforts = efforts.ids
		return tp, err
	}, id)
	if err != nil {
		return err
	}
	if len(templates) > 0 {
		in.Template = templates[0]
	}
	return nil
}

// Removes an instance and its child rows
func (d *DB) DeleteInstance(ctx context.Context, id string) error {
	_, err := d.del(ctx, "instances", "id", id)
	return err
}
