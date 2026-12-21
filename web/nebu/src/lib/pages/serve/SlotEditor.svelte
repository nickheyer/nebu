<script lang="ts">
	import { clone, create, toJsonString } from '@bufbuild/protobuf';
	import { untrack } from 'svelte';
	import { NeoButton } from '#lib/neo/buttons/index.js';
	import { reason, rpc } from '#lib/api/transport.js';
	import { enumLabel } from '#lib/format.js';
	import { live } from '#lib/live/events.svelte.js';
	import { AffinitySchema, CpuPolicy, MemoryPolicy } from '#lib/proto/nebu/v1/affinity_pb.js';
	import { Placement } from '#lib/proto/nebu/v1/estimate_pb.js';
	import { PolicySchema, ProfileSchema } from '#lib/proto/nebu/v1/gateway_pb.js';
	import { PoolKind, type HostProfile } from '#lib/proto/nebu/v1/host_pb.js';
	import { SlotAliasSchema, SlotStateSchema, type Slot } from '#lib/proto/nebu/v1/slot_pb.js';
	import { toast } from '#lib/shell/notify.svelte.js';
	import Confirm from '#lib/ui/Confirm.svelte';
	import NameConfirm from '#lib/ui/NameConfirm.svelte';
	import SaveBar from '#lib/ui/fields/SaveBar.svelte';
	import PanelHeader from '#lib/ui/layout/PanelHeader.svelte';
	import { slotLamp, slotShape } from '#lib/ui/status.js';
	import ServeConfigForm from '#lib/pages/serve/ServeConfigForm.svelte';

	let { slot, onclose }: { slot?: Slot; onclose: () => void } = $props();

	const draft = untrack(() => slot);
	const editing = draft !== undefined;
	let name = $state(draft?.name ?? '');
	let description = $state(draft?.description ?? '');
	let runtimeId = $state(draft?.runtimeId ?? '');
	let installId = $state(draft?.installId ?? '');
	let params = $state<Record<string, string>>({ ...(draft?.params ?? {}) });
	let policy = $state(draft?.policy ? clone(PolicySchema, draft.policy) : create(PolicySchema));
	let profile = $state(draft?.profile ? clone(ProfileSchema, draft.profile) : create(ProfileSchema));
	let aliases = $state((draft?.aliases ?? []).map((a) => clone(SlotAliasSchema, a)));
	let args = $state(draft?.args ?? '');
	let affinity = $state(draft?.affinity ? clone(AffinitySchema, draft.affinity) : create(AffinitySchema));
	// Bytes the slot may take from each of this host's pools, read from the slot once the host is known
	let limits = $state<Record<string, number> | undefined>(undefined);
	let limitsAtOpen = '';
	let saving = $state(false);
	let error = $state<string | undefined>(undefined);
	let deleteOpen = $state(false);

	const selfId = $derived([...live.nodes.values()].find((n) => n.self)?.id ?? '');

	// A device or pool id as this host names it, nothing for one on another node
	function local(id: string): string | undefined {
		if (!id.includes('/')) return id;
		return selfId !== '' && id.startsWith(`${selfId}/`) ? id.slice(selfId.length + 1) : undefined;
	}

	// What the stored devices, placement, budget and pool caps leave open in each pool of this host
	function read(host: HostProfile): Record<string, number> {
		const pins = draft?.deviceIds ?? [];
		const here = pins.map(local).filter((id) => id !== undefined);
		const caps = new Map(Object.entries(draft?.poolBytes ?? {}).map(([k, v]) => [local(k), Number(v)]));
		const budget = Number(draft?.memoryBytes ?? 0n);
		const placement = draft?.placement ?? Placement.UNSPECIFIED;
		const out: Record<string, number> = {};
		for (const p of host.pools) {
			let n = Number(p.totalBytes);
			const device = p.kind === PoolKind.DEVICE || p.kind === PoolKind.UNIFIED;
			const hostSide = p.kind === PoolKind.HOST || p.kind === PoolKind.UNIFIED;
			const unpinned = pins.length > 0 && !here.includes(p.deviceId) && !here.includes(p.id);
			if ((p.kind === PoolKind.DEVICE && (placement === Placement.HOST || unpinned)) || (p.kind === PoolKind.HOST && placement === Placement.DEVICE)) n = 0;
			if (n > 0 && budget > 0 && (placement === Placement.HOST ? hostSide : device)) n = Math.min(n, budget);
			if (n > 0) n = Math.min(n, caps.get(p.id) ?? n);
			out[p.id] = n;
		}
		return out;
	}

	$effect(() => {
		const host = live.host;
		if (!host || limits !== undefined || (live.inMesh && selfId === '')) return;
		untrack(() => {
			limits = read(host);
			limitsAtOpen = JSON.stringify(limits);
		});
	});

	// The devices, placement and pool caps the sliders stand for, pins and caps on other nodes kept as they are
	function resources(host: HostProfile, open: Record<string, number>) {
		const has = (id: string) => (open[id] ?? 0) > 0;
		const devices = host.pools.filter((p) => p.kind === PoolKind.DEVICE);
		const hosts = host.pools.filter((p) => p.kind === PoolKind.HOST);
		const openDevices = devices.filter((p) => has(p.id));
		const farPins = (draft?.deviceIds ?? []).filter((id) => local(id) === undefined);
		let placement = Placement.UNSPECIFIED;
		if (devices.length > 0 && openDevices.length === 0 && farPins.length === 0) placement = Placement.HOST;
		else if (hosts.length > 0 && !hosts.some((p) => has(p.id))) placement = Placement.DEVICE;
		const every = openDevices.length === devices.length && farPins.length === 0;
		const deviceIds = placement === Placement.HOST || every ? [] : [...openDevices.map((p) => p.deviceId || p.id), ...farPins];
		const poolBytes: Record<string, bigint> = Object.fromEntries(Object.entries(draft?.poolBytes ?? {}).filter(([k]) => local(k) === undefined));
		for (const p of host.pools) {
			const n = open[p.id] ?? 0;
			if (n > 0 && n < Number(p.totalBytes)) poolBytes[p.id] = BigInt(Math.round(n));
		}
		return { placement, deviceIds, poolBytes, memoryBytes: 0n };
	}

	const activeDeviceIds = $derived.by((): string[] => {
		if (!live.host || !limits) return draft?.deviceIds ?? [];
		return resources(live.host, limits).deviceIds;
	});
	const closed = $derived(limits !== undefined && Object.values(limits).every((n) => n <= 0));
	const occupied = $derived(slot !== undefined && slot.instanceId !== '');

	function snapshot(): string {
		return JSON.stringify([
			name,
			description,
			runtimeId,
			installId,
			params,
			toJsonString(PolicySchema, policy),
			toJsonString(ProfileSchema, profile),
			toJsonString(AffinitySchema, affinity),
			aliases.map((a) => toJsonString(SlotAliasSchema, a)),
			args
		]);
	}
	const initial = untrack(snapshot);
	const dirty = $derived(snapshot() !== initial || (limits !== undefined && JSON.stringify(limits) !== limitsAtOpen));

	function affinityPayload() {
		const node = affinity.numaNode.trim();
		const domains = affinity.cacheDomains.trim();
		const explicitNode = node !== '' && node.toLowerCase() !== 'auto';
		if (
			affinity.cpuPolicy === CpuPolicy.UNSPECIFIED &&
			affinity.memoryPolicy === MemoryPolicy.UNSPECIFIED &&
			!affinity.physicalCoresOnly &&
			!explicitNode &&
			domains === ''
		) {
			return undefined;
		}
		return create(AffinitySchema, {
			cpuPolicy: affinity.cpuPolicy,
			memoryPolicy: affinity.memoryPolicy,
			physicalCoresOnly: affinity.physicalCoresOnly,
			numaNode: node,
			strict: affinity.strict,
			cacheDomains: domains
		});
	}

	async function save() {
		saving = true;
		error = undefined;
		try {
			const held = {
				placement: draft?.placement ?? Placement.UNSPECIFIED,
				deviceIds: draft?.deviceIds ?? [],
				poolBytes: draft?.poolBytes ?? {},
				memoryBytes: draft?.memoryBytes ?? 0n
			};
			const common = {
				description,
				runtimeId,
				installId,
				params,
				policy,
				profile,
				affinity: affinityPayload(),
				aliases,
				args,
				position: draft?.position ?? 0,
				...(live.host && limits ? resources(live.host, limits) : held)
			};
			if (editing && slot) await rpc.slots.updateSlot({ id: slot.id, name: name === slot.name ? '' : name, ...common });
			else await rpc.slots.createSlot({ name, ...common });
			toast.success(editing ? `Saved ${name}` : `Created ${name}`);
			onclose();
		} catch (err) {
			error = reason(err);
		} finally {
			saving = false;
		}
	}

	async function remove() {
		if (!draft) return;
		try {
			await rpc.slots.deleteSlot({ id: draft.id, force: occupied });
			toast.success(`Deleted ${draft.name}`);
			onclose();
		} catch (err) {
			toast.error('Delete failed', reason(err));
		}
	}
</script>

{#snippet deleteButton()}
	{#if slot}
		{#if occupied}
			<NeoButton text class="danger" onclick={() => (deleteOpen = true)}>Delete</NeoButton>
		{:else}
			<Confirm label="Delete" question="Delete {slot.name}?" danger placement="top-start" onconfirm={remove} />
		{/if}
	{/if}
{/snippet}

<PanelHeader
	title={editing ? (slot?.name ?? '') : 'New slot'}
	lamp={slot ? slotLamp(slot.state) : undefined}
	shape={slot ? slotShape(slot.state) : undefined}
	state={slot ? enumLabel(SlotStateSchema, slot.state) : undefined}
	{onclose}
/>
<div class="editor-body">
	<ServeConfigForm
		mode="slot"
		slot={draft}
		bind:name
		bind:description
		bind:runtimeId
		bind:installId
		bind:params
		bind:args
		bind:policy
		bind:routeProfile={profile}
		bind:limits
		limitsClosed={closed}
		{activeDeviceIds}
		bind:affinity
		bind:aliases
	/>
</div>
<SaveBar
	always={!editing}
	{dirty}
	{saving}
	{error}
	label={editing ? 'Save' : 'Create'}
	needs={!name.trim() ? 'Name the slot' : closed ? 'Allocate slot memory on at least one device' : ''}
	leading={editing ? deleteButton : undefined}
	onsave={save}
	ondiscard={onclose}
/>
{#if slot && occupied}
	<NameConfirm bind:open={deleteOpen} title="Delete slot" name={slot.name} message="Stops the model running in it" onconfirm={remove} />
{/if}

<style>
	.editor-body {
		margin-top: var(--nebu-space-3);
	}
</style>
