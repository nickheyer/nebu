import type { MemoryPlan } from '#lib/proto/nebu/v1/estimate_pb.js';
import { DeviceKind, PoolKind, type Device, type HostProfile } from '#lib/proto/nebu/v1/host_pb.js';
import { InstanceState, type Instance } from '#lib/proto/nebu/v1/instance_pb.js';
import { SlotState, type Slot } from '#lib/proto/nebu/v1/slot_pb.js';
import type { Segment } from '#lib/ui/Bar.svelte';

export type PoolBar = {
	id: string;
	kind: PoolKind;
	label: string;
	name: string;
	total: number;
	free: number;
	used: number;
	planned: number;
	segments: Segment[];
	devices: Device[];
};

function terminal(s: InstanceState): boolean {
	return s === InstanceState.STOPPED || s === InstanceState.FAILED || s === InstanceState.UNSPECIFIED;
}

function kindLabel(kind: DeviceKind): string {
	switch (kind) {
		case DeviceKind.GPU:
			return 'GPU';
		case DeviceKind.CPU:
			return 'CPU';
		case DeviceKind.ACCELERATOR:
			return 'ACC';
		default:
			return 'DEV';
	}
}

// The word a pool kind reads as, system memory as RAM
export function poolTitle(kind: PoolKind): string {
	return kind === PoolKind.HOST ? 'RAM' : kind === PoolKind.UNIFIED ? 'Unified' : 'Device';
}

// A device label from its kind and index
export function deviceLabel(profile: HostProfile | undefined, d: Device): string {
	const kind = kindLabel(d.kind);
	if (d.kind === DeviceKind.CPU) return kind;
	const index = d.facts['index'] ?? String((profile?.devices ?? []).filter((x) => x.kind === d.kind).indexOf(d));
	return `${kind}${index}`;
}

export type PlanBreakdown = {
	weights: bigint;
	cache: bigint;
	compute: bigint;
	overhead: bigint;
	reserve: bigint;
};

// Splits compute scratch buffers out of total overhead so views report Compute and remaining Overhead separately
export function planBreakdown(plan: MemoryPlan): PlanBreakdown {
	const compute = plan.computeBytes > 0n ? plan.computeBytes : 0n;
	const overhead = plan.overheadBytes > compute ? plan.overheadBytes - compute : 0n;
	return {
		weights: plan.weightsBytes,
		cache: plan.cacheBytes,
		compute,
		overhead,
		reserve: plan.reserveBytes
	};
}

// Share of plan.computeBytes attributed to one pool, prioritizing device/unified pools before host memory
function poolCompute(plan: MemoryPlan, poolId: string): number {
	const totalCompute = Number(plan.computeBytes);
	if (totalCompute <= 0) return 0;
	const target = plan.pools.find((p) => p.poolId === poolId);
	if (!target || target.usedBytes <= 0n) return 0;
	const accel = plan.pools.filter((p) => p.usedBytes > 0n && p.kind !== PoolKind.HOST);
	const group = accel.length > 0 ? accel : plan.pools.filter((p) => p.usedBytes > 0n);
	if (!group.some((p) => p.poolId === poolId)) return 0;
	const sum = group.reduce((n, p) => n + Number(p.usedBytes), 0);
	if (sum <= 0) return 0;
	return Math.min(Number(target.usedBytes), Math.round((totalCompute * Number(target.usedBytes)) / sum));
}

// One bar per memory pool with its instance, reservation, other and free segments
export function poolBars(profile: HostProfile | undefined, instances: Iterable<Instance>, slots: Iterable<Slot>, plan?: MemoryPlan): PoolBar[] {
	if (!profile) return [];
	const live = [...instances].filter((i) => !terminal(i.state));
	const held = [...slots];
	return profile.pools.map((pool) => {
		const devices = profile.devices.filter((d) => d.poolId === pool.id).sort((a, b) => Number(a.kind === DeviceKind.CPU) - Number(b.kind === DeviceKind.CPU));
		const deviceIds = new Set(devices.map((d) => d.id));
		const total = Number(pool.totalBytes);
		const free = Number(pool.freeBytes);
		const used = Math.max(0, total - free);
		const byInstance = new Map<string, number>();
		let other = 0;
		for (const pu of profile.processes) {
			if (!deviceIds.has(pu.deviceId)) continue;
			if (pu.instanceId) byInstance.set(pu.instanceName || pu.instanceId, (byInstance.get(pu.instanceName || pu.instanceId) ?? 0) + Number(pu.bytes));
			else other += Number(pu.bytes);
		}
		for (const inst of live) {
			if (byInstance.has(inst.name)) continue;
			const planned = inst.plan?.pools.find((p) => p.poolId === pool.id);
			if (planned && planned.usedBytes > 0n) byInstance.set(inst.name, Number(planned.usedBytes));
		}
		let instancesBytes = 0;
		const segments: Segment[] = [];
		for (const [name, n] of byInstance) {
			instancesBytes += n;
			segments.push({ kind: 'instance', label: name, bytes: n });
		}
		const unaccounted = Math.max(0, used - instancesBytes - other);
		if (other + unaccounted > 0) segments.push({ kind: 'other', label: 'other', bytes: other + unaccounted });
		let reserved = 0;
		for (const slot of held) {
			const occupied = slot.instanceId !== '' && (slot.state === SlotState.READY || slot.state === SlotState.PREPARING || slot.state === SlotState.STARTING || slot.state === SlotState.SWAPPING || slot.state === SlotState.DRAINING);
			if (occupied || slot.memoryBytes === 0n || slot.deviceIds.length === 0) continue;
			const share = slot.deviceIds.filter((id) => deviceIds.has(id)).length;
			if (share === 0) continue;
			const n = (Number(slot.memoryBytes) * share) / slot.deviceIds.length;
			reserved += n;
			segments.push({ kind: 'reservation', label: `reserved ${slot.name}`, bytes: n });
		}
		// A plan past the room left shows the part that fits hatched and the excess as over, splitting out compute buffers when present
		let want = 0;
		if (plan) {
			const planned = plan.pools.find((p) => p.poolId === pool.id);
			if (planned && planned.usedBytes > 0n) {
				want = Number(planned.usedBytes);
				const room = Math.max(0, total - used - reserved);
				const fit = Math.min(want, room);
				const over = Math.max(0, want - room);
				const comp = Math.min(poolCompute(plan, pool.id), want);
				const baseFit = Math.max(0, Math.min(want - comp, fit));
				const compFit = Math.max(0, fit - baseFit);
				if (baseFit > 0) segments.push({ kind: 'planned', label: 'planned', bytes: baseFit });
				if (compFit > 0) segments.push({ kind: 'compute', label: 'compute buffers', bytes: compFit });
				if (over > 0) segments.push({ kind: 'warning', label: 'over', bytes: over });
			}
		}
		segments.push({ kind: 'free', label: 'free', bytes: Math.max(0, free - reserved - want) });
		const cpu = devices.find((d) => d.kind === DeviceKind.CPU);
		// The bar wears its device's label, GPU0 or CPU, a unified pool its own word
		const label = pool.kind === PoolKind.UNIFIED ? poolTitle(pool.kind) : devices[0] ? deviceLabel(profile, devices[0]) : pool.kind === PoolKind.DEVICE ? pool.id : poolTitle(pool.kind);
		const name = pool.kind === PoolKind.DEVICE ? (devices[0]?.name ?? '') : devices.map((d) => d.name).filter(Boolean).join(', ') || (cpu?.name ?? '');
		return { id: pool.id, kind: pool.kind, label, name, total, free, used, planned: want, segments, devices };
	});
}

