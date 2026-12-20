<script lang="ts">
	import { clone, create, toJsonString } from '@bufbuild/protobuf';
	import { onMount, untrack } from 'svelte';
	import { NeoButton } from '#lib/neo/buttons/index.js';
	import { reason, rpc } from '#lib/api/transport.js';
	import { enumLabel } from '#lib/format.js';
	import { live } from '#lib/live/events.svelte.js';
	import { AffinitySchema, CpuPolicy, MemoryPolicy } from '#lib/proto/nebu/v1/affinity_pb.js';
	import { Placement } from '#lib/proto/nebu/v1/estimate_pb.js';
	import { PolicySchema, ProfileSchema } from '#lib/proto/nebu/v1/gateway_pb.js';
	import { PoolKind, type HostProfile } from '#lib/proto/nebu/v1/host_pb.js';
	import type { RuntimeStatus } from '#lib/proto/nebu/v1/runtime_pb.js';
	import { SlotAliasSchema, SlotStateSchema, type Slot } from '#lib/proto/nebu/v1/slot_pb.js';
	import { toast } from '#lib/shell/notify.svelte.js';
	import Confirm from '#lib/ui/Confirm.svelte';
	import NameConfirm from '#lib/ui/NameConfirm.svelte';
	import FieldLabel from '#lib/ui/fields/FieldLabel.svelte';
	import FieldRow from '#lib/ui/fields/FieldRow.svelte';
	import FormSection from '#lib/ui/fields/FormSection.svelte';
	import KeyValues from '#lib/ui/fields/KeyValues.svelte';
	import PoolMemory from '#lib/ui/fields/PoolMemory.svelte';
	import SaveBar from '#lib/ui/fields/SaveBar.svelte';
	import Select from '#lib/ui/fields/Select.svelte';
	import Switch from '#lib/ui/fields/Switch.svelte';
	import Text from '#lib/ui/fields/Text.svelte';
	import PanelHeader from '#lib/ui/layout/PanelHeader.svelte';
	import Row from '#lib/ui/layout/Row.svelte';
	import Stack from '#lib/ui/layout/Stack.svelte';
	import { slotLamp, slotShape } from '#lib/ui/status.js';
	import ParamsForm from '#lib/pages/serve/ParamsForm.svelte';
	import PolicyFields from '#lib/pages/serve/PolicyFields.svelte';
	import RuntimeFields from '#lib/pages/serve/RuntimeFields.svelte';
	import { isEnvParam, paramsEnv, withEnv } from '#lib/pages/serve/serve.js';
	import PlusIcon from 'phosphor-svelte/lib/PlusIcon';
	import XIcon from 'phosphor-svelte/lib/XIcon';

	let { slot, onclose }: { slot?: Slot; onclose: () => void } = $props();

	const draft = untrack(() => slot);
	const editing = draft !== undefined;
	let name = $state(draft?.name ?? '');
	let description = $state(draft?.description ?? '');
	let runtimeId = $state(draft?.runtimeId ?? '');
	// The install the slot launches, the runtime's newest when empty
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
	let runtimes = $state<RuntimeStatus[] | undefined>(undefined);

	const cpuPolicyOptions = [
		{ value: CpuPolicy.UNSPECIFIED, label: 'None', description: 'Leave OS scheduler affinity unchanged' },
		{ value: CpuPolicy.GPU_LOCAL, label: 'GPU local', description: 'Bind to CPUs on the GPU PCIe NUMA node' },
		{ value: CpuPolicy.ALL, label: 'All CPUs', description: 'Allow all container CPUs (optionally physical cores only)' }
	];
	const memoryPolicyOptions = [
		{ value: MemoryPolicy.UNSPECIFIED, label: 'None', description: 'Leave OS default memory policy unchanged' },
		{ value: MemoryPolicy.BIND, label: 'Bind', description: 'Restrict allocations strictly to target NUMA node(s)' },
		{ value: MemoryPolicy.PREFERRED, label: 'Preferred', description: 'Prefer target NUMA node(s), spilling remotely if full' },
		{ value: MemoryPolicy.INTERLEAVE, label: 'Interleave', description: 'Round-robin pages across target NUMA node(s)' }
	];
	const memPolicyBlocked = $derived(
		affinity.memoryPolicy !== MemoryPolicy.UNSPECIFIED &&
			live.host?.numa !== undefined &&
			!live.host.numa.memoryPolicyPermitted
	);

	function snapshot(): string {
		return JSON.stringify([name, description, runtimeId, installId, params, toJsonString(PolicySchema, policy), toJsonString(ProfileSchema, profile), toJsonString(AffinitySchema, affinity), aliases.map((a) => toJsonString(SlotAliasSchema, a)), args]);
	}
	const initial = untrack(snapshot);
	const dirty = $derived(snapshot() !== initial || (limits !== undefined && JSON.stringify(limits) !== limitsAtOpen));

	onMount(async () => {
		try {
			runtimes = (await rpc.runtimes.listRuntimes({})).runtimes;
		} catch (err) {
			runtimes = [];
			toast.error('Could not load runtimes', reason(err));
		}
	});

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

	const closed = $derived(limits !== undefined && Object.values(limits).every((n) => n <= 0));
	const runtimeParams = $derived(runtimes?.find((r) => r.runtime?.id === runtimeId)?.runtime?.params ?? []);

	// Parameters of another runtime leave with it, the environment staying, so the slot never launches one runtime with another's
	let paramsOf = untrack(() => runtimeId);
	$effect(() => {
		const known = new Set(runtimeParams.map((p) => p.name));
		if (runtimeId === paramsOf || !runtimes?.length) return;
		paramsOf = runtimeId;
		untrack(() => (params = Object.fromEntries(Object.entries(params).filter(([k]) => known.has(k) || isEnvParam(k)))));
	});

	// Takes the environment editor's variables back into the params as env.NAME, the params left alone when nothing changed
	function setEnv(env: Record<string, string>) {
		untrack(() => {
			if (JSON.stringify(env) !== JSON.stringify(paramsEnv(params))) params = withEnv(params, env);
		});
	}

	const occupied = $derived(slot !== undefined && slot.instanceId !== '');
	const others = $derived(
		[...live.slots.values()]
			.filter((s) => s.id !== draft?.id)
			.sort((a, b) => a.position - b.position || a.name.localeCompare(b.name))
			.map((s) => ({ value: s.id, label: s.name }))
	);

	function addAlias() {
		aliases = [...aliases, create(SlotAliasSchema)];
	}

	function affinityPayload() {
		const node = affinity.numaNode.trim();
		const explicitNode = node !== '' && node.toLowerCase() !== 'auto';
		if (affinity.cpuPolicy === CpuPolicy.UNSPECIFIED && affinity.memoryPolicy === MemoryPolicy.UNSPECIFIED && !affinity.physicalCoresOnly && !explicitNode) {
			return undefined;
		}
		return affinity;
	}

	async function save() {
		saving = true;
		error = undefined;
		try {
			const held = { placement: draft?.placement ?? Placement.UNSPECIFIED, deviceIds: draft?.deviceIds ?? [], poolBytes: draft?.poolBytes ?? {}, memoryBytes: draft?.memoryBytes ?? 0n };
			const common = { description, runtimeId, installId, params, policy, profile, affinity: affinityPayload(), aliases, args, position: draft?.position ?? 0, ...(live.host && limits ? resources(live.host, limits) : held) };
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

	// Deletes the slot the editor opened on, which the stream drops from the live mirror before the call returns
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

<PanelHeader title={editing ? (slot?.name ?? '') : 'New slot'} lamp={slot ? slotLamp(slot.state) : undefined} shape={slot ? slotShape(slot.state) : undefined} state={slot ? enumLabel(SlotStateSchema, slot.state) : undefined} {onclose} />
<Stack gap={24}>
	<FormSection>
		<FieldRow>
			<Text bind:value={name} label="Name" max={64} required />
			<Text bind:value={description} label="Description" max={140} />
		</FieldRow>
	</FormSection>
	<FormSection title="Launch settings" info="Settings for models launched in this slot. Launching or swapping a model replaces these with the new launch settings.">
		<RuntimeFields {runtimes} bind:runtimeId bind:installId optional />
		<Text bind:value={args} label="Extra arguments" max={512} mono />
		<KeyValues bind:value={() => paramsEnv(params), (env) => setEnv(env)} label="Environment" info="Server environment variables" keyLabel="Name" addLabel="Variable" />
	</FormSection>
	{#if runtimeParams.length}
		<FormSection title="Parameters">
			<ParamsForm params={runtimeParams} bind:values={params} />
		</FormSection>
	{/if}
	{#if limits}
		<FormSection title="Memory limit">
			<p class="secondary">Maximum memory per device for models in this slot</p>
			<PoolMemory bind:value={limits} profile={live.host} />
			{#if closed}<p class="error-text secondary">A slot needs memory on at least one device</p>{/if}
		</FormSection>
	{/if}
	<FormSection title="Process affinity" info="Runtime-independent CPU affinity and NUMA memory placement applied before launching the server process.">
		<FieldRow>
			<Select bind:value={affinity.cpuPolicy} options={cpuPolicyOptions} label="CPU policy" />
			<Select bind:value={affinity.memoryPolicy} options={memoryPolicyOptions} label="Memory policy" />
		</FieldRow>
		<FieldRow>
			<Text bind:value={affinity.numaNode} label="NUMA node" placeholder="auto" max={64} mono info="Leave empty or auto to resolve from GPU PCIe locality, or enter node IDs such as 0 or 0,1" />
			<Switch bind:checked={affinity.physicalCoresOnly} label="Physical cores only" info="Pin to one logical CPU per physical core, excluding SMT siblings" />
		</FieldRow>
		<Switch bind:checked={affinity.strict} label="Strict enforcement" info="Fail launch instead of degrading when the host or container cannot apply the requested policy" />
		{#if memPolicyBlocked}
			<p class="error-text secondary">NUMA memory policy is blocked in this container ({live.host?.numa?.memoryPolicyError}). Grant CAP_SYS_NICE or permit set_mempolicy in seccomp.</p>
		{/if}
	</FormSection>
	<PolicyFields bind:policy bind:profile />
	<FormSection title="Aliases">
		{#if aliases.length}
			<div class="alias-grid" class:with-inherit={others.length > 0}>
				<FieldLabel label="Alias" />
				{#if others.length}
					<FieldLabel label="Inherits from" info="Inherit tools and policies from selected slot" />
				{/if}
				<span aria-hidden="true"></span>
				{#each aliases as alias, i (i)}
					<Text bind:value={alias.name} aria="Alias" max={64} />
					{#if others.length}
						<Select bind:value={() => alias.inheritSlotId || undefined, (v) => (alias.inheritSlotId = v ?? '')} options={others} unset={name.trim() ? `${name.trim()}, this slot` : 'this slot'} clearable />
					{/if}
					<span class="alias-remove">
						<NeoButton text aria-label="Remove alias" onclick={() => (aliases = aliases.filter((_, j) => j !== i))}>
							{#snippet icon()}<XIcon size={20} />{/snippet}
						</NeoButton>
					</span>
				{/each}
			</div>
		{/if}
		<Row>
			<NeoButton text onclick={addAlias}>
				{#snippet icon()}<PlusIcon size={16} />{/snippet}
				Alias
			</NeoButton>
		</Row>
	</FormSection>
</Stack>
<SaveBar always={!editing} {dirty} {saving} {error} label={editing ? 'Save' : 'Create'} needs={!name.trim() ? 'Name the slot' : closed ? 'Allocate slot memory on at least one device' : ''} leading={editing ? deleteButton : undefined} onsave={save} ondiscard={onclose} />
{#if slot && occupied}
	<NameConfirm bind:open={deleteOpen} title="Delete slot" name={slot.name} message="Stops the model running in it" onconfirm={remove} />
{/if}

<style>
	.alias-grid {
		display: grid;
		grid-template-columns: minmax(0, 1fr) auto;
		gap: 8px;
		align-items: start;
		min-width: 0;
	}
	.alias-grid.with-inherit {
		grid-template-columns: minmax(0, 1fr) minmax(0, 1fr) auto;
	}
	.alias-remove {
		display: inline-flex;
		align-items: center;
		justify-content: center;
		min-height: var(--nebu-input-height);
	}
</style>
