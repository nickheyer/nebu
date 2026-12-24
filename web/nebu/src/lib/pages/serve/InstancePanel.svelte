<script lang="ts">
	import { reason, rpc } from '#lib/api/transport.js';
	import { bytes, enumLabel, num, uptime, when } from '#lib/format.js';
	import { live } from '#lib/live/events.svelte.js';
	import { RouteState } from '#lib/proto/nebu/v1/gateway_pb.js';
	import { PoolKind } from '#lib/proto/nebu/v1/host_pb.js';
	import { InstanceStateSchema, ToolSupportSchema, type AllocationDelta, type Instance, type LoadedAdapter } from '#lib/proto/nebu/v1/instance_pb.js';
	import type { Runtime } from '#lib/proto/nebu/v1/runtime_pb.js';
	import { voice } from '#lib/pages/chat/voice.svelte.js';
	import { toast } from '#lib/shell/notify.svelte.js';

	import { NeoPill } from '#lib/neo/pill/index.js';
	import Bar from '#lib/ui/Bar.svelte';
	import Collapse from '#lib/ui/Collapse.svelte';
	import Conditions from '#lib/ui/Conditions.svelte';
	import Confirm from '#lib/ui/Confirm.svelte';
	import KeyRows, { type KeyRow } from '#lib/ui/KeyRows.svelte';
	import List from '#lib/ui/List.svelte';
	import ListRow from '#lib/ui/ListRow.svelte';
	import LogView from '#lib/ui/LogView.svelte';
	import PageTabs from '#lib/ui/PageTabs.svelte';
	import RowAction from '#lib/ui/RowAction.svelte';
	import Screen from '#lib/ui/Screen.svelte';
	import Skeleton from '#lib/ui/Skeleton.svelte';
	import FieldRow from '#lib/ui/fields/FieldRow.svelte';
	import FormSection from '#lib/ui/fields/FormSection.svelte';
	import Path from '#lib/ui/fields/Path.svelte';
	import SaveBar from '#lib/ui/fields/SaveBar.svelte';
	import Text from '#lib/ui/fields/Text.svelte';
	import PanelHeader from '#lib/ui/layout/PanelHeader.svelte';
	import Section from '#lib/ui/layout/Section.svelte';
	import Stack from '#lib/ui/layout/Stack.svelte';
	import { clockTick } from '#lib/ui/clock.svelte.js';
	import { deviceLabel, planBreakdown } from '#lib/ui/memory.js';
	import { instanceLamp, instanceShape } from '#lib/ui/status.js';
	import { installLabel, modelPhrase, startable, terminal } from '#lib/pages/serve/serve.js';
	import CustomConsole from '#lib/pages/serve/CustomConsole.svelte';
	import CustomRunner from '#lib/pages/serve/CustomRunner.svelte';
	import CustomWorkspace from '#lib/pages/serve/CustomWorkspace.svelte';
	import ListenBox from '#lib/pages/serve/ListenBox.svelte';
	import SpeakBox from '#lib/pages/serve/SpeakBox.svelte';

	let { instance, tab, ontab, onclose }: { instance: Instance; tab: string; ontab: (id: string) => void; onclose: () => void } = $props();

	const inst = $derived(instance);
	const id = $derived(inst.id);
	const done = $derived(terminal(inst.state));
	const install = $derived(live.installs.get(inst.installId));
	const inv = $derived(inst.inventory);
	// The name the model is asked by, its own route or its slot's, once that route is ready
	const routeName = $derived.by(() => {
		if (done || !inst.readyAt) return '';
		for (const r of live.routes.values()) {
			if (r.status?.state !== RouteState.READY) continue;
			if ((r.ownerKind === 'instance' && r.ownerId === inst.id) || (r.ownerKind === 'slot' && inst.slotId !== '' && r.ownerId === inst.slotId)) return r.name;
		}
		return '';
	});
	// How the route speaks and how it transcribes, either absent for a route that does not
	const speaks = $derived(routeName ? voice.speech.find((r) => r.name === routeName) : undefined);
	const hears = $derived(routeName ? voice.transcribers.find((t) => t.name === routeName) : undefined);

	$effect(() => {
		if (!routeName) return;
		if (!voice.loaded) void voice.load();
	});

	// The runtime the launch runs on, read once for its name and what it declares of each parameter
	let runtime = $state<Runtime | undefined>(undefined);
	let runtimeError = $state('');
	const runtimeOf = $derived(inst.runtimeId);
	$effect(() => {
		const runtimeId = runtimeOf;
		runtime = undefined;
		runtimeError = '';
		rpc.runtimes
			.listRuntimes({})
			.then((res) => (runtime = res.runtimes.find((r) => r.runtime?.id === runtimeId)?.runtime))
			.catch((err) => (runtimeError = reason(err)));
	});

	const customInv = $derived(inv?.custom);
	const isCustom = $derived(customInv !== undefined || runtime?.custom === true);
	const workspaceKey = $derived(inst.slotId || inst.name || inst.id);
	const canRunCustom = $derived(
		!done &&
			isCustom &&
			((customInv?.operations.length ?? 0) > 0 ||
				(customInv?.ports ?? []).some((p) => {
					const proto = p.protocol.toLowerCase();
					return proto !== 'tcp' && proto !== 'udp';
				}) ||
				routeName !== '')
	);

	// Errors lead when any, then custom console/runner/workspace, adapters, processes and the formation
	const tabs = $derived.by(() => {
		const list = [{ id: 'overview', label: 'Overview' }];
		if (!done && customInv?.stdin) list.push({ id: 'console', label: 'Console' });
		if (canRunCustom) list.push({ id: 'runner', label: 'Runner' });
		if (isCustom && workspaceKey) list.push({ id: 'workspace', label: 'Workspace' });
		list.push({ id: 'logs', label: 'Logs' });
		if (!done && inst.adapters) list.push({ id: 'adapters', label: 'Adapters' });
		if (inst.ranks.length > 1) list.push({ id: 'ranks', label: 'Processes' });
		if (inst.seat) list.push({ id: 'seat', label: 'Formation' });
		return inst.error || inst.triage.length ? [{ id: 'triage', label: 'Errors' }, ...list] : list;
	});
	const active = $derived(tabs.some((t) => t.id === tab) ? tab : (tabs[0]?.id ?? 'overview'));

	const rows = $derived.by((): KeyRow[] => [
		{ label: 'model', value: modelPhrase(inst) },
		{ label: 'runtime', value: [runtime?.name || inst.runtimeId, install ? installLabel(install) : ''].filter(Boolean).join(' ') },
		{ label: 'endpoint', value: inst.endpoint, mono: true, copy: inst.endpoint !== '' },
		{ label: 'pid', value: inst.pid ? String(inst.pid) : '', mono: true },
		{ label: 'restarts', value: num(inst.restarts) },
		{ label: 'context', value: inv?.contextLength ? `${num(inv.contextLength)} tokens` : '' },
		{ label: 'quantization', value: inv?.quantization ?? '' },
		{ label: 'accelerator', value: inv?.accelerator ?? '' },
		{ label: 'modalities', value: inv?.modalities.join(', ') ?? '' },
		{ label: 'template', value: inst.template ? `${inst.template.source || inst.template.error}, tools ${enumLabel(ToolSupportSchema, inst.template.tools)}` : '' }
	]);

	function formatRanges(ids: number[]): string {
		if (!ids.length) return '';
		const sorted = [...new Set(ids)].sort((a, b) => a - b);
		const parts: string[] = [];
		let start = sorted[0]!;
		let prev = start;
		for (let i = 1; i < sorted.length; i++) {
			const cur = sorted[i]!;
			if (cur === prev + 1) {
				prev = cur;
				continue;
			}
			parts.push(start === prev ? String(start) : `${start}-${prev}`);
			start = prev = cur;
		}
		parts.push(start === prev ? String(start) : `${start}-${prev}`);
		return parts.join(',');
	}

	const affinityRows = $derived.by((): KeyRow[] => {
		const aff = inst.affinity;
		if (!aff) return [];
		const out: KeyRow[] = [
			{ label: 'locality', value: aff.achieved ? 'achieved' : 'degraded', color: aff.achieved ? 'success' : 'warning' },
			{ label: 'target nodes', value: formatRanges(aff.targetNodes), mono: true },
			{ label: 'target cache domains', value: formatRanges(aff.targetCacheDomains), mono: true },
			...(aff.targetCacheDomains.length === 0 && aff.requested?.cacheDomains ? [{ label: 'requested cache domains', value: aff.requested.cacheDomains, mono: true }] : []),
			{ label: 'target CPUs', value: formatRanges(aff.targetCpus), mono: true },
			{ label: 'observed CPUs', value: aff.observedCpus, mono: true },
			{ label: 'memory policy', value: aff.observedMemoryPolicy || (aff.memoryPolicyApplied ? 'applied' : 'not applied'), mono: true }
		];
		if (aff.memoryNodes.length) {
			out.push({ label: 'local memory', value: `${(aff.localMemoryRatio * 100).toFixed(1)}% (anon ${(aff.localAnonRatio * 100).toFixed(1)}%)` });
		}
		if (aff.detail) {
			out.push({ label: 'detail', value: aff.detail });
		}
		return out;
	});

	const planRows = $derived.by((): KeyRow[] => {
		const plan = inst.plan;
		if (!plan || plan.remote) return [];
		const bd = planBreakdown(plan);
		const out: KeyRow[] = [
			{ label: 'weights', value: bd.weights > 0n ? bytes(bd.weights) : '' },
			{ label: 'KV cache', value: bd.cache > 0n ? bytes(bd.cache) : '' },
			{ label: 'compute buffers', value: bd.compute > 0n ? bytes(bd.compute) : '' },
			{ label: 'overhead', value: bd.overhead > 0n ? bytes(bd.overhead) : '' },
			{ label: 'host reserve', value: bd.reserve > 0n ? bytes(bd.reserve) : '' }
		];
		if (plan.deviceExpertLayers.length) {
			out.push({ label: 'device expert layers', value: `${formatRanges(plan.deviceExpertLayers)} (${plan.deviceExpertLayers.length})`, mono: true });
		}
		if (plan.hostExpertLayers.length) {
			out.push({ label: 'host expert layers', value: `${formatRanges(plan.hostExpertLayers)} (${plan.hostExpertLayers.length})`, mono: true });
		}
		return out;
	});

	// Placement parameters comparing requested overrides, effective values, and unconstrained planner recommendations
	const placementParamRows = $derived.by(() => {
		const plan = inst.plan;
		if (!plan || plan.remote) return [];
		const req = plan.requestedParams ?? {};
		const rec = plan.recommendedParams ?? {};
		const eff = Object.keys(plan.effectiveParams ?? {}).length ? plan.effectiveParams : plan.params;
		const keys = new Set<string>(Object.keys(rec));
		for (const k of Object.keys(req)) {
			if (k in rec || k === 'n_cpu_moe' || k === 'n_gpu_layers' || k === 'cpu_moe' || k === 'n_ctx' || k === 'kv_offload' || k === 'moe_cache_mib') keys.add(k);
		}
		const sorted = [...keys].sort();
		let hasDiffOrReq = false;
		const rows = sorted.map((name) => {
			const requested = req[name] ?? '';
			const effective = eff[name] ?? '';
			const recommended = rec[name] ?? '';
			if (requested !== '' || (recommended !== '' && effective !== recommended)) hasDiffOrReq = true;
			return { name, requested: requested || 'auto', effective: effective || '-', recommended: recommended || '-', differs: recommended !== '' && effective !== recommended };
		});
		return hasDiffOrReq ? rows : [];
	});

	function formatDelta(d: AllocationDelta): string {
		const sign = d.deltaBytes < 0n ? '-' : '+';
		const abs = d.deltaBytes < 0n ? -d.deltaBytes : d.deltaBytes;
		const pct = d.estimatedBytes > 0n ? ` (${d.errorPercent >= 0 ? '+' : ''}${d.errorPercent.toFixed(1)}%)` : '';
		return `${sign}${bytes(abs)}${pct}`;
	}

	const allocationRows = $derived.by(() => {
		const alloc = inst.allocation;
		if (!alloc) return [];
		const entries: Array<{ label: string; delta: AllocationDelta }> = [];
		const push = (label: string, delta: AllocationDelta | undefined) => {
			if (delta) entries.push({ label, delta });
		};
		push('device total', alloc.deviceTotal);
		push('host total', alloc.hostTotal);
		push('device weights', alloc.deviceWeights);
		push('host weights', alloc.hostWeights);
		push('device cache', alloc.deviceCache);
		push('host cache', alloc.hostCache);
		push('device compute', alloc.deviceCompute);
		for (const detail of alloc.details) push(detail.key, detail);
		return entries;
	});

	// Planned and measured bytes per pool the plan touches, measured by the processes the host attributes
	const poolBars = $derived.by(() => {
		const plan = inst.plan;
		if (!plan) return [];
		const hostPools = plan.pools.filter((p) => p.kind === PoolKind.HOST).length;
		const devPools = plan.pools.filter((p) => p.kind !== PoolKind.HOST).length;
		return plan.pools.map((pu) => {
			const devices = (live.host?.devices ?? []).filter((d) => d.poolId === pu.poolId);
			const ids = devices.map((d) => d.id);
			const measured = (live.host?.processes ?? []).filter((p) => p.instanceId === inst.id && ids.includes(p.deviceId)).reduce((n, p) => n + Number(p.bytes), 0);
			const sample = inst.measurements.find(
				(m) =>
					m.key === pu.poolId ||
					m.key === `device.used.${pu.poolId}` ||
					(pu.kind === PoolKind.HOST && hostPools === 1 && m.key === 'host.used') ||
					(pu.kind !== PoolKind.HOST && devPools === 1 && m.key === 'device.used')
			);
			return {
				id: pu.poolId,
				label: devices.map((d) => deviceLabel(live.host, d)).join(' ') || pu.poolId,
				planned: Number(pu.usedBytes),
				measured: measured || Number(sample?.bytes ?? 0),
				capacity: Number(pu.capacityBytes)
			};
		});
	});

	// What the launch set and what the runtime picked for the rest, in the runtime's order and names
	const paramRows = $derived.by((): KeyRow[] => {
		const known = runtime?.params ?? [];
		const byName = new Map(known.map((p, i) => [p.name, { param: p, at: i }]));
		const at = (name: string) => byName.get(name)?.at ?? known.length;
		return Object.entries(inst.params)
			.sort(([a], [b]) => at(a) - at(b) || a.localeCompare(b))
			.map(([name, value]) => {
				const p = byName.get(name)?.param;
				return { label: p?.label || name, value: [value, p?.unit].filter(Boolean).join(' '), mono: true, tip: name };
			});
	});

	let adapters = $state<LoadedAdapter[] | undefined>(undefined);
	let adapterName = $state('');
	let adapterPath = $state('');
	let loadingAdapter = $state(false);

	$effect(() => {
		if (active !== 'adapters' || done) return;
		const target = id;
		adapters = undefined;
		void listAdapters(target);
	});

	async function listAdapters(target: string) {
		try {
			adapters = (await rpc.instances.listAdapters({ id: target })).adapters;
		} catch (err) {
			toast.error('Could not load adapters', reason(err));
		}
	}

	async function loadAdapter() {
		const name = adapterName.trim();
		const path = adapterPath.trim();
		loadingAdapter = true;
		try {
			await rpc.instances.loadAdapter({ id: inst.id, name, path });
			toast.success(`Loaded ${name}`);
			clearAdapter();
			await listAdapters(id);
		} catch (err) {
			toast.error('Adapter load failed', reason(err));
		} finally {
			loadingAdapter = false;
		}
	}

	function clearAdapter() {
		adapterName = '';
		adapterPath = '';
	}

	async function unloadAdapter(name: string) {
		try {
			await rpc.instances.unloadAdapter({ id: inst.id, name });
			await listAdapters(id);
		} catch (err) {
			toast.error('Adapter unload failed', reason(err));
		}
	}

	async function stop() {
		try {
			await rpc.instances.stopInstance({ id: inst.id });
		} catch (err) {
			toast.error('Stop failed', reason(err));
		}
	}

	let starting = $state(false);

	async function start() {
		starting = true;
		try {
			await rpc.instances.startInstance({ id: inst.id });
			toast.success(`Starting ${inst.name}`);
		} catch (err) {
			toast.error('Start failed', reason(err));
		} finally {
			starting = false;
		}
	}

	// A log source bound to the instance id alone, so live updates of the record keep the stream open
	const logs = $derived.by(() => {
		const target = id;
		return (tail: number, follow: boolean, signal: AbortSignal) => {
			const stream = rpc.instances.logs({ id: target, tail, follow }, { signal });
			return (async function* () {
				for await (const res of stream) yield res.lines;
			})();
		};
	});
</script>

{#snippet stopButton()}
	<Confirm label="Stop" question="Stop {inst.name}?" danger placement="top-start" onconfirm={stop} />
{/snippet}

<PanelHeader title={inst.name} lamp={instanceLamp(inst.state)} shape={instanceShape(inst.state)} state={enumLabel(InstanceStateSchema, inst.state)} subtitle={inst.readyAt && !done ? `up ${uptime(inst.readyAt, clockTick.now)}` : when(inst.stoppedAt ?? inst.createdAt)} {onclose} />
<PageTabs {tabs} {active} onchange={ontab} />
<div class="body">
	{#if active === 'overview'}
		<Stack gap={16}>
			<KeyRows {rows} />
			{#if customInv}
				<Section title="Custom runtime" level={3}>
					<Stack gap={12}>
						<KeyRows
							dense
							rows={[
								{ label: 'tool server', value: customInv.toolServer, mono: true, copy: customInv.toolServer !== '' },
								{ label: 'console stdin', value: customInv.stdin ? 'enabled' : '' },
								{ label: 'bundle dir', value: customInv.bundleDir, mono: true, copy: customInv.bundleDir !== '' },
								{ label: 'state dir', value: customInv.stateDir, mono: true, copy: customInv.stateDir !== '' }
							]}
						/>
						{#if customInv.ports.length}
							<List head={{ primary: 'Port', facts: ['Protocol', 'Binding'] }}>
								{#each customInv.ports as p (p.name)}
									<ListRow
										primary={p.name}
										facts={[
											{ value: p.protocol, mono: true },
											{ value: `${p.address || '127.0.0.1'}:${p.port}`, mono: true }
										]}
									/>
								{/each}
							</List>
						{/if}
						{#if customInv.exposures.length}
							<List head={{ primary: 'Exposure', secondary: 'Target', facts: ['Auth'] }}>
								{#each customInv.exposures as ex, i (`${ex.kind}:${ex.target}:${i}`)}
									<ListRow
										primary={ex.url || ex.target || ex.kind}
										primaryKind={ex.url.startsWith('http://') || ex.url.startsWith('https://') || ex.url.startsWith('/') ? 'path' : 'text'}
										secondary={[ex.kind, ex.port ? `port ${ex.port}` : ''].filter(Boolean).join(' · ')}
										facts={[{ value: ex.auth || 'gateway' }]}
									>
										{#snippet badges()}
											{#if ex.stripPrefix}<NeoPill size="small" tinted label="strip prefix" />{/if}
										{/snippet}
										{#snippet action()}
											{#if ex.url.startsWith('http://') || ex.url.startsWith('https://') || ex.url.startsWith('/')}
												<a class="ext-link" href={ex.url} target="_blank" rel="noreferrer">Open</a>
											{/if}
										{/snippet}
									</ListRow>
								{/each}
							</List>
						{/if}
					</Stack>
				</Section>
			{/if}
			{#if speaks}
				<Section title="Speech" level={3}>
					<SpeakBox route={speaks} />
				</Section>
			{/if}
			{#if hears}
				<Section title="Transcription" level={3}>
					<ListenBox route={hears} />
				</Section>
			{/if}
			{#if poolBars.length || planRows.some((r) => r.value !== '')}
				<Section title="Memory" level={3}>
					<Stack gap={8}>
						{#each poolBars as b (b.id)}
							<div class="pool">
								<span class="poolid">{b.label}</span>
								<span class="track">
									<Bar segments={[{ kind: 'used', label: 'used', bytes: b.measured }, { kind: 'planned', label: 'planned and not used', bytes: Math.max(0, b.planned - b.measured) }]} total={Math.max(b.capacity, b.planned, b.measured)} format={(n) => bytes(n)} />
								</span>
								<span class="secondary nowrap">{bytes(b.measured)} used of {bytes(b.planned)} planned</span>
							</div>
						{/each}
						{#if planRows.some((r) => r.value !== '')}
							<KeyRows dense rows={planRows} />
						{/if}
						{#if placementParamRows.length || allocationRows.length}
							<Collapse label="Placement & allocation details" quiet indent={false}>
								<Stack gap={12}>
									{#if placementParamRows.length}
										<List head={{ primary: 'Placement param', facts: ['Requested', 'Effective', 'Recommended'] }}>
											{#each placementParamRows as pr (pr.name)}
												<ListRow lamp={pr.differs ? 'warning' : undefined} primary={pr.name} primaryWidth="16ch" facts={[{ value: pr.requested, mono: true }, { value: pr.effective, mono: true }, { value: pr.recommended, mono: true }]} />
											{/each}
										</List>
									{/if}
									{#if allocationRows.length}
										<List head={{ primary: 'Estimated vs measured', facts: ['Estimated', 'Measured', 'Delta'] }}>
											{#each allocationRows as ar (ar.label)}
												<ListRow primary={ar.label} primaryWidth="16ch" facts={[{ value: bytes(ar.delta.estimatedBytes), mono: true }, { value: bytes(ar.delta.measuredBytes), mono: true }, { value: formatDelta(ar.delta), mono: true }]} />
											{/each}
										</List>
									{/if}
								</Stack>
							</Collapse>
						{/if}
						{#if inst.allocation?.weightsMismatch}
							<List>
								<ListRow lamp="warning" primary="Measured weight placement diverges from planned placement" primaryKind="message" />
							</List>
						{/if}
					</Stack>
				</Section>
			{/if}
			{#if inst.affinity}
				<Section title="Process affinity" level={3}>
					<Stack gap={8}>
						<KeyRows dense rows={affinityRows} />
						{#if inst.affinity.memoryNodes.length}
							<List head={{ primary: 'NUMA node', facts: ['Total', 'Anon', 'File'] }}>
								{#each inst.affinity.memoryNodes as nm (nm.node)}
									<ListRow primary="node {nm.node}" primaryWidth="12ch" facts={[{ value: bytes(nm.bytes) }, { value: bytes(nm.anonBytes) }, { value: bytes(nm.fileBytes) }]} />
								{/each}
							</List>
						{/if}
						{#if inst.affinity.warnings.length}
							<List>
								{#each inst.affinity.warnings as warn (warn)}
									<ListRow lamp="warning" primary={warn} primaryKind="message" />
								{/each}
							</List>
						{/if}
					</Stack>
				</Section>
			{/if}
			<Conditions conditions={inst.conditions} />
			{#if runtimeError}
				<p class="error-text failure">{runtimeError}</p>
			{:else if runtime && paramRows.length}
				<Section title="Parameters" level={3}>
					<KeyRows dense rows={paramRows} />
				</Section>
			{/if}
			{#if inst.command.length}
				<Section title="Command" level={3}>
					<Screen><code class="cmd">{inst.command.join(' ')}</code></Screen>
				</Section>
			{/if}
		</Stack>
	{:else if active === 'console' && !done && customInv?.stdin}
		<CustomConsole instanceId={inst.id} name={inst.name} logsSource={logs} />
	{:else if active === 'runner' && canRunCustom}
		<CustomRunner routeName={routeName || inst.name} operations={customInv?.operations ?? []} ports={customInv?.ports ?? []} toolServer={customInv?.toolServer ?? ''} />
	{:else if active === 'workspace' && isCustom && workspaceKey}
		<CustomWorkspace kind="slot" targetId={workspaceKey} />
	{:else if active === 'logs'}
		<LogView source={logs} name={inst.name} />
	{:else if active === 'adapters'}
			<Stack gap={24}>
				{#if adapters === undefined}
					<Skeleton rows={2} dot={false} primary="24ch" secondary="40ch" facts={0} menu={false} />
				{:else if adapters.length}
					<List head={{ primary: 'Adapter', secondary: 'Path' }}>
						{#each adapters as a (a.name)}
							<ListRow primary={a.name} secondary={a.path} secondaryKind="path">
								{#snippet action()}<Confirm label="Unload" question="Unload {a.name}?" danger onconfirm={() => unloadAdapter(a.name)} />{/snippet}
							</ListRow>
						{/each}
					</List>
				{/if}
				<FormSection title="Load adapter" info="LoRA adapter selected by name in each request">
					<FieldRow>
						<Text bind:value={adapterName} label="Name" max={64} required />
						<Path bind:value={adapterPath} label="File" />
					</FieldRow>
				</FormSection>
			</Stack>
			<SaveBar dirty={adapterName !== '' || adapterPath !== ''} saving={loadingAdapter} label="Load" needs={!adapterName.trim() ? 'Name the adapter' : !adapterPath.trim() ? 'Choose an adapter file' : ''} leading={stopButton} onsave={loadAdapter} ondiscard={clearAdapter} />
	{:else if active === 'ranks'}
		<List head={{ primary: 'Process', secondary: 'Endpoint' }}>
			{#each inst.ranks as r (r.rank)}
				<ListRow lamp={r.healthy ? 'success' : 'error'} primary="rank {r.rank}" primaryTip="pid {r.pid}{r.port ? `\nport ${r.port}` : ''}{r.affinity?.targetCacheDomains.length ? `\ncache domains ${formatRanges(r.affinity.targetCacheDomains)}` : ''}{r.affinity?.detail ? `\n${r.affinity.detail}` : ''}{r.affinity?.warnings.length ? `\n${r.affinity.warnings.join('\n')}` : ''}" primaryWidth="10ch" secondary={r.endpoint} secondaryKind="address" secondaryWidth="24ch" facts={r.affinity ? [{ value: r.affinity.achieved ? 'local' : 'degraded' }] : undefined} />
			{/each}
		</List>
	{:else if active === 'seat' && inst.seat}
		<Stack gap={16}>
			<KeyRows
				rows={[
					{ label: 'formation', value: inst.seat.name || inst.seat.formationId, href: `/mesh/formations/${encodeURIComponent(inst.seat.formationId)}` },
					{ label: 'role and rank', value: `${inst.seat.role} ${inst.seat.rank}` },
					{ label: 'layers', value: inst.seat.layerTo ? `${inst.seat.layerFrom} to ${inst.seat.layerTo}` : 'every layer' },
					{ label: 'transport', value: inst.transport || 'pending' },
					{ label: 'rendezvous', value: inst.seat.rendezvous, mono: true, copy: inst.seat.rendezvous !== '' }
				]}
			/>
			{#if inst.seat.peers.length}
				<List head={{ primary: 'Peer', secondary: 'Role', facts: ['Address'] }}>
					{#each inst.seat.peers as p (p.nodeId + p.rank)}
						<ListRow primary={live.nodes.get(p.nodeId)?.name ?? p.nodeId} secondary="{p.role} {p.rank}" secondaryWidth="16ch" facts={[{ value: p.address, mono: true }]} />
					{/each}
				</List>
			{/if}
		</Stack>
	{:else if active === 'triage'}
		<Stack gap={12}>
			{#if inst.error}<p class="error-text failure">{inst.error}</p>{/if}
			{#if inst.triage.length}
				<List head={{ primary: 'Error', secondary: 'Fix' }}>
					{#each inst.triage as t (t.id)}
						<ListRow lamp="error" primary={t.summary} primaryKind="text" primaryTip={t.line} primaryWidth="32ch" secondary={t.hint} secondaryKind="message" secondaryWidth="64ch" />
					{/each}
				</List>
			{/if}
		</Stack>
	{/if}
	{#if !done && active !== 'adapters'}
		<div class="actions">{@render stopButton()}</div>
	{:else if startable(inst)}
		<div class="actions"><RowAction label="Start" loading={starting} onclick={start} /></div>
	{/if}
</div>

<style>
	.body {
		display: flex;
		flex-direction: column;
		gap: var(--nebu-space-4);
		margin-top: var(--nebu-space-3);
	}
	.actions {
		display: flex;
		justify-content: flex-start;
	}
	.pool {
		display: flex;
		gap: var(--nebu-space-3);
		align-items: center;
		min-height: var(--nebu-row-dense);
	}
	.poolid {
		flex: 0 0 10ch;
	}
	.track {
		display: flex;
		flex: 1 1 auto;
		min-width: 0;
	}
	.cmd,
	.failure {
		white-space: pre-wrap;
		overflow-wrap: anywhere;
	}
	.ext-link {
		font-size: var(--nebu-text-xs);
		color: var(--nebu-primary);
		text-decoration: none;
	}
	.ext-link:hover {
		text-decoration: underline;
	}
</style>
