<script lang="ts">
	import { onDestroy, onMount } from 'svelte';
	import { timestampFromDate } from '@bufbuild/protobuf/wkt';
	import { NeoButton } from '#lib/neo/buttons/index.js';
	import { isCancel, reason, rpc } from '#lib/api/transport.js';
	import { bytes, bytesIn, byteUnit, factLabel, perMinute, thin, when } from '#lib/format.js';
	import { live } from '#lib/live/events.svelte.js';
	import { EventKind } from '#lib/proto/nebu/v1/event_pb.js';
	import type { GatewayStatus, Trace } from '#lib/proto/nebu/v1/gateway_pb.js';
	import { DeviceKind, PoolKind, ProbeStatus, type CacheDomain, type Device, type ProbeResult, type ProcessUse, type Storage } from '#lib/proto/nebu/v1/host_pb.js';
	import type { Instance } from '#lib/proto/nebu/v1/instance_pb.js';
	import { toast } from '#lib/shell/notify.svelte.js';

	import Bar, { type Segment } from '#lib/ui/Bar.svelte';
	import Collapse from '#lib/ui/Collapse.svelte';
	import Empty from '#lib/ui/Empty.svelte';
	import Facts from '#lib/ui/Facts.svelte';
	import KeyRows from '#lib/ui/KeyRows.svelte';
	import List from '#lib/ui/List.svelte';
	import ListRow, { type Fact } from '#lib/ui/ListRow.svelte';
	import LogView from '#lib/ui/LogView.svelte';
	import Mark from '#lib/ui/Mark.svelte';
	import MemoryLegend from '#lib/ui/MemoryLegend.svelte';
	import Skeleton from '#lib/ui/Skeleton.svelte';
	import Sparkline from '#lib/ui/Sparkline.svelte';
	import Swatch from '#lib/ui/Swatch.svelte';
	import Tip from '#lib/ui/Tip.svelte';
	import Card from '#lib/ui/layout/Card.svelte';
	import Columns from '#lib/ui/layout/Columns.svelte';
	import PageHeader from '#lib/ui/layout/PageHeader.svelte';
	import Stack from '#lib/ui/layout/Stack.svelte';
	import { clockTick } from '#lib/ui/clock.svelte.js';
	import { poolBars, poolTitle, type PoolBar } from '#lib/ui/memory.js';
	import { instanceLamp, instanceShape } from '#lib/ui/status.js';
	import { hostTabs } from '#lib/pages/host/tabs.js';
	import { launchEntry, modelPhrase, terminal } from '#lib/pages/serve/serve.js';
	import { buckets, sparkBuckets, started, windowFacts } from '#lib/pages/traffic/traffic.js';
	import ArrowsClockwiseIcon from 'phosphor-svelte/lib/ArrowsClockwiseIcon';

	let { tab = 'overview' }: { tab?: string } = $props();

	// Minutes of traffic the overview reads
	const trafficMinutes = 15;

	const profile = $derived(live.host);
	let refreshing = $state(false);
	let gateway = $state<GatewayStatus | undefined>(undefined);
	let gatewayError = $state('');
	let traces = $state<Trace[]>([]);
	let tracesSettled = $state(false);
	let tracesError = $state('');
	const stop = new AbortController();
	onDestroy(() => stop.abort());

	// Every trace of the window, without bodies
	async function loadTraces() {
		try {
			const from = timestampFromDate(new Date(Date.now() - trafficMinutes * 60_000));
			traces = (await rpc.gateway.listTraces({ from, limit: 0 }, { signal: stop.signal })).traces;
			tracesError = '';
		} catch (err) {
			if (isCancel(err)) return;
			tracesError = reason(err);
		} finally {
			tracesSettled = true;
		}
	}

	// The overview reads the daemon's listeners once and the traffic as it arrives, the log tab neither
	onMount(() => {
		if (tab !== 'overview') return;
		void rpc.gateway
			.getGatewayStatus({}, { signal: stop.signal })
			.then((r) => (gateway = r.status))
			.catch((err) => {
				if (!isCancel(err)) gatewayError = reason(err);
			});
		void loadTraces();
		let timer: ReturnType<typeof setTimeout> | undefined;
		const off = live.on(EventKind.TRACE, () => {
			timer ??= setTimeout(() => {
				timer = undefined;
				void loadTraces();
			}, 1000);
		});
		return () => {
			clearTimeout(timer);
			off();
		};
	});

	const windowFrom = $derived(clockTick.now - trafficMinutes * 60_000);
	const windowed = $derived(traces.filter((t) => started(t) >= windowFrom));
	const trafficFacts = $derived(windowFacts(windowed, windowFrom, clockTick.now));
	const serving = $derived([...live.instances.values()].filter((i) => !terminal(i.state)).sort((a, b) => a.name.localeCompare(b.name)));

	// Failed checks first, then the ones that passed, then the skipped
	const order = [ProbeStatus.FAILED, ProbeStatus.OK, ProbeStatus.SKIPPED];
	const probes = $derived([...(profile?.probes ?? [])].sort((a, b) => order.indexOf(a.status) - order.indexOf(b.status)));
	// Host facts beyond the os and arch the platform row already reads
	const facts = $derived(
		Object.entries(profile?.facts ?? {})
			.filter(([k]) => k !== 'os' && k !== 'arch')
			.sort(([a], [b]) => a.localeCompare(b))
	);

	const bars = $derived(poolBars(profile, live.instances.values(), live.slots.values()));
	const kinds = $derived(bars.flatMap((b) => b.segments.filter((s) => s.bytes > 0).map((s) => s.kind)));

	// Probes the host again and checks its dependencies as one task
	async function refresh() {
		refreshing = true;
		try {
			await rpc.host.doctor({});
			toast.success('Probing host');
		} catch (err) {
			toast.error('Probe failed', reason(err));
		} finally {
			refreshing = false;
		}
	}

	function tracesOf(inst: Instance): Trace[] {
		return windowed.filter((t) => t.instanceId === inst.id || t.seats.includes(inst.id));
	}

	function hostLogs(tail: number, follow: boolean, signal: AbortSignal) {
		const stream = rpc.host.logs({ tail, follow }, { signal });
		return (async function* () {
			for await (const res of stream) yield res.lines;
		})();
	}

	function processesOf(bar: PoolBar) {
		const ids = new Set(bar.devices.map((d) => d.id));
		return (profile?.processes ?? []).filter((p) => ids.has(p.deviceId)).sort((a, b) => Number(b.bytes - a.bytes));
	}

	// Memory is accounted per process on accelerators only, never on the host's RAM
	function accelerated(bar: PoolBar): boolean {
		return bar.devices.some((d) => d.kind !== DeviceKind.CPU);
	}

	function processName(p: ProcessUse): string {
		return p.instanceName || p.command || String(p.pid);
	}

	// The pid stands beside a named process and is left out when it is the name
	function processFacts(p: ProcessUse): Fact[] {
		const named = p.instanceName !== '' || p.command !== '';
		return [...(named ? [{ value: String(p.pid), tip: 'pid', mono: true }] : []), { value: bytes(p.bytes) }];
	}

	const pcieFactKeys = new Set([
		'pcie_gen',
		'pcie_width',
		'pcie_max_gen',
		'pcie_max_width',
		'pcie_peak_gen',
		'pcie_peak_width',
		'pstate',
		'gpu_util_pct',
		'mem_util_pct'
	]);

	type PcieInfo = {
		cur: string;
		max: string;
		peak: string;
		state: string;
	};

	function formatLink(gen?: string, width?: string): string {
		return [gen ? `Gen${gen}` : '', width ? `x${width}` : ''].filter(Boolean).join(' ');
	}

	function pcieInfo(d: Device): PcieInfo | undefined {
		const cur = formatLink(d.facts['pcie_gen'], d.facts['pcie_width']);
		const max = formatLink(d.facts['pcie_max_gen'], d.facts['pcie_max_width']);
		const peak = formatLink(d.facts['pcie_peak_gen'], d.facts['pcie_peak_width']);
		const pstate = (d.facts['pstate'] ?? '').trim();
		const utilRaw = d.facts['gpu_util_pct'];
		const gpuUtil = utilRaw !== undefined && utilRaw !== '' && Number.isFinite(Number(utilRaw)) ? Number(utilRaw) : undefined;
		const memUtilRaw = d.facts['mem_util_pct'];
		const memUtil = memUtilRaw !== undefined && memUtilRaw !== '' && Number.isFinite(Number(memUtilRaw)) ? Number(memUtilRaw) : undefined;
		const state = [pstate, gpuUtil !== undefined ? `${gpuUtil.toFixed(0)}%` : '', memUtil !== undefined && memUtil > 0 ? `${memUtil.toFixed(0)}% mem` : ''].filter(Boolean).join(' · ');
		if (!cur && !max && !peak && !state) return undefined;
		return { cur, max, peak, state };
	}

	function deviceRows(d: Device) {
		const link = pcieInfo(d);
		const pcieRows = link
			? [
					...(link.cur ? [{ label: 'PCIe link', value: link.cur, mono: true }] : []),
					...(link.max && link.max !== link.cur ? [{ label: 'PCIe max', value: link.max, mono: true }] : []),
					...(link.peak && link.peak !== link.cur ? [{ label: 'PCIe peak', value: link.peak, mono: true }] : []),
					...(link.state ? [{ label: 'GPU state', value: link.state, mono: true }] : [])
				]
			: [];
		return [
			{ label: 'ID', value: d.id, mono: true, copy: true },
			{ label: 'vendor', value: d.vendor },
			{ label: 'name', value: d.name },
			{ label: 'memory', value: d.memoryTotalBytes ? `${bytes(d.memoryTotalBytes - d.memoryFreeBytes)} of ${bytes(d.memoryTotalBytes)}` : poolMemory(d.poolId) },
			...pcieRows,
			...Object.entries(d.facts)
				.filter(([k]) => !pcieFactKeys.has(k))
				.sort(([a], [b]) => a.localeCompare(b))
				.map(([k, v]) => ({ label: factLabel(k), value: v, mono: true }))
		];
	}

	function formatL3(sizeBytes: bigint): string {
		if (sizeBytes <= 0n) return '';
		const mib = 1024n * 1024n;
		if (sizeBytes >= mib) {
			return sizeBytes % mib === 0n ? `${Number(sizeBytes / mib)} MiB` : `${(Number(sizeBytes) / Number(mib)).toFixed(1)} MiB`;
		}
		if (sizeBytes >= 1024n) return `${Math.round(Number(sizeBytes) / 1024)} KiB`;
		return `${Number(sizeBytes)} B`;
	}

	function cacheDomainSummary(domains: CacheDomain[]): string {
		if (!domains.length) return '';
		const sizes = new Set(domains.map((d) => d.sizeBytes).filter((s) => s > 0n));
		const cores = new Set(domains.map((d) => d.physicalCpus.length).filter((c) => c > 0));
		const count = domains.length === 1 ? '1 CCD' : `${domains.length} CCDs`;
		const l3 = sizes.size === 1 ? `${formatL3([...sizes][0]!)} L3` : '';
		const per = cores.size === 1 ? `${[...cores][0]} cores/CCD` : '';
		return [count, l3, per].filter(Boolean).join(' · ');
	}

	// The pool a device without memory of its own draws on
	function poolMemory(poolId: string): string {
		const pool = profile?.pools.find((p) => p.id === poolId);
		return pool ? `${bytes(pool.totalBytes)} ${poolTitle(pool.kind as PoolKind)}` : '';
	}

	// Used over total in the unit of the total, such as 3.1 / 12.0 GB
	function usedOverTotal(used: number | bigint, total: number | bigint): string {
		return `${bytesIn(used, total)}${thin}/${thin}${bytesIn(total, total)}${thin}${byteUnit(total)}`;
	}

	function storageUsed(s: Storage): number {
		return Number(s.totalBytes - s.freeBytes);
	}

	const holdFills: Segment['kind'][] = ['used', 'reservation', 'planned'];

	// What each use holds on a mount, in the order the mount lists its uses, each in its own fill
	function storageHolds(s: Storage): Segment[] {
		const at = (key: string) => s.uses.indexOf(key.split(', ')[0]!);
		return Object.entries(s.useBytes)
			.sort(([a], [b]) => at(a) - at(b))
			.map(([label, n], i) => ({ kind: holdFills[i % holdFills.length]!, label, bytes: Number(n) }));
	}

	// Each use's bytes in its fill, the rest of the mount's use in grey
	function storageSegments(s: Storage): Segment[] {
		const holds = storageHolds(s);
		const other = Math.max(0, storageUsed(s) - holds.reduce((sum, h) => sum + h.bytes, 0));
		return [...holds, { kind: 'other', label: 'other', bytes: other }, { kind: 'free', label: 'free', bytes: Number(s.freeBytes) }];
	}

	function probeState(p: ProbeResult): 'ok' | 'failed' | 'skipped' {
		return p.status === ProbeStatus.OK ? 'ok' : p.status === ProbeStatus.FAILED ? 'failed' : 'skipped';
	}

	// What came of a probe in a word, a skipped one being a thing this host does not have
	function probeWord(p: ProbeResult): string {
		return p.status === ProbeStatus.OK ? 'found' : p.status === ProbeStatus.FAILED ? 'failed' : 'not here';
	}

	function formatRanges(ids: number[]): string {
		if (!ids.length) return '-';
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
</script>

{#snippet deviceRow(bar: PoolBar)}
	<ListRow primary={bar.name || bar.label} primaryWidth="30ch">
		{#snippet leading()}<span class="devlabel">{bar.label}</span>{/snippet}
		{#snippet instrument()}
			<div class="gauge">
				<span class="track"><Bar segments={bar.segments} total={bar.total} format={(n) => bytes(n)} /></span>
				<Tip text="{bytes(bar.free)} free" tag="span"><span class="reading">{usedOverTotal(bar.used, bar.total)}</span></Tip>
			</div>
		{/snippet}
		{#snippet expand()}
			<Stack gap={12}>
				{#each bar.devices as d (d.id)}
					<KeyRows dense rows={deviceRows(d)} />
				{/each}
				{#if accelerated(bar)}
					{@const procs = processesOf(bar)}
					<Stack gap={0}>
						<span class="label">Processes</span>
						{#each procs as p (`${p.deviceId}:${p.pid}`)}
							<ListRow primary={processName(p)} primaryKind={p.instanceName ? 'name' : 'text'} href={p.instanceId ? `/serve/${encodeURIComponent(p.instanceId)}` : undefined} facts={processFacts(p)} />
						{:else}
							<Empty text="No processes" row />
						{/each}
					</Stack>
				{/if}
			</Stack>
		{/snippet}
	</ListRow>
{/snippet}

{#snippet devicesCard()}
	<Card title="Devices" flush>
		{#if !profile}
			<Skeleton rows={2} kind="bars" />
		{:else if bars.length === 0}
			<Empty text="No devices probed" />
		{:else}
			<List head={{ primary: 'Device', instrument: 'Memory' }}>
				{#each bars as bar (bar.id)}{@render deviceRow(bar)}{/each}
			</List>
			<div class="legend"><MemoryLegend {kinds} /></div>
		{/if}
	</Card>
{/snippet}

{#snippet storageCard()}
	<Card title="Storage" flush>
		{#if !profile}
			<Skeleton rows={2} dot={false} primary="40ch" secondary="8ch" facts={1} action={false} menu={false} />
		{:else if profile.storage.length === 0}
			<Empty text="No storage probed" />
		{:else}
			<List head={{ primary: 'Mount', secondary: 'Filesystem', instrument: 'Used' }}>
				{#each profile.storage as s (s.path)}
					{@const held = storageHolds(s)}
					{#snippet holds()}
						<span class="holds">
							{#each held as h (h.label)}
								<span class="hold"><Swatch kind={h.kind} />{h.label}<span class="held">{bytes(h.bytes)}</span></span>
							{/each}
						</span>
					{/snippet}
					<ListRow primary={s.path} primaryKind="path" primaryWidth="24ch" secondary={s.filesystem} secondaryWidth="10ch" below={held.length ? holds : undefined}>
						{#snippet instrument()}
							<div class="gauge">
								<span class="track"><Bar segments={storageSegments(s)} total={Number(s.totalBytes)} format={(n) => bytes(n)} /></span>
								<Tip text="{bytes(s.freeBytes)} free" tag="span"><span class="reading">{usedOverTotal(storageUsed(s), s.totalBytes)}</span></Tip>
							</div>
						{/snippet}
					</ListRow>
				{/each}
			</List>
		{/if}
	</Card>
{/snippet}

<!-- A probe reads by what it looks for and what came of it, its own name kept for whoever searches the logs by it -->
{#snippet probeRow(p: ProbeResult)}
	<ListRow primary={p.description || p.probeId} primaryKind="text" primaryTip={`probe ${p.probeId}`} primaryWidth="32ch" secondary={p.detail} secondaryKind="message" secondaryWidth="32ch" secondaryColor={p.status === ProbeStatus.FAILED ? 'error' : 'muted'} facts={[{ value: probeWord(p) }]}>
		{#snippet leading()}<Mark state={probeState(p)} label={probeWord(p)} />{/snippet}
	</ListRow>
{/snippet}

{#snippet numaCard()}
	{#if profile?.numa && profile.numa.nodes.length > 0}
		<Card title="NUMA topology" flush>
			<List head={{ primary: 'Node', secondary: 'Physical CPUs', facts: ['Cache domains', 'CPUs', 'Available / Free'] }}>
				{#each profile.numa.nodes as n (n.id)}
					{@const domainSummary = n.cacheDomainSummary || cacheDomainSummary(n.cacheDomains)}
					{@const memLabel = n.memoryTotalBytes
						? n.memoryAvailableBytes > 0n
							? `${bytes(n.memoryAvailableBytes)} avail · ${bytes(n.memoryFreeBytes)} free / ${bytes(n.memoryTotalBytes)}`
							: `${bytes(n.memoryFreeBytes)} free / ${bytes(n.memoryTotalBytes)}`
						: '-'}
					{#snippet domainDetails()}
						<Stack gap={8}>
							{#if n.distances.length > 1}
								<span class="caption mono muted">NUMA distances: {n.distances.join(', ')}</span>
							{/if}
							{#if n.memoryFileCacheBytes > 0n}
								<span class="caption muted">File cache: {bytes(n.memoryFileCacheBytes)}</span>
							{/if}
							{#if n.cacheDomains.length > 0}
								<div class="domains">
									{#each n.cacheDomains as cd (cd.id)}
										<span class="domain-chip">
											<span class="domain-id">CCD {cd.id}</span>
											{#if cd.sizeBytes > 0n}<span class="muted">{formatL3(cd.sizeBytes)} L3</span>{/if}
											<span class="muted">{cd.physicalCpuCount || cd.physicalCpus.length || cd.cpuCount || cd.cpus.length}c / {cd.cpuCount || cd.cpus.length}t</span>
											<span class="mono muted">{cd.cpusRange || formatRanges(cd.cpus)}</span>
										</span>
									{/each}
								</div>
							{/if}
						</Stack>
					{/snippet}
					<ListRow
						primary="node {n.id}"
						primaryWidth="10ch"
						secondary={n.physicalCpusRange || formatRanges(n.physicalCpus)}
						secondaryKind="address"
						secondaryWidth="16ch"
						facts={[
							{ value: domainSummary || '-' },
							{ value: n.cpusRange || formatRanges(n.cpus), mono: true },
							{ value: memLabel }
						]}
						expand={n.cacheDomains.length > 0 || n.distances.length > 1 || n.memoryFileCacheBytes > 0n ? domainDetails : undefined}
					/>
				{/each}
			</List>
			<div class="legend">
				<KeyRows
					dense
					rows={[
						{ label: 'sched_setaffinity', value: profile.numa.cpuAffinityPermitted ? 'permitted' : `blocked (${profile.numa.cpuAffinityError})` },
						{ label: 'set_mempolicy', value: profile.numa.memoryPolicyPermitted ? 'permitted' : `blocked (${profile.numa.memoryPolicyError})` }
					]}
				/>
			</div>
		</Card>
	{/if}
{/snippet}

{#snippet memoryCard()}
	{#if profile?.memory}
		{@const m = profile.memory}
		{#if m.populatedDimms > 0 || m.totalSlots > 0 || m.memoryType || m.configuredSpeedMts > 0 || m.theoreticalBandwidthGbps > 0 || m.unavailableReason}
			<Card title="Memory subsystem">
				<Stack gap={12}>
					<KeyRows
						dense
						rows={[
							...(m.populatedDimms > 0 || m.totalSlots > 0
								? [{ label: 'DIMMs', value: m.totalSlots > 0 ? `${m.populatedDimms} / ${m.totalSlots} populated` : `${m.populatedDimms} populated` }]
								: []),
							...(m.memoryType || m.configuredSpeedMts > 0
								? [{ label: 'speed', value: [m.memoryType, m.configuredSpeedMts > 0 ? `${m.configuredSpeedMts} MT/s` : ''].filter(Boolean).join(' @ '), mono: true }]
								: []),
							...(m.channelsPerSocket > 0
								? [{ label: 'channels', value: `${m.channelsPerSocket} per socket${m.sockets > 0 ? ` × ${m.sockets} socket${m.sockets > 1 ? 's' : ''}` : ''}` }]
								: []),
							...(m.theoreticalBandwidthGbps > 0
								? [
										{
											label: 'theoretical BW',
											value:
												m.sockets > 1 && m.perSocketBandwidthGbps > 0
													? `${m.theoreticalBandwidthGbps.toFixed(1)} GB/s (${m.perSocketBandwidthGbps.toFixed(1)} GB/s/socket)`
													: `${m.theoreticalBandwidthGbps.toFixed(1)} GB/s`,
											mono: true
										}
									]
								: []),
							...(m.populatedDimms > 0 ? [{ label: 'ECC', value: m.eccEnabled ? 'enabled' : 'none' }] : []),
							...(m.source ? [{ label: 'source', value: m.source, mono: true }] : []),
							...(m.unavailableReason ? [{ label: 'status', value: m.unavailableReason }] : [])
						]}
					/>
					{#if m.dimms.length > 0}
						<Collapse label="DIMMs ({m.dimms.length})" quiet indent={false}>
							<div class="domains">
								{#each m.dimms as d, idx (`${d.locator}:${idx}`)}
									<span class="domain-chip">
										<span class="domain-id mono">{d.locator || `DIMM ${idx}`}</span>
										{#if d.sizeBytes > 0n}<span>{bytes(d.sizeBytes)}</span>{/if}
										{#if d.memoryType}<span class="muted">{d.memoryType}</span>{/if}
										{#if d.configuredSpeedMts > 0}<span class="mono muted">{d.configuredSpeedMts} MT/s</span>{/if}
										{#if d.manufacturer}<span class="muted">{d.manufacturer}</span>{/if}
									</span>
								{/each}
							</div>
						</Collapse>
					{/if}
				</Stack>
			</Card>
		{/if}
	{/if}
{/snippet}

{#snippet topologyCard()}
	{#if profile?.gpuTopology && profile.gpuTopology.length > 0}
		<Card title="GPU topology" flush>
			<List head={{ primary: 'GPU', secondary: 'PCI bus', facts: ['NUMA', 'Local CPUs', 'Root complex'] }}>
				{#each profile.gpuTopology as g (g.deviceId)}
					{@const peers = Object.entries(g.peerLinks).sort(([a], [b]) => a.localeCompare(b))}
					{#snippet peerDetails()}
						<KeyRows
							dense
							rows={[
								...(g.pciePath ? [{ label: 'PCIe path', value: g.pciePath, mono: true }] : []),
								...peers.map(([peer, rel]) => ({ label: `peer ${peer}`, value: rel, mono: true }))
							]}
						/>
					{/snippet}
					<ListRow
						primary={g.deviceId}
						primaryWidth="10ch"
						secondary={g.pciBusId || '-'}
						secondaryKind="address"
						secondaryWidth="15ch"
						facts={[
							{ value: g.numaNode >= 0 ? `node ${g.numaNode}` : '-' },
							{ value: g.localCpusRange || '-', mono: true },
							{ value: g.pcieRootComplex || '-', mono: true }
						]}
						expand={g.pciePath || peers.length > 0 ? peerDetails : undefined}
					/>
				{/each}
			</List>
		</Card>
	{/if}
{/snippet}

{#snippet systemCard()}
	<Card title="Probes" flush>
		{#snippet tools()}
			<NeoButton text loading={refreshing} onclick={refresh}>{#snippet icon()}<ArrowsClockwiseIcon size={16} />{/snippet}Probe again</NeoButton>
		{/snippet}
		{#if !profile}
			<Skeleton rows={3} dot={false} leading="20px" primary="16ch" secondary="40ch" facts={0} action={false} menu={false} />
		{:else if probes.length === 0}
			<Empty text="Nothing probed" />
		{:else}
			<List head={{ primary: 'Probe', secondary: 'Found', facts: ['Result'] }}>
				{#each probes as p (p.probeId)}{@render probeRow(p)}{/each}
			</List>
		{/if}
		{#if profile?.telemetry}
			{@const t = profile.telemetry}
			<div class="probe-fold">
				<Collapse label="Telemetry capabilities" quiet indent={false}>
					<KeyRows
						dense
						rows={[
							{
								label: 'CPU perf',
								value: t.perfAvailable
									? `available (${t.perfBackend || 'native'}, ${t.perfKernelCounters ? 'kernel + user' : 'user'})`
									: `unavailable (${t.perfUnavailableReason || 'blocked'})`
							},
							...(t.perfBinary ? [{ label: 'perf binary', value: t.perfBinary, mono: true }] : []),
							...(t.perfEventParanoid ? [{ label: 'perf_event_paranoid', value: t.perfEventParanoid, mono: true }] : []),
							...(!t.perfAvailable && t.perfHint ? [{ label: 'perf hint', value: t.perfHint }] : []),
							{ label: 'NVML', value: t.nvmlAvailable ? 'available' : 'unavailable' },
							{ label: 'PCIe throughput', value: t.pcieThroughputAvailable ? 'available (NVML)' : t.pcieUnavailableReason || 'unavailable' }
						]}
					/>
				</Collapse>
			</div>
		{/if}
	</Card>
{/snippet}

{#snippet servingRow(inst: Instance)}
	{@const own = tracesOf(inst)}
	<ListRow lamp={instanceLamp(inst.state)} shape={instanceShape(inst.state)} primary={inst.name} primaryTip={modelPhrase(inst)} href="/serve/{encodeURIComponent(inst.id)}" facts={[{ value: perMinute(own.length / trafficMinutes), tip: `Requests over ${trafficMinutes} minutes` }]}>
		{#snippet action()}
			{#if own.length}<Sparkline points={buckets(own, started, windowFrom, clockTick.now, sparkBuckets, (l) => l.length)} width={96} height={20} />{/if}
		{/snippet}
	</ListRow>
{/snippet}

{#snippet servingCard()}
	<Card title="Serving" flush>
		{#if !live.ready}
			<Skeleton rows={2} primary="24ch" secondary={false} facts={1} menu={false} />
		{:else if serving.length === 0}
			<Empty text="Nothing serving" action={launchEntry(live).label} href={launchEntry(live).href} row />
		{:else}
			<List>
				{#each serving as inst (inst.id)}{@render servingRow(inst)}{/each}
			</List>
		{/if}
	</Card>
{/snippet}

{#snippet trafficCard()}
	<Card title="Traffic">
		{#if !tracesSettled}
			<Skeleton rows={1} kind="strip" />
		{:else if tracesError}
			<Empty text="Traffic failed to load" hint={tracesError} action="Retry" onclick={loadTraces} />
		{:else}
			<Facts items={trafficFacts.map((f) => ({ ...f, href: '/traffic?window=15m' }))} />
		{/if}
	</Card>
{/snippet}

{#snippet daemonCard()}
	<Card title="Daemon">
		{#if !gateway && !gatewayError}
			<Skeleton rows={3} kind="facts" />
		{:else}
			<KeyRows
				rows={[
					{ label: 'host', value: profile?.hostname ?? '' },
					{ label: 'platform', value: profile ? `${profile.os} ${profile.arch}` : '' },
					{ label: 'probed', value: profile?.probedAt ? when(profile.probedAt) : '' },
					{ label: 'version', value: gateway ? `${gateway.implementation} ${gateway.version}`.trim() : '', mono: true },
					{ label: 'listener', value: gateway?.listeners.map((l) => l.addr).join(', ') ?? '', mono: true, copy: true },
					{ label: 'transport', value: gateway ? (gateway.tls ? 'TLS, encrypted' : 'HTTP, not encrypted') : '' },
					{ label: 'sign in', value: gateway ? (gateway.auth ? 'required' : 'off') : '' },
					{ label: 'metrics', value: gateway?.metricsAddr ?? '', mono: true },
					{ label: 'home', value: profile?.home ?? '', mono: true, copy: true },
					...facts.map(([k, v]) => ({ label: factLabel(k), value: v, mono: true }))
				]}
			/>
			{#if gatewayError}<p class="error-text secondary">{gatewayError}</p>{/if}
		{/if}
	</Card>
{/snippet}

<PageHeader tabs={hostTabs} active={tab} />

{#if tab === 'logs'}
	<Card>
		<LogView source={hostLogs} name={profile?.hostname || 'daemon'} levels height="calc(100dvh - var(--nebu-top, 61px) - 190px)" />
	</Card>
{:else}
	{@render trafficCard()}
	<Columns ratio="3/2">
		{#snippet left()}
			{@render servingCard()}
			{@render devicesCard()}
			{@render topologyCard()}
			{@render numaCard()}
			{@render memoryCard()}
			{@render storageCard()}
		{/snippet}
		{#snippet right()}
			{@render systemCard()}
			{@render daemonCard()}
		{/snippet}
	</Columns>
{/if}

<style>
	.devlabel {
		display: inline-block;
		min-width: 5ch;
		font-size: var(--nebu-text-secondary);
		font-weight: 500;
	}
	.gauge {
		display: flex;
		flex: 1 1 auto;
		gap: var(--nebu-space-3);
		align-items: center;
		min-width: 0;
	}
	.track {
		display: flex;
		flex: 1 1 auto;
		min-width: 4rem;
	}
	.reading {
		flex: 0 0 auto;
		min-width: 13ch;
		font-size: var(--nebu-text-secondary);
		font-variant-numeric: tabular-nums;
		text-align: right;
		white-space: nowrap;
	}
	/* What nebu keeps on a mount reads as the key to its bar, on a line under the row */
	.holds {
		display: flex;
		flex-wrap: wrap;
		gap: var(--nebu-space-1) var(--nebu-space-4);
		font-size: var(--nebu-text-secondary);
		color: var(--nebu-text-muted);
	}
	.hold {
		display: inline-flex;
		gap: 6px;
		align-items: center;
		white-space: nowrap;
	}
	.held {
		font-variant-numeric: tabular-nums;
		color: var(--neo-text-color);
	}
	.legend {
		padding: var(--nebu-space-3) var(--nebu-card-pad) var(--nebu-space-2);
	}
	.probe-fold {
		padding: var(--nebu-space-2) var(--nebu-card-pad) var(--nebu-space-1);
		border-top: 1px solid var(--nebu-border);
	}
	.domains {
		display: flex;
		flex-wrap: wrap;
		gap: 6px;
	}
	.domain-chip {
		display: inline-flex;
		gap: 6px;
		align-items: center;
		padding: 2px 8px;
		font-size: var(--nebu-text-caption);
		background: var(--nebu-surface-sunken);
		border-radius: 4px;
		box-shadow: var(--neo-box-shadow-inset-1);
	}
	.domain-id {
		font-weight: 500;
	}
</style>
