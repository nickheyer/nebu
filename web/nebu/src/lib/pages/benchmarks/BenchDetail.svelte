<script lang="ts">
	import { untrack } from 'svelte';
	import { NeoButton } from '#lib/neo/buttons/index.js';
	import { NeoPill } from '#lib/neo/pill/index.js';
	import { isCancel, reason, rpc } from '#lib/api/transport.js';
	import { bytes, duration, enumLabel, ms, num, pct, shortId, when } from '#lib/format.js';
	import { live } from '#lib/live/events.svelte.js';
	import { BenchmarkState, BenchmarkStateSchema, type BenchmarkRun } from '#lib/proto/nebu/v1/benchmark_pb.js';
	import { toast } from '#lib/shell/notify.svelte.js';
	import Collapse from '#lib/ui/Collapse.svelte';
	import Confirm from '#lib/ui/Confirm.svelte';
	import Empty from '#lib/ui/Empty.svelte';
	import Facts, { type FactItem } from '#lib/ui/Facts.svelte';
	import JsonTree from '#lib/ui/JsonTree.svelte';
	import KeyRows, { type KeyRow } from '#lib/ui/KeyRows.svelte';
	import List from '#lib/ui/List.svelte';
	import ListRow from '#lib/ui/ListRow.svelte';
	import Screen from '#lib/ui/Screen.svelte';
	import Skeleton from '#lib/ui/Skeleton.svelte';
	import PanelHeader from '#lib/ui/layout/PanelHeader.svelte';
	import Section from '#lib/ui/layout/Section.svelte';
	import Stack from '#lib/ui/layout/Stack.svelte';
	import { clockTick } from '#lib/ui/clock.svelte.js';
	import { benchmarkLamp, benchmarkShape } from '#lib/ui/status.js';
	import { installLabel, modelPhrase } from '#lib/pages/serve/serve.js';
	import {
		formatCounterValue,
		formatMsPerTok,
		formatRanges,
		formatTps,
		groupProfileCounters,
		kindLabel,
		peakVramBytes,
		summarizeAffinity
	} from '#lib/pages/benchmarks/benchmarks.js';
	import ScalesIcon from 'phosphor-svelte/lib/ScalesIcon';

	let {
		id,
		onclose,
		ondeleted,
		oncompare
	}: {
		id: string;
		onclose: () => void;
		ondeleted?: (id: string) => void;
		oncompare?: (id: string) => void;
	} = $props();

	let run = $state<BenchmarkRun | undefined>(undefined);
	let loading = $state(true);
	let error = $state('');

	$effect(() => {
		const target = id;
		void live.benchmarksVersion;
		const abort = new AbortController();
		if (untrack(() => !run || run.id !== target)) loading = true;
		error = '';
		rpc.benchmarks
			.getBenchmark({ id: target }, { signal: abort.signal })
			.then((res) => {
				if (abort.signal.aborted) return;
				run = res.benchmark;
			})
			.catch((err) => {
				if (isCancel(err) || abort.signal.aborted) return;
				error = reason(err);
			})
			.finally(() => {
				if (!abort.signal.aborted) loading = false;
			});
		return () => abort.abort();
	});

	async function remove() {
		if (!run) return;
		try {
			await rpc.benchmarks.deleteBenchmark({ id: run.id });
			toast.success(`Deleted ${run.name || shortId(run.id)}`);
			ondeleted?.(run.id);
		} catch (err) {
			toast.error('Delete failed', reason(err));
		}
	}

	const peakVram = $derived(peakVramBytes(run));

	const kpis = $derived.by((): FactItem[] => {
		if (!run) return [];
		const s = run.summary;
		const out: FactItem[] = [];
		if (s && s.decodeTokensPerSecond > 0) {
			out.push({ id: 'decode', label: 'Decode', value: formatTps(s.decodeTokensPerSecond) });
		}
		const mpt = formatMsPerTok(s?.msPerToken, s?.decodeTokensPerSecond);
		if (mpt) {
			out.push({ id: 'mpt', label: 'Latency', value: mpt });
		}
		if (s && s.promptTokensPerSecond > 0) {
			out.push({ id: 'prompt', label: 'Prompt', value: formatTps(s.promptTokensPerSecond) });
		}
		if (s && s.ttftMs > 0) {
			out.push({ id: 'ttft', label: 'TTFT', value: ms(s.ttftMs) });
		}
		if (s && s.draftAcceptanceRate > 0) {
			out.push({
				id: 'acceptance',
				label: 'Acceptance',
				value: pct(s.draftAcceptanceRate * 100, 1),
				note: s.tokensPerVerifyCycle > 0 ? `${s.tokensPerVerifyCycle.toFixed(2)} tok/cycle` : undefined
			});
		}
		if (peakVram > 0n) {
			out.push({ id: 'vram', label: 'Peak VRAM', value: bytes(peakVram) });
		}
		if (s && s.trialsTotal > 0) {
			out.push({
				id: 'trials',
				label: 'Trials',
				value: `${s.trialsSucceeded} / ${s.trialsTotal}`,
				lamp: s.trialsSucceeded < s.trialsTotal ? 'warning' : undefined
			});
		}
		return out;
	});

	const hasTtft = $derived((run?.trials ?? []).some((t) => t.ttftMs > 0));
	const hasAcceptance = $derived((run?.trials ?? []).some((t) => t.draftOffered > 0 || t.draftAcceptanceRate > 0));
	const hasTraceIds = $derived((run?.trials ?? []).some((t) => t.traceId !== ''));

	const provenanceRows = $derived.by((): KeyRow[] => {
		if (!run) return [];
		const slot = run.slotId ? live.slots.get(run.slotId) : undefined;
		const inst = run.instanceId ? live.instances.get(run.instanceId) : undefined;
		const install = run.installId ? live.installs.get(run.installId) : undefined;
		return [
			{ label: 'ID', value: run.id, mono: true, copy: true },
			{ label: 'kind', value: kindLabel(run.kind) },
			{ label: 'state', value: enumLabel(BenchmarkStateSchema, run.state) },
			{ label: 'target', value: run.online?.target ?? '' },
			{ label: 'slot', value: slot?.name ?? run.slotId, href: run.slotId ? `/serve?slot=${encodeURIComponent(run.slotId)}` : undefined },
			{ label: 'instance', value: inst?.name ?? run.instanceId, href: run.instanceId ? `/serve/${encodeURIComponent(run.instanceId)}` : undefined },
			{ label: 'model', value: modelPhrase(run) },
			{ label: 'runtime', value: run.runtimeId },
			{ label: 'install', value: install ? installLabel(install) : run.installId, mono: true },
			{ label: 'build commit', value: run.buildCommit, mono: true, copy: run.buildCommit !== '' },
			{ label: 'task', value: run.taskId ? shortId(run.taskId) : '', href: run.taskId ? `/tasks/${encodeURIComponent(run.taskId)}` : undefined, mono: true },
			{ label: 'started', value: run.startedAt ? when(run.startedAt) : '' },
			{ label: 'finished', value: run.finishedAt ? when(run.finishedAt) : '' },
			{ label: 'duration', value: run.startedAt ? duration(run.startedAt, run.finishedAt, clockTick.now) : '' },
			{ label: 'tags', value: run.tags.join(', ') }
		];
	});

	const paramRows = $derived.by((): KeyRow[] =>
		Object.entries(run?.params ?? {})
			.sort(([a], [b]) => a.localeCompare(b))
			.map(([k, v]) => ({ label: k, value: v, mono: true }))
	);

	const affinityRows = $derived.by((): KeyRow[] => {
		if (!run) return [];
		const aff = run.affinity;
		const rep = run.affinityReport;
		if (!aff && !rep) return [];
		const out: KeyRow[] = [];
		if (aff) out.push({ label: 'requested', value: summarizeAffinity(aff), mono: true });
		if (rep) {
			out.push(
				{ label: 'locality', value: rep.achieved ? 'achieved' : 'degraded', color: rep.achieved ? 'success' : 'warning' },
				{ label: 'target nodes', value: formatRanges(rep.targetNodes), mono: true },
				{ label: 'target cache domains', value: formatRanges(rep.targetCacheDomains), mono: true },
				{ label: 'target CPUs', value: formatRanges(rep.targetCpus), mono: true },
				{ label: 'observed CPUs', value: rep.observedCpus, mono: true },
				{ label: 'memory policy', value: rep.observedMemoryPolicy || (rep.memoryPolicyApplied ? 'applied' : 'not applied'), mono: true }
			);
			if (rep.memoryNodes.length) {
				out.push({ label: 'local memory', value: `${(rep.localMemoryRatio * 100).toFixed(1)}% (anon ${(rep.localAnonRatio * 100).toFixed(1)}%)` });
			}
			if (rep.peakRssBytes > 0n) {
				const parts = [`${bytes(rep.peakRssBytes)}`, `${(rep.peakRssLocalRatio * 100).toFixed(1)}% local`];
				if (rep.minLocalRatioAfterWarmup > 0) parts.push(`min post-warmup ${(rep.minLocalRatioAfterWarmup * 100).toFixed(1)}%`);
				if (rep.residencySamples > 0) parts.push(`${rep.residencySamples} samples`);
				out.push({ label: 'peak RSS', value: parts.join(' · ') });
			}
			if (rep.detail) out.push({ label: 'detail', value: rep.detail });
		}
		return out;
	});

	const gpuFacts = $derived.by((): FactItem[] => {
		const hw = run?.hardware;
		if (!hw?.gpuSampled) return [];
		const hasActiveWindow = hw.gpuSamplesActive > 0 && hw.gpuSamplesActive < hw.gpuSamplesTotal;
		const utilNoteParts: string[] = [];
		if (hasActiveWindow) utilNoteParts.push(`overall ${pct(hw.gpuUtilAvgPct, 1)}`);
		if (hw.gpuUtilPeakPct > 0) utilNoteParts.push(`peak ${pct(hw.gpuUtilPeakPct, 0)}`);
		if (hasActiveWindow) utilNoteParts.push(`${hw.gpuSamplesActive}/${hw.gpuSamplesTotal} active`);
		const out: FactItem[] = [
			{
				id: 'gpu-util',
				label: hasActiveWindow ? 'GPU util (active)' : 'GPU util',
				value: pct(hasActiveWindow ? hw.gpuUtilActiveAvgPct : hw.gpuUtilAvgPct, 1),
				note: utilNoteParts.length ? utilNoteParts.join(' · ') : undefined
			},
			{
				id: 'mem-util',
				label: hasActiveWindow ? 'Mem util (active)' : 'Mem util',
				value: pct(hasActiveWindow ? hw.gpuMemUtilActiveAvgPct : hw.gpuMemUtilAvgPct, 1),
				note: hasActiveWindow ? `overall ${pct(hw.gpuMemUtilAvgPct, 1)}` : undefined
			}
		];
		if (hw.gpuVramPeakBytes > 0n) out.push({ id: 'vram-peak', label: 'Peak VRAM', value: bytes(hw.gpuVramPeakBytes) });
		if (hw.pcieTxMbpsAvg > 0 || hw.pcieRxMbpsAvg > 0 || hw.pcieTxMbpsPeak > 0 || hw.pcieRxMbpsPeak > 0) {
			const tx = hasActiveWindow && hw.pcieTxMbpsActiveAvg > 0 ? hw.pcieTxMbpsActiveAvg : hw.pcieTxMbpsAvg;
			const rx = hasActiveWindow && hw.pcieRxMbpsActiveAvg > 0 ? hw.pcieRxMbpsActiveAvg : hw.pcieRxMbpsAvg;
			const pcieNote =
				hw.pcieTxMbpsPeak > 0 || hw.pcieRxMbpsPeak > 0
					? `peak ${hw.pcieTxMbpsPeak.toFixed(0)} / ${hw.pcieRxMbpsPeak.toFixed(0)} MB/s`
					: undefined;
			out.push({
				id: 'pcie',
				label: hasActiveWindow ? 'PCIe TX / RX (active)' : 'PCIe TX / RX',
				value: `${tx.toFixed(1)} / ${rx.toFixed(1)} MB/s`,
				note: pcieNote
			});
		}
		if (hw.gpuPowerAvgWatts > 0) {
			const pwr = hasActiveWindow && hw.gpuPowerActiveAvgWatts > 0 ? hw.gpuPowerActiveAvgWatts : hw.gpuPowerAvgWatts;
			out.push({
				id: 'power',
				label: hasActiveWindow ? 'Power (active)' : 'Power avg',
				value: `${pwr.toFixed(1)} W`,
				note: hasActiveWindow && hw.gpuPowerActiveAvgWatts > 0 ? `overall ${hw.gpuPowerAvgWatts.toFixed(1)} W` : undefined
			});
		}
		return out;
	});

	const perfRows = $derived.by((): KeyRow[] => {
		const hw = run?.hardware;
		if (!hw?.perfSampled) return [];
		const pc = hw.perfCounters;
		const rows: KeyRow[] = [];
		const cycles = pc['cycles'];
		const instructions = pc['instructions'];
		const ipc = pc['ipc'] ?? (cycles && instructions && cycles > 0 ? instructions / cycles : undefined);
		const cacheMisses = pc['cache-misses'];
		const llcMisses = pc['LLC-load-misses'] ?? pc['llc-load-misses'];
		const llcLoads = pc['LLC-loads'] ?? pc['llc-loads'];
		if (cycles !== undefined) rows.push({ label: 'CPU cycles', value: num(Math.round(cycles)), mono: true });
		if (instructions !== undefined) rows.push({ label: 'instructions', value: num(Math.round(instructions)), mono: true });
		if (ipc !== undefined) rows.push({ label: 'IPC', value: ipc.toFixed(3), mono: true });
		if (cacheMisses !== undefined) rows.push({ label: 'cache misses', value: num(Math.round(cacheMisses)), mono: true });
		if (llcMisses !== undefined) {
			const rate = llcLoads && llcLoads > 0 ? ` (${pct((llcMisses / llcLoads) * 100, 2)})` : '';
			rows.push({ label: 'LLC load misses', value: `${num(Math.round(llcMisses))}${rate}`, mono: true });
		}
		const handled = new Set(['cycles', 'instructions', 'ipc', 'cache-misses', 'LLC-load-misses', 'llc-load-misses']);
		for (const [k, v] of Object.entries(pc).sort(([a], [b]) => a.localeCompare(b))) {
			if (handled.has(k)) continue;
			rows.push({ label: k, value: Number.isInteger(v) ? num(v) : v.toFixed(3), mono: true });
		}
		return rows;
	});

	const counterGroups = $derived(groupProfileCounters(run?.profileCounters ?? []));

	const parsedRawJson = $derived.by((): { ok: true; value: unknown } | { ok: false; text: string } | undefined => {
		const raw = run?.rawProfileJson?.trim();
		if (!raw) return undefined;
		try {
			return { ok: true, value: JSON.parse(raw) };
		} catch {
			return { ok: false, text: raw };
		}
	});
</script>

{#if loading && !run}
	<PanelHeader title="Benchmark" {onclose} />
	<Skeleton rows={6} kind="facts" />
{:else if error && !run}
	<PanelHeader title="Benchmark" {onclose} />
	<Empty text="Benchmark failed to load" hint={error} action="Close" onclick={onclose} />
{:else if run}
	<PanelHeader
		title={run.name || shortId(run.id)}
		lamp={benchmarkLamp(run.state)}
		shape={benchmarkShape(run.state)}
		state={enumLabel(BenchmarkStateSchema, run.state)}
		subtitle={[kindLabel(run.kind), when(run.createdAt)].filter(Boolean).join(' · ')}
		{onclose}
	>
		{#snippet tools()}
			{#if oncompare}
				<NeoButton text onclick={() => oncompare(run!.id)}>
					{#snippet icon()}<ScalesIcon size={16} />{/snippet}
					Compare
				</NeoButton>
			{/if}
			<Confirm label="Delete" question="Delete {run?.name || shortId(run?.id)}?" danger placement="bottom-end" onconfirm={remove} />
		{/snippet}
	</PanelHeader>

	<div class="body">
		<Stack gap={24}>
			{#if run.error}
				<p class="error-text failure">{run.error}</p>
			{/if}

			{#if kpis.length}
				<Facts items={kpis} size="section" />
			{:else if run.state === BenchmarkState.RUNNING}
				<p class="secondary">Benchmark is running… results will appear automatically as it completes.</p>
			{/if}

			{#if run.trials.length}
				<Section title="Trials" level={3}>
					<div class="table-wrap">
						<table class="bench-table">
							<thead>
								<tr>
									<th>Case / parameters</th>
									<th class="numcol">Prompt</th>
									<th class="numcol">Decode</th>
									<th class="numcol">ms/tok</th>
									{#if hasTtft}<th class="numcol">TTFT</th>{/if}
									{#if hasAcceptance}<th class="numcol">Accept</th>{/if}
									{#if hasTraceIds}<th>Trace</th>{/if}
								</tr>
							</thead>
							<tbody>
								{#each run.trials as tr, idx (`${tr.name}:${idx}`)}
									{@const pointEntries = Object.entries(tr.pointParams).sort(([a], [b]) => a.localeCompare(b))}
									<tr>
										<td class="case-cell">
											<span class="case-title">{tr.name || `trial ${idx + 1}`}</span>
											{#if pointEntries.length}
												<span class="point-params">
													{#each pointEntries as [k, v] (k)}
														<span class="chip mono">{k}={v}</span>
													{/each}
												</span>
											{/if}
											{#if tr.promptTokens > 0 || tr.completionTokens > 0}
												<span class="caption">{num(tr.promptTokens)} in · {num(tr.completionTokens)} out{#if tr.cachedTokens > 0} · {num(tr.cachedTokens)} cached{/if}{#if tr.depthTokens > 0} · d={num(tr.depthTokens)}{/if}</span>
											{/if}
											{#if tr.error}<span class="error-text caption">{tr.error}</span>{/if}
										</td>
										<td class="numcol">{formatTps(tr.promptTokensPerSecond) || '—'}</td>
										<td class="numcol">
											{formatTps(tr.decodeTokensPerSecond) || '—'}
											{#if tr.decodeTpsStddev > 0}
												<span class="caption stddev">±{tr.decodeTpsStddev.toFixed(1)}</span>
											{/if}
										</td>
										<td class="numcol">{formatMsPerTok(tr.msPerToken, tr.decodeTokensPerSecond) || '—'}</td>
										{#if hasTtft}
											<td class="numcol">{tr.ttftMs > 0 ? ms(tr.ttftMs) : '—'}</td>
										{/if}
										{#if hasAcceptance}
											<td class="numcol" title={tr.draftOffered > 0 ? `${tr.draftAccepted} / ${tr.draftOffered} accepted` : undefined}>
												{tr.draftAcceptanceRate > 0 ? pct(tr.draftAcceptanceRate * 100, 1) : tr.draftOffered > 0 ? pct((tr.draftAccepted / tr.draftOffered) * 100, 1) : '—'}
											</td>
										{/if}
										{#if hasTraceIds}
											<td class="mono">
												{#if tr.traceId}
													<a href="/traffic/{encodeURIComponent(tr.traceId)}">{shortId(tr.traceId)}</a>
												{:else}
													—
												{/if}
											</td>
										{/if}
									</tr>
								{/each}
							</tbody>
						</table>
					</div>
				</Section>
			{/if}

			{#if run.hardware && (run.hardware.gpuSampled || run.hardware.perfSampled || run.hardware.perfUnavailableReason || run.hardware.warnings.length)}
				<Section title="Hardware telemetry" level={3}>
					<Stack gap={12}>
						{#if gpuFacts.length}
							<Facts items={gpuFacts} size="section" />
						{/if}
						{#if perfRows.length}
							<KeyRows dense rows={perfRows} />
						{/if}
						{#if run.hardware.perfUnavailableReason}
							<p class="secondary warning-text">CPU perf unavailable: {run.hardware.perfUnavailableReason}</p>
						{/if}
						{#if run.hardware.warnings.length}
							<List>
								{#each run.hardware.warnings as w (w)}
									<ListRow lamp="warning" primary={w} primaryKind="message" />
								{/each}
							</List>
						{/if}
					</Stack>
				</Section>
			{/if}

			{#if counterGroups.length || parsedRawJson}
				<Section title="Profiler counters" level={3}>
					<Stack gap={12}>
						{#each counterGroups as grp (grp.category)}
							<div class="counter-group">
								<div class="group-head">
									<span class="label">{grp.label}</span>
									<NeoPill size="small" tinted label={String(grp.items.length)} />
								</div>
								<div class="table-wrap">
									<table class="bench-table compact">
										<thead>
											<tr>
												<th>Counter</th>
												<th>Labels</th>
												<th class="numcol">Value</th>
											</tr>
										</thead>
										<tbody>
											{#each grp.items as c, i (`${c.name}:${i}`)}
												{@const labels = Object.entries(c.labels).map(([k, v]) => `${k}=${v}`).join(', ')}
												<tr>
													<td class="mono">{c.name}</td>
													<td class="mono muted">{labels || '—'}</td>
													<td class="numcol mono">{formatCounterValue(c)}{c.unit ? ` ${c.unit}` : ''}</td>
												</tr>
											{/each}
										</tbody>
									</table>
								</div>
							</div>
						{/each}
						{#if parsedRawJson}
							<Collapse label="Raw profile JSON" indent={false}>
								<Screen>
									{#if parsedRawJson.ok}
										<JsonTree value={parsedRawJson.value} depth={2} />
									{:else}
										<pre class="raw">{parsedRawJson.text}</pre>
									{/if}
								</Screen>
							</Collapse>
						{/if}
					</Stack>
				</Section>
			{/if}

			<Section title="Provenance" level={3}>
				<Stack gap={12}>
					<KeyRows dense rows={provenanceRows} />
					{#if paramRows.length}
						<Collapse label="Effective parameters ({paramRows.length})" indent={false}>
							<KeyRows dense rows={paramRows} />
						</Collapse>
					{/if}
					{#if affinityRows.length}
						<Section title="Process affinity" level={3}>
							<Stack gap={8}>
								<KeyRows dense rows={affinityRows} />
								{#if run.affinityReport?.warnings.length}
									<List>
										{#each run.affinityReport.warnings as w (w)}
											<ListRow lamp="warning" primary={w} primaryKind="message" />
										{/each}
									</List>
								{/if}
							</Stack>
						</Section>
					{/if}
					{#if run.measurements.length}
						<Collapse label="Memory measurements ({run.measurements.length})" indent={false}>
							<KeyRows dense rows={run.measurements.map((m) => ({ label: m.key, value: bytes(m.bytes), mono: true, tip: m.line || undefined }))} />
						</Collapse>
					{/if}
				</Stack>
			</Section>
		</Stack>
	</div>
{/if}

<style>
	.body {
		margin-top: var(--nebu-space-4);
	}
	.failure {
		white-space: pre-wrap;
		overflow-wrap: anywhere;
	}
	.table-wrap {
		overflow-x: auto;
		border: 1px solid var(--nebu-border);
		border-radius: var(--neo-border-radius);
	}
	.bench-table {
		width: 100%;
		border-collapse: collapse;
		font-size: var(--nebu-text-secondary);
		font-variant-numeric: tabular-nums;
	}
	.bench-table th,
	.bench-table td {
		padding: 6px 10px;
		text-align: left;
		border-bottom: 1px solid var(--nebu-border);
		vertical-align: top;
	}
	.bench-table th {
		font-size: var(--nebu-text-caption);
		font-weight: 500;
		color: var(--nebu-text-muted);
		background: var(--nebu-surface-sunken);
		white-space: nowrap;
	}
	.bench-table tbody tr:last-child td {
		border-bottom: 0;
	}
	.bench-table.compact td,
	.bench-table.compact th {
		padding: 4px 8px;
	}
	.numcol {
		text-align: right;
		white-space: nowrap;
	}
	.case-cell {
		display: flex;
		flex-direction: column;
		gap: 3px;
		min-width: 12rem;
	}
	.case-title {
		font-weight: 500;
	}
	.point-params {
		display: flex;
		flex-wrap: wrap;
		gap: 4px;
	}
	.chip {
		padding: 1px 5px;
		font-size: var(--nebu-text-caption);
		background: var(--nebu-surface-sunken);
		border-radius: 4px;
		box-shadow: var(--neo-box-shadow-inset-1);
	}
	.stddev {
		display: block;
	}
	.counter-group {
		display: flex;
		flex-direction: column;
		gap: 6px;
	}
	.group-head {
		display: flex;
		gap: var(--nebu-space-2);
		align-items: center;
	}
	.raw {
		margin: 0;
		white-space: pre-wrap;
		overflow-wrap: anywhere;
	}
</style>
