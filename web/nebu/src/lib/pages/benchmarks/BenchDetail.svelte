<script lang="ts">
	import { create } from '@bufbuild/protobuf';
	import { untrack } from 'svelte';
	import { SvelteSet } from 'svelte/reactivity';
	import { NeoButton } from '#lib/neo/buttons/index.js';
	import { NeoPill } from '#lib/neo/pill/index.js';
	import { isCancel, reason, rpc } from '#lib/api/transport.js';
	import { bytes, duration, enumLabel, ms, num, pct, shortId, when } from '#lib/format.js';
	import { live } from '#lib/live/events.svelte.js';
	import type { AffinityReport, NumaMemory } from '#lib/proto/nebu/v1/affinity_pb.js';
	import {
		BenchmarkExportFormat,
		BenchmarkPhaseSchema,
		BenchmarkRankConstraintsSchema,
		BenchmarkRankObjective,
		BenchmarkRankWeightsSchema,
		BenchmarkState,
		BenchmarkStateSchema,
		type BenchmarkRun,
		type BenchmarkSampleStats,
		type BenchmarkTrial,
		type RankBenchmarksResponse
	} from '#lib/proto/nebu/v1/benchmark_pb.js';
	import TelemetryChart from '#lib/pages/benchmarks/TelemetryChart.svelte';
	import { toast } from '#lib/shell/notify.svelte.js';
	import Bar from '#lib/ui/Bar.svelte';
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
	import FieldRow from '#lib/ui/fields/FieldRow.svelte';
	import NumberField from '#lib/ui/fields/Number.svelte';
	import Select from '#lib/ui/fields/Select.svelte';
	import Switch from '#lib/ui/fields/Switch.svelte';
	import { fieldTip } from '#lib/ui/fields/tip.js';
	import type { Option } from '#lib/ui/fields/types.js';
	import PanelHeader from '#lib/ui/layout/PanelHeader.svelte';
	import Row from '#lib/ui/layout/Row.svelte';
	import Section from '#lib/ui/layout/Section.svelte';
	import Stack from '#lib/ui/layout/Stack.svelte';
	import { clockTick } from '#lib/ui/clock.svelte.js';
	import { benchmarkLamp, benchmarkShape } from '#lib/ui/status.js';
	import { installLabel, modelPhrase } from '#lib/pages/serve/serve.js';
	import {
		downloadBenchmarkExport,
		formatCounterValue,
		formatCv,
		formatElapsedMs,
		formatEnergy,
		formatMsPerTok,
		formatRanges,
		formatSamplesList,
		formatTps,
		groupProfileCounters,
		kindLabel,
		peakVramBytes,
		summarizeAffinity
	} from '#lib/pages/benchmarks/benchmarks.js';
	import CaretDownIcon from 'phosphor-svelte/lib/CaretDownIcon';
	import CaretRightIcon from 'phosphor-svelte/lib/CaretRightIcon';
	import DownloadSimpleIcon from 'phosphor-svelte/lib/DownloadSimpleIcon';
	import FileTextIcon from 'phosphor-svelte/lib/FileTextIcon';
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
	let exporting = $state(false);
	const expandedTrials = new SvelteSet<number>();

	// Constrained best-configuration ranking state
	let rankObjective = $state<string>(String(BenchmarkRankObjective.DECODE_TPS));
	let rankMinContext = $state(0);
	let rankMinVramHeadroomGiB = $state(0);
	let rankMaxCvPct = $state(0);
	let rankMinPrefill = $state(0);
	let rankMinDecode = $state(0);
	let rankMaxTtftMs = $state(0);
	let rankWeightDecode = $state(1);
	let rankWeightPrefill = $state(0.5);
	let rankWeightTtft = $state(0);
	let rankWeightEnergy = $state(0);
	let rankRequireAffinity = $state(false);
	let rankExcludeUnreliable = $state(false);
	let rankIncludeRejected = $state(true);
	let rankBusy = $state(false);
	let rankError = $state('');
	let rankResult = $state<RankBenchmarksResponse | undefined>(undefined);
	const isWeightedObjective = $derived(Number(rankObjective) === BenchmarkRankObjective.WEIGHTED);

	const rankObjectiveOptions: Option<string>[] = [
		{ value: String(BenchmarkRankObjective.DECODE_TPS), label: 'Decode throughput (tok/s)' },
		{ value: String(BenchmarkRankObjective.PREFILL_TPS), label: 'Prefill throughput (tok/s)' },
		{ value: String(BenchmarkRankObjective.TTFT_MS), label: 'Lowest TTFT (ms)' },
		{ value: String(BenchmarkRankObjective.ENERGY_PER_TOKEN), label: 'Lowest energy (J/tok)' },
		{ value: String(BenchmarkRankObjective.WEIGHTED), label: 'Weighted composite' }
	];

	async function exportBundle(format: BenchmarkExportFormat) {
		if (!run || exporting) return;
		exporting = true;
		try {
			const filename = await downloadBenchmarkExport(run.id, format);
			toast.success(`Exported ${filename}`);
		} catch (err) {
			toast.error('Export failed', reason(err));
		} finally {
			exporting = false;
		}
	}

	async function evaluateRanking() {
		if (!run || rankBusy) return;
		rankBusy = true;
		rankError = '';
		try {
			const constraints = create(BenchmarkRankConstraintsSchema, {
				minContextCapacity: Math.max(0, Math.round(rankMinContext)),
				minVramHeadroomBytes: rankMinVramHeadroomGiB > 0 ? BigInt(Math.round(rankMinVramHeadroomGiB * 1024 * 1024 * 1024)) : 0n,
				maxCv: rankMaxCvPct > 0 ? rankMaxCvPct / 100 : 0,
				minPrefillTps: Math.max(0, rankMinPrefill),
				minDecodeTps: Math.max(0, rankMinDecode),
				maxTtftMs: Math.max(0, rankMaxTtftMs),
				requireAffinityAchieved: rankRequireAffinity,
				excludeUnreliable: rankExcludeUnreliable
			});
			const objective = Number(rankObjective) as BenchmarkRankObjective;
			const weights =
				objective === BenchmarkRankObjective.WEIGHTED
					? create(BenchmarkRankWeightsSchema, {
							decodeTps: Math.max(0, rankWeightDecode),
							prefillTps: Math.max(0, rankWeightPrefill),
							ttftMs: Math.max(0, rankWeightTtft),
							energyPerToken: Math.max(0, rankWeightEnergy)
						})
					: undefined;
			rankResult = await rpc.benchmarks.rankBenchmarks({
				benchmarkIds: [run.id],
				objective,
				constraints,
				weights,
				includeRejected: rankIncludeRejected
			});
		} catch (err) {
			rankError = reason(err);
			rankResult = undefined;
		} finally {
			rankBusy = false;
		}
	}

	function toggleTrial(idx: number) {
		if (expandedTrials.has(idx)) expandedTrials.delete(idx);
		else expandedTrials.add(idx);
	}

	function hasTrialDetails(tr: BenchmarkTrial): boolean {
		return (
			tr.samplesTps.length > 0 ||
			tr.samplesNs.length > 0 ||
			tr.promptSamplesTps.length > 0 ||
			tr.ttftSamplesMs.length > 0 ||
			tr.decodeStats !== undefined ||
			tr.promptStats !== undefined ||
			tr.ttftStats !== undefined ||
			tr.hardware !== undefined ||
			tr.affinityReport !== undefined ||
			tr.vramHeadroomBytes > 0n ||
			tr.energyJoulesPerToken > 0 ||
			tr.reliabilityWarnings.length > 0
		);
	}

	function numaComparisonRows(rep: AffinityReport | undefined): { node: number; peak?: NumaMemory; steady?: NumaMemory }[] {
		if (!rep) return [];
		const peakList = rep.peakRssMemoryNodes.length ? rep.peakRssMemoryNodes : rep.memoryNodes;
		const steadyList = rep.steadyStateMemoryNodes;
		const byNode = new Map<number, { node: number; peak?: NumaMemory; steady?: NumaMemory }>();
		for (const nm of peakList) {
			const entry = byNode.get(nm.node) ?? { node: nm.node };
			entry.peak = nm;
			byNode.set(nm.node, entry);
		}
		for (const nm of steadyList) {
			const entry = byNode.get(nm.node) ?? { node: nm.node };
			entry.steady = nm;
			byNode.set(nm.node, entry);
		}
		return [...byNode.values()].sort((a, b) => a.node - b.node);
	}

	function trialStatRows(tr: BenchmarkTrial): { label: string; unit: string; stats: BenchmarkSampleStats }[] {
		const out: { label: string; unit: string; stats: BenchmarkSampleStats }[] = [];
		if (tr.decodeStats) out.push({ label: 'Decode', unit: 'tok/s', stats: tr.decodeStats });
		if (tr.promptStats) out.push({ label: 'Prompt', unit: 'tok/s', stats: tr.promptStats });
		if (tr.ttftStats) out.push({ label: 'TTFT', unit: 'ms', stats: tr.ttftStats });
		return out;
	}

	$effect(() => {
		void id;
		rankResult = undefined;
		rankError = '';
	});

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
	const hasContextKv = $derived((run?.trials ?? []).some((t) => t.contextCapacity > 0 || t.effectiveKvBytes > 0n));
	const hasExpandableTrials = $derived((run?.trials ?? []).some(hasTrialDetails));
	const trialColCount = $derived(4 + (hasContextKv ? 1 : 0) + (hasTtft ? 1 : 0) + (hasAcceptance ? 1 : 0) + (hasTraceIds ? 1 : 0));

	const keyProvenanceRows = $derived.by((): KeyRow[] => {
		if (!run) return [];
		const prov = run.provenance;
		const slot = run.slotId ? live.slots.get(run.slotId) : undefined;
		const slotLabel = prov?.slotName || slot?.name || run.slotId;
		return [
			{ label: 'model', value: modelPhrase(run) },
			{ label: 'runtime', value: [run.runtimeId, prov?.runtimeVersion].filter(Boolean).join(' ') },
			...(slotLabel
				? [{ label: 'slot', value: slotLabel, href: run.slotId ? `/serve?slot=${encodeURIComponent(run.slotId)}` : undefined }]
				: run.online?.target
					? [{ label: 'target', value: run.online.target }]
					: []),
			{ label: 'started', value: run.startedAt ? when(run.startedAt) : '' },
			{ label: 'duration', value: run.startedAt ? duration(run.startedAt, run.finishedAt, clockTick.now) : '' }
		];
	});

	const provenanceRows = $derived.by((): KeyRow[] => {
		if (!run) return [];
		const prov = run.provenance;
		const slot = run.slotId ? live.slots.get(run.slotId) : undefined;
		const inst = run.instanceId ? live.instances.get(run.instanceId) : undefined;
		const install = run.installId ? live.installs.get(run.installId) : undefined;
		const slotLabel = prov?.slotName || slot?.name || run.slotId;
		const commit = prov?.buildCommit || run.buildCommit;
		const warmupSummary =
			run.effectiveWarmupStrategy && run.effectiveWarmupStrategy !== 'none'
				? [
						run.effectiveWarmupStrategy,
						run.warmupRepetitionsExcluded > 0 ? `${run.warmupRepetitionsExcluded} reps excluded` : '',
						run.warmupDurationMsExecuted > 0 ? `${run.warmupDurationMsExecuted} ms` : ''
					]
						.filter(Boolean)
						.join(' · ')
				: '';
		const cpuSummary =
			prov && (prov.cpuModel || prov.cpuCores > 0 || prov.cpuThreads > 0)
				? [prov.cpuModel, prov.cpuCores > 0 || prov.cpuThreads > 0 ? `${prov.cpuCores}c/${prov.cpuThreads}t` : ''].filter(Boolean).join(' · ')
				: '';
		return [
			{ label: 'ID', value: run.id, mono: true, copy: true },
			{ label: 'kind', value: kindLabel(run.kind) },
			{ label: 'state', value: enumLabel(BenchmarkStateSchema, run.state) },
			{ label: 'target', value: run.online?.target ?? '' },
			{ label: 'slot', value: slotLabel, href: run.slotId ? `/serve?slot=${encodeURIComponent(run.slotId)}` : undefined },
			{ label: 'instance', value: inst?.name ?? run.instanceId, href: run.instanceId ? `/serve/${encodeURIComponent(run.instanceId)}` : undefined },
			{ label: 'model', value: modelPhrase(run) },
			{ label: 'model revision', value: prov?.modelRevision ?? '', mono: true },
			{ label: 'model commit', value: prov?.modelCommit ?? '', mono: true },
			{ label: 'model format / size', value: [prov?.modelFormat, prov && prov.modelBytes > 0n ? bytes(prov.modelBytes) : ''].filter(Boolean).join(' · ') },
			{ label: 'weights SHA-256', value: prov?.weightsSha256 ?? '', mono: true, copy: !!prov?.weightsSha256 },
			{ label: 'runtime', value: [run.runtimeId, prov?.runtimeVersion].filter(Boolean).join(' ') },
			{ label: 'install', value: prov?.runtimeVersion ? `${run.installId} (${prov.runtimeVersion})` : install ? installLabel(install) : run.installId, mono: true },
			{ label: 'executable', value: prov?.executablePath ?? '', mono: true },
			{ label: 'executable SHA-256', value: prov?.executableSha256 ?? '', mono: true, copy: !!prov?.executableSha256 },
			{ label: 'build', value: [prov?.buildId, prov?.buildVariant].filter(Boolean).join(' · '), mono: true },
			{ label: 'build commit', value: commit, mono: true, copy: commit !== '' },
			{ label: 'build patches', value: prov?.buildPatches.join(', ') ?? '', mono: true },
			{ label: 'effective load mode', value: prov?.effectiveLoadMode ?? '', mono: true },
			{ label: 'warmup strategy', value: warmupSummary, mono: true },
			{ label: 'GPUs', value: prov?.gpuNames.join(', ') ?? '' },
			{ label: 'GPU driver', value: prov?.gpuDriverVersion ?? '', mono: true },
			{ label: 'CPU', value: cpuSummary },
			{ label: 'NUMA topology', value: prov?.numaSummary ?? '', mono: true },
			{ label: 'task', value: run.taskId ? shortId(run.taskId) : '', href: run.taskId ? `/tasks/${encodeURIComponent(run.taskId)}` : undefined, mono: true },
			{ label: 'started', value: run.startedAt ? when(run.startedAt) : '' },
			{ label: 'finished', value: run.finishedAt ? when(run.finishedAt) : '' },
			{ label: 'duration', value: run.startedAt ? duration(run.startedAt, run.finishedAt, clockTick.now) : '' },
			{ label: 'tags', value: run.tags.join(', ') }
		];
	});

	const provenanceCommand = $derived((run?.provenance?.command ?? []).join(' '));
	const provenanceEnvRows = $derived.by((): KeyRow[] =>
		Object.entries(run?.provenance?.envOverrides ?? {})
			.sort(([a], [b]) => a.localeCompare(b))
			.map(([k, v]) => ({ label: k, value: v, mono: true }))
	);
	const provenanceBuildVarsRows = $derived.by((): KeyRow[] =>
		Object.entries(run?.provenance?.buildVars ?? {})
			.sort(([a], [b]) => a.localeCompare(b))
			.map(([k, v]) => ({ label: k, value: v, mono: true }))
	);
	const provenanceDefaultsRows = $derived.by((): KeyRow[] =>
		Object.entries(run?.provenance?.runtimeDefaults ?? {})
			.sort(([a], [b]) => a.localeCompare(b))
			.map(([k, v]) => ({ label: k, value: v, mono: true }))
	);

	const runNumaRows = $derived(numaComparisonRows(run?.affinityReport));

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
			const hasTargets = rep.targetNodes.length > 0;
			if (hasTargets && rep.memoryNodes.length) {
				out.push({ label: 'local memory', value: `${(rep.localMemoryRatio * 100).toFixed(1)}% (anon ${(rep.localAnonRatio * 100).toFixed(1)}%)` });
			}
			if (rep.peakRssBytes > 0n) {
				const parts = [`${bytes(rep.peakRssBytes)}`];
				if (hasTargets) {
					parts.push(`${(rep.peakRssLocalRatio * 100).toFixed(1)}% local`);
					if (rep.minLocalRatioAfterWarmup > 0) parts.push(`min post-warmup ${(rep.minLocalRatioAfterWarmup * 100).toFixed(1)}%`);
				}
				if (rep.residencySamples > 0) parts.push(`${rep.residencySamples} samples`);
				out.push({ label: 'peak RSS', value: parts.join(' · ') });
			}
			if (rep.steadyStateRssBytes > 0n) {
				const steadyVal = hasTargets
					? `${bytes(rep.steadyStateRssBytes)} · ${(rep.steadyStateLocalRatio * 100).toFixed(1)}% local`
					: bytes(rep.steadyStateRssBytes);
				out.push({ label: 'steady-state RSS', value: steadyVal });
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

	const hardwareMetaRows = $derived.by((): KeyRow[] => {
		const hw = run?.hardware;
		if (!hw) return [];
		const rows: KeyRow[] = [];
		if (hw.gpuTelemetrySource) rows.push({ label: 'GPU telemetry', value: hw.gpuTelemetrySource, mono: true });
		if (hw.pciePeakGen > 0 || hw.pciePeakWidth > 0) {
			const parts = [hw.pciePeakGen > 0 ? `Gen${hw.pciePeakGen}` : '', hw.pciePeakWidth > 0 ? `x${hw.pciePeakWidth}` : ''].filter(Boolean);
			rows.push({ label: 'PCIe peak link', value: parts.join(' '), mono: true });
		}
		if (hw.pcieSampled && hw.pcieSource) {
			rows.push({ label: 'PCIe throughput', value: `sampled via ${hw.pcieSource}`, mono: true });
		} else if (hw.pcieUnavailableReason) {
			rows.push({ label: 'PCIe throughput', value: `unavailable (${hw.pcieUnavailableReason})`, color: 'warning' });
		}
		return rows;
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
			<NeoButton text disabled={exporting} onclick={() => exportBundle(BenchmarkExportFormat.JSON)}>
				{#snippet icon()}<FileTextIcon size={16} />{/snippet}
				JSON
			</NeoButton>
			<NeoButton text disabled={exporting} onclick={() => exportBundle(BenchmarkExportFormat.ZIP)}>
				{#snippet icon()}<DownloadSimpleIcon size={16} />{/snippet}
				ZIP
			</NeoButton>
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

			{#if run.state === BenchmarkState.RUNNING && run.progress}
				{@const prog = run.progress}
				{@const curParamEntries = Object.entries(prog.currentParams).sort(([a], [b]) => a.localeCompare(b))}
				<Section title="Live progress" level={3}>
					<Stack gap={12}>
						<Bar
							segments={[{ kind: 'used', label: 'Completed points', bytes: prog.completedPoints }]}
							total={Math.max(prog.totalPoints, 1)}
							height={10}
							format={(v) => `${v} / ${prog.totalPoints} points`}
						/>
						<KeyRows
							dense
							rows={[
								{ label: 'points', value: `${prog.completedPoints} / ${prog.totalPoints}` },
								{ label: 'repetition', value: prog.totalRepetitions > 0 ? `${prog.currentRepetition} / ${prog.totalRepetitions}` : '' },
								{ label: 'current combo', value: prog.currentPoint, mono: true },
								{ label: 'elapsed', value: formatElapsedMs(prog.elapsedMs) },
								{ label: 'estimated remaining', value: prog.estimatedRemainingMs > 0n ? formatElapsedMs(prog.estimatedRemainingMs) : '' }
							]}
						/>
						{#if curParamEntries.length}
							<div class="point-params">
								{#each curParamEntries as [k, v] (k)}
									<span class="chip mono">{k}={v}</span>
								{/each}
							</div>
						{/if}
					</Stack>
				</Section>
			{/if}

			{#if run.warnings.length}
				<List>
					{#each run.warnings as w, i (`${i}:${w}`)}
						<ListRow lamp="warning" primary={w} primaryKind="message" />
					{/each}
				</List>
			{/if}

			{#if run.reliabilityWarnings.length}
				<Section title="Statistical reliability warnings" level={3}>
					<List>
						{#each run.reliabilityWarnings as rw, i (`${i}:${rw.code}:${rw.metric}`)}
							<ListRow
								lamp={rw.severity === 'critical' ? 'error' : 'warning'}
								primary={rw.message}
								secondary={`${rw.code}${rw.metric ? ` · ${rw.metric}` : ''}`}
								primaryKind="message"
							/>
						{/each}
					</List>
				</Section>
			{/if}

			{#if run.candidateSnapshots.length}
				<Section title="Online sweep candidates" level={3}>
					<div class="table-wrap">
						<table class="bench-table compact">
							<thead>
								<tr>
									<th>Candidate</th>
									<th>Instance</th>
									<th>Install</th>
									<th class="numcol">Startup</th>
									<th>Parameters</th>
									<th>Status</th>
								</tr>
							</thead>
							<tbody>
								{#each run.candidateSnapshots as snap, i (`${snap.name}:${i}`)}
									{@const snapParams = Object.entries(snap.params).sort(([a], [b]) => a.localeCompare(b))}
									<tr>
										<td class="case-title">{snap.name}</td>
										<td class="mono">{snap.instanceId ? shortId(snap.instanceId) : '—'}</td>
										<td class="mono">{snap.installId || '—'}</td>
										<td class="numcol">{snap.startupMs > 0n ? formatElapsedMs(snap.startupMs) : '—'}</td>
										<td>
											{#if snapParams.length}
												<span class="point-params">
													{#each snapParams as [k, v] (k)}
														<span class="chip mono">{k}={v}</span>
													{/each}
												</span>
											{:else}
												—
											{/if}
										</td>
										<td>
											{#if snap.error}
												<span class="error-text caption">{snap.error}</span>
											{:else}
												<NeoPill size="small" tinted label="ok" />
											{/if}
										</td>
									</tr>
								{/each}
							</tbody>
						</table>
					</div>
				</Section>
			{/if}

			{#if kpis.length}
				<Facts items={kpis} size="section" />
			{:else if run.state === BenchmarkState.RUNNING && !run.progress}
				<p class="secondary">Benchmark is running… results will appear automatically as it completes.</p>
			{/if}

			{#if run.diagnostics}
				{@const diag = run.diagnostics}
				<Section title="Failure diagnostics" level={3}>
					<Stack gap={12}>
						<KeyRows
							dense
							rows={[
								{ label: 'exit code', value: String(diag.exitCode), mono: true },
								{ label: 'command', value: diag.command.join(' '), mono: true, copy: diag.command.length > 0 },
								{ label: 'stdout', value: `${bytes(diag.stdoutBytes)}${diag.stdoutTruncated ? ' (truncated)' : ''}` },
								{ label: 'stderr', value: `${bytes(diag.stderrBytes)}${diag.stderrTruncated ? ' (truncated)' : ''}` }
							]}
						/>
						{#if diag.stdout}
							<Collapse label="Captured stdout ({bytes(diag.stdoutBytes)}{diag.stdoutTruncated ? ', truncated' : ''})" open indent={false}>
								<Screen><pre class="raw">{diag.stdout}</pre></Screen>
							</Collapse>
						{/if}
						{#if diag.stderr}
							<Collapse label="Captured stderr ({bytes(diag.stderrBytes)}{diag.stderrTruncated ? ', truncated' : ''})" open indent={false}>
								<Screen><pre class="raw">{diag.stderr}</pre></Screen>
							</Collapse>
						{/if}
					</Stack>
				</Section>
			{/if}

			{#if run.trials.length}
				<Section title="Trials" level={3}>
					<div class="table-wrap">
						<table class="bench-table">
							<thead>
								<tr>
									<th>Case / parameters</th>
									{#if hasContextKv}<th class="numcol">Context / KV</th>{/if}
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
									{@const expandable = hasExpandableTrials && hasTrialDetails(tr)}
									{@const isOpen = expandedTrials.has(idx)}
									{@const primaryStats = tr.decodeStats ?? tr.promptStats}
									<tr class:expandable onclick={expandable ? () => toggleTrial(idx) : undefined}>
										<td class="case-cell">
											<span class="case-head-inline">
												{#if expandable}
													<span class="caret" aria-hidden="true">
														{#if isOpen}<CaretDownIcon size={14} />{:else}<CaretRightIcon size={14} />{/if}
													</span>
												{/if}
												<span class="case-title">{tr.name || `trial ${idx + 1}`}</span>
											</span>
											{#if pointEntries.length}
												<span class="point-params">
													{#each pointEntries as [k, v] (k)}
														<span class="chip mono">{k}={v}</span>
													{/each}
												</span>
											{/if}
											{#if tr.promptTokens > 0 || tr.completionTokens > 0 || tr.depthTokens > 0}
												<span class="caption">{num(tr.promptTokens)} in · {num(tr.completionTokens)} out{#if tr.cachedTokens > 0} · {num(tr.cachedTokens)} cached{/if}{#if tr.depthTokens > 0} · depth {num(tr.depthTokens)}{/if}</span>
											{/if}
											{#if tr.error}<span class="error-text caption">{tr.error}</span>{/if}
										</td>
										{#if hasContextKv}
											<td class="numcol">
												{#if tr.contextCapacity > 0}
													<span class="mono">{num(tr.contextCapacity)}</span>
												{:else}
													—
												{/if}
												{#if tr.effectiveKvBytes > 0n}
													<span class="caption stddev">KV {bytes(tr.effectiveKvBytes)}</span>
												{/if}
											</td>
										{/if}
										<td class="numcol">
											{formatTps(tr.promptTokensPerSecond) || '—'}
											{#if tr.promptStats && tr.promptStats.median > 0 && !tr.decodeStats}
												<span class="caption stddev">med {tr.promptStats.median.toFixed(1)}{tr.promptStats.cv > 0 ? ` · CV ${formatCv(tr.promptStats.cv)}` : ''}</span>
											{/if}
										</td>
										<td class="numcol">
											{formatTps(tr.decodeTokensPerSecond) || '—'}
											{#if tr.decodeTpsStddev > 0}
												<span class="caption stddev">±{tr.decodeTpsStddev.toFixed(1)}{tr.decodeStats?.cv ? ` · CV ${formatCv(tr.decodeStats.cv)}` : ''}</span>
											{/if}
											{#if primaryStats && primaryStats.median > 0 && tr.decodeStats}
												<span class="caption stddev">med {primaryStats.median.toFixed(1)} [{primaryStats.min.toFixed(1)}–{primaryStats.max.toFixed(1)}]</span>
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
									{#if isOpen}
										{@const statsList = trialStatRows(tr)}
										{@const trialNuma = numaComparisonRows(tr.affinityReport)}
										<tr class="detail-row">
											<td colspan={trialColCount}>
												<div class="trial-detail">
													{#if statsList.length}
														<div class="detail-block">
															<span class="label">Repetition statistics</span>
															<table class="bench-table compact">
																<thead>
																	<tr>
																		<th>Metric</th>
																		<th class="numcol">N</th>
																		<th class="numcol">Mean</th>
																		<th class="numcol">Median</th>
																		<th class="numcol">Min</th>
																		<th class="numcol">Max</th>
																		<th class="numcol">Stddev</th>
																		<th class="numcol">CV</th>
																	</tr>
																</thead>
																<tbody>
																	{#each statsList as item (item.label)}
																		<tr>
																			<td>{item.label} ({item.unit})</td>
																			<td class="numcol">{item.stats.count}</td>
																			<td class="numcol">{item.stats.mean.toFixed(2)}</td>
																			<td class="numcol">{item.stats.median > 0 ? item.stats.median.toFixed(2) : '—'}</td>
																			<td class="numcol">{item.stats.min > 0 ? item.stats.min.toFixed(2) : '—'}</td>
																			<td class="numcol">{item.stats.max > 0 ? item.stats.max.toFixed(2) : '—'}</td>
																			<td class="numcol">{item.stats.stddev > 0 ? item.stats.stddev.toFixed(2) : '—'}</td>
																			<td class="numcol">{formatCv(item.stats.cv) || '—'}</td>
																		</tr>
																	{/each}
																</tbody>
															</table>
														</div>
													{/if}
													{#if tr.samplesTps.length || tr.promptSamplesTps.length || tr.ttftSamplesMs.length || tr.samplesNs.length}
														<KeyRows
															dense
															rows={[
																{ label: 'throughput samples (tok/s)', value: formatSamplesList(tr.samplesTps), mono: true },
																{ label: 'prompt samples (tok/s)', value: formatSamplesList(tr.promptSamplesTps), mono: true },
																{ label: 'TTFT samples (ms)', value: formatSamplesList(tr.ttftSamplesMs), mono: true },
																{ label: 'elapsed samples (ms)', value: tr.samplesNs.length ? tr.samplesNs.map((ns) => (Number(ns) / 1e6).toFixed(1)).join(', ') : '', mono: true }
															]}
														/>
													{/if}
													{#if tr.hardware || tr.vramHeadroomBytes > 0n || tr.energyJoulesPerToken > 0}
														<div class="detail-block">
															<span class="label">Per-trial hardware</span>
															<KeyRows
																dense
																rows={[
																	{
																		label: 'GPU util',
																		value: tr.hardware?.gpuSampled
																			? `${pct(tr.hardware.gpuUtilActiveAvgPct > 0 ? tr.hardware.gpuUtilActiveAvgPct : tr.hardware.gpuUtilAvgPct, 1)} (peak ${pct(tr.hardware.gpuUtilPeakPct, 0)})`
																			: ''
																	},
																	{ label: 'peak VRAM', value: tr.hardware && tr.hardware.gpuVramPeakBytes > 0n ? bytes(tr.hardware.gpuVramPeakBytes) : '' },
																	{ label: 'VRAM headroom', value: tr.vramHeadroomBytes > 0n ? bytes(tr.vramHeadroomBytes) : '' },
																	{
																		label: 'GPU power',
																		value:
																			tr.hardware && (tr.hardware.gpuPowerActiveAvgWatts > 0 || tr.hardware.gpuPowerAvgWatts > 0)
																				? `${(tr.hardware.gpuPowerActiveAvgWatts > 0 ? tr.hardware.gpuPowerActiveAvgWatts : tr.hardware.gpuPowerAvgWatts).toFixed(1)} W`
																				: ''
																	},
																	{ label: 'energy / token', value: formatEnergy(tr.energyJoulesPerToken) },
																	{
																		label: 'PCIe TX / RX',
																		value:
																			tr.hardware && (tr.hardware.pcieTxMbpsAvg > 0 || tr.hardware.pcieRxMbpsAvg > 0)
																				? `${tr.hardware.pcieTxMbpsAvg.toFixed(1)} / ${tr.hardware.pcieRxMbpsAvg.toFixed(1)} MB/s`
																				: ''
																	}
																]}
															/>
														</div>
													{/if}
													{#if tr.affinityReport}
														{@const trialHasTargets = tr.affinityReport.targetNodes.length > 0}
														<div class="detail-block">
															<span class="label">Per-trial NUMA residency</span>
															<KeyRows
																dense
																rows={[
																	{
																		label: 'peak RSS',
																		value:
																			tr.affinityReport.peakRssBytes > 0n
																				? trialHasTargets
																					? `${bytes(tr.affinityReport.peakRssBytes)} · ${(tr.affinityReport.peakRssLocalRatio * 100).toFixed(1)}% local`
																					: bytes(tr.affinityReport.peakRssBytes)
																				: ''
																	},
																	{
																		label: 'steady-state RSS',
																		value:
																			tr.affinityReport.steadyStateRssBytes > 0n
																				? trialHasTargets
																					? `${bytes(tr.affinityReport.steadyStateRssBytes)} · ${(tr.affinityReport.steadyStateLocalRatio * 100).toFixed(1)}% local`
																					: bytes(tr.affinityReport.steadyStateRssBytes)
																				: ''
																	}
																]}
															/>
															{#if trialNuma.length}
																<table class="bench-table compact">
																	<thead>
																		<tr>
																			<th>Node</th>
																			<th class="numcol">Peak RSS</th>
																			<th class="numcol">Steady-state RSS</th>
																		</tr>
																	</thead>
																	<tbody>
																		{#each trialNuma as nr (nr.node)}
																			<tr>
																				<td class="mono">node {nr.node}</td>
																				<td class="numcol">{nr.peak ? bytes(nr.peak.bytes) : '—'}</td>
																				<td class="numcol">{nr.steady ? bytes(nr.steady.bytes) : '—'}</td>
																			</tr>
																		{/each}
																	</tbody>
																</table>
															{/if}
														</div>
													{/if}
													{#if tr.reliabilityWarnings.length}
														<div class="detail-block">
															<span class="label">Reliability warnings</span>
															<List>
																{#each tr.reliabilityWarnings as rw, ri (`${ri}:${rw.code}`)}
																	<ListRow
																		lamp={rw.severity === 'critical' ? 'error' : 'warning'}
																		primary={rw.message}
																		secondary={`${rw.code}${rw.metric ? ` · ${rw.metric}` : ''}`}
																		primaryKind="message"
																	/>
																{/each}
															</List>
														</div>
													{/if}
												</div>
											</td>
										</tr>
									{/if}
								{/each}
							</tbody>
						</table>
					</div>
				</Section>
			{/if}

			{#if run.trials.length > 0 && run.state === BenchmarkState.SUCCEEDED}
				<Section title="Rank configurations" level={3}>
					<Collapse label="Constrained ranking" quiet indent={false}>
						<div class="rank-fields">
							<FieldRow>
								<Select bind:value={rankObjective} options={rankObjectiveOptions} label="Objective" info={fieldTip('objective', 'Primary metric maximized or minimized')} />
								<NumberField bind:value={rankMinContext} label="Min context" unit="tokens" info={fieldTip('constraints.min_context_capacity', 'Minimum required context length capacity')} min={0} step={1024} emptyZero unset="Any" />
							</FieldRow>
							<FieldRow>
								<NumberField bind:value={rankMinVramHeadroomGiB} label="Min VRAM headroom" unit="GiB" info={fieldTip('constraints.min_vram_headroom_bytes', 'Minimum free VRAM required after loading')} min={0} step={0.5} fraction emptyZero unset="Any" />
								<NumberField bind:value={rankMaxCvPct} label="Max CV" unit="%" info={fieldTip('constraints.max_cv', 'Maximum allowed coefficient of variation')} min={0} max={100} step={1} emptyZero unset="Any" />
							</FieldRow>
							<FieldRow>
								<NumberField bind:value={rankMinPrefill} label="Min prefill" unit="tok/s" info={fieldTip('constraints.min_prefill_tps', 'Minimum prompt processing throughput')} min={0} step={50} emptyZero unset="Any" />
								<NumberField bind:value={rankMinDecode} label="Min decode" unit="tok/s" info={fieldTip('constraints.min_decode_tps', 'Minimum token generation throughput')} min={0} step={5} emptyZero unset="Any" />
							</FieldRow>
							<FieldRow>
								<NumberField bind:value={rankMaxTtftMs} label="Max TTFT" unit="ms" info={fieldTip('constraints.max_ttft_ms', 'Maximum time to first token')} min={0} step={50} emptyZero unset="Any" />
							</FieldRow>
							{#if isWeightedObjective}
								<FieldRow>
									<NumberField bind:value={rankWeightDecode} label="Decode weight" info={fieldTip('weights.decode_tps', 'Composite score weight for decode throughput')} min={0} step={0.1} fraction />
									<NumberField bind:value={rankWeightPrefill} label="Prefill weight" info={fieldTip('weights.prefill_tps', 'Composite score weight for prefill throughput')} min={0} step={0.1} fraction />
								</FieldRow>
								<FieldRow>
									<NumberField bind:value={rankWeightTtft} label="TTFT weight" info={fieldTip('weights.ttft_ms', 'Composite score weight for lower TTFT')} min={0} step={0.1} fraction />
									<NumberField bind:value={rankWeightEnergy} label="Energy weight" info={fieldTip('weights.energy_per_token', 'Composite score weight for lower energy/token')} min={0} step={0.1} fraction />
								</FieldRow>
							{/if}
							<FieldRow>
								<Switch bind:checked={rankExcludeUnreliable} label="Exclude unreliable" info={fieldTip('constraints.exclude_unreliable', 'Reject configurations with reliability warnings')} />
								<Switch bind:checked={rankRequireAffinity} label="Require affinity" info={fieldTip('constraints.require_affinity_achieved', 'Reject runs where CPU/NUMA locality degraded')} />
							</FieldRow>
							<Row>
								<Switch bind:checked={rankIncludeRejected} label="Show rejected" info={fieldTip('include_rejected', 'Include rejected configurations with violation reasons')} compact />
								<span class="fill"></span>
								<NeoButton elevation={2} disabled={rankBusy} onclick={evaluateRanking}>
									{rankBusy ? 'Ranking…' : 'Rank'}
								</NeoButton>
							</Row>
							{#if rankError}<p class="error-text">{rankError}</p>{/if}
							{#if rankResult}
								<p class="caption muted">Evaluated {rankResult.totalEvaluated} configuration(s); {rankResult.ranked.length} passed constraints.</p>
								{#if rankResult.ranked.length}
									<div class="table-wrap">
										<table class="bench-table compact">
											<thead>
												<tr>
													<th class="numcol">#</th>
													<th>Configuration</th>
													<th class="numcol">Score</th>
													<th class="numcol">Decode</th>
													<th class="numcol">Prefill</th>
													<th class="numcol">TTFT</th>
													<th class="numcol">Max CV</th>
													<th>Reliable</th>
												</tr>
											</thead>
											<tbody>
												{#each rankResult.ranked as cfg (`${cfg.benchmarkId}:${cfg.configKey}`)}
													<tr>
														<td class="numcol mono">{cfg.rank}</td>
														<td class="mono">{cfg.configKey}</td>
														<td class="numcol mono">{cfg.score.toFixed(3)}</td>
														<td class="numcol">{formatTps(cfg.decodeTps) || '—'}</td>
														<td class="numcol">{formatTps(cfg.prefillTps) || '—'}</td>
														<td class="numcol">{cfg.ttftMs > 0 ? ms(cfg.ttftMs) : '—'}</td>
														<td class="numcol">{formatCv(cfg.maxCv) || '—'}</td>
														<td><NeoPill size="small" tinted={cfg.reliable} label={cfg.reliable ? 'yes' : 'noisy'} /></td>
													</tr>
												{/each}
											</tbody>
										</table>
									</div>
								{/if}
								{#if rankResult.rejected.length}
									<div class="table-wrap">
										<table class="bench-table compact">
											<thead>
												<tr>
													<th>Rejected configuration</th>
													<th>Constraint violations</th>
												</tr>
											</thead>
											<tbody>
												{#each rankResult.rejected as cfg (`rej:${cfg.benchmarkId}:${cfg.configKey}`)}
													<tr>
														<td class="mono">{cfg.configKey}</td>
														<td class="caption error-text">{cfg.violations.join('; ')}</td>
													</tr>
												{/each}
											</tbody>
										</table>
									</div>
								{/if}
							{/if}
						</div>
					</Collapse>
				</Section>
			{/if}

			{#if run.hardware && (run.hardware.gpuSampled || run.hardware.perfSampled || run.hardware.perfUnavailableReason || run.hardware.pcieUnavailableReason || run.hardware.phases.length || run.hardware.telemetrySampleCount > 0 || run.hardware.warnings.length)}
				<Section title="Hardware telemetry" level={3}>
					<Stack gap={12}>
						{#if gpuFacts.length}
							<Facts items={gpuFacts} size="section" />
						{/if}
						{#if hardwareMetaRows.length}
							<KeyRows dense rows={hardwareMetaRows} />
						{/if}
						{#if run.hardware.phases.length}
							<div class="table-wrap">
								<table class="bench-table compact">
									<thead>
										<tr>
											<th>Phase</th>
											<th class="numcol">Samples</th>
											<th class="numcol">Duration</th>
											<th class="numcol">GPU avg</th>
											<th class="numcol">GPU peak</th>
											<th class="numcol">Mem avg</th>
											<th class="numcol">Peak VRAM</th>
											<th class="numcol">Power</th>
											<th class="numcol">PCIe TX/RX</th>
										</tr>
									</thead>
									<tbody>
										{#each run.hardware.phases as ph, i (`${i}:${ph.phase}`)}
											<tr>
												<td class="mono">{enumLabel(BenchmarkPhaseSchema, ph.phase)}</td>
												<td class="numcol">{ph.sampleCount}</td>
												<td class="numcol">{ph.durationMs > 0n ? `${(Number(ph.durationMs) / 1000).toFixed(2)}s` : '—'}</td>
												<td class="numcol">{pct(ph.gpuUtilAvgPct, 1)}</td>
												<td class="numcol">{pct(ph.gpuUtilPeakPct, 0)}</td>
												<td class="numcol">{pct(ph.gpuMemUtilAvgPct, 1)}</td>
												<td class="numcol">{ph.gpuVramPeakBytes > 0n ? bytes(ph.gpuVramPeakBytes) : '—'}</td>
												<td class="numcol">{ph.gpuPowerAvgWatts > 0 ? `${ph.gpuPowerAvgWatts.toFixed(1)} W` : '—'}</td>
												<td class="numcol">
													{ph.pcieTxMbpsAvg > 0 || ph.pcieRxMbpsAvg > 0
														? `${ph.pcieTxMbpsAvg.toFixed(1)} / ${ph.pcieRxMbpsAvg.toFixed(1)}`
														: '—'}
												</td>
											</tr>
										{/each}
									</tbody>
								</table>
							</div>
						{/if}
						{#if run.hardware.telemetrySampleCount > 0}
							<TelemetryChart id={run.id} sampleCount={run.hardware.telemetrySampleCount} />
						{/if}
						{#if perfRows.length}
							<KeyRows dense rows={perfRows} />
						{/if}
						{#if run.hardware.perfUnavailableReason}
							<p class="secondary warning-text">CPU perf unavailable: {run.hardware.perfUnavailableReason}</p>
						{/if}
						{#if run.hardware.warnings.length}
							<List>
								{#each run.hardware.warnings as w, i (`${i}:${w}`)}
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

			{#if run.parity}
				{@const pr = run.parity}
				<Collapse
					label="Slot parity"
					note={`${pr.inherited.length} inherited · ${pr.overridden.length} overridden · ${pr.omitted.length} omitted`}
					quiet
					indent={false}
				>
					<Stack gap={12}>
						<KeyRows
							dense
							rows={[
								{ label: 'slot', value: pr.slotName || pr.slotId },
								{ label: 'inheritance', value: pr.slotInherited ? 'enabled' : 'disabled' }
							]}
						/>
						{#if pr.inherited.length || pr.overridden.length || pr.omitted.length}
							<div class="table-wrap">
								<table class="bench-table compact">
									<thead>
										<tr>
											<th>Status</th>
											<th>Setting</th>
											<th>Value</th>
											<th>Source</th>
											<th>Flag / detail</th>
										</tr>
									</thead>
									<tbody>
										{#each pr.inherited as s, i (`inh:${i}:${s.name}:${s.source}`)}
											<tr>
												<td><NeoPill size="small" tinted label="inherited" /></td>
												<td class="mono">{s.name}</td>
												<td class="mono">{s.value || '—'}</td>
												<td class="muted">{s.source || '—'}</td>
												<td class="mono">{[s.benchFlag, s.reason].filter(Boolean).join(' · ') || '—'}</td>
											</tr>
										{/each}
										{#each pr.overridden as s, i (`ovr:${i}:${s.name}:${s.source}`)}
											<tr>
												<td><NeoPill size="small" label="overridden" /></td>
												<td class="mono">{s.name}</td>
												<td class="mono">{s.value || '—'}</td>
												<td class="muted">{s.source || '—'}</td>
												<td>{s.reason || '—'}</td>
											</tr>
										{/each}
										{#each pr.omitted as s, i (`omi:${i}:${s.name}:${s.source}`)}
											<tr>
												<td><NeoPill size="small" label="omitted" /></td>
												<td class="mono">{s.name}</td>
												<td class="mono">{s.value || '—'}</td>
												<td class="muted">{s.source || '—'}</td>
												<td class="muted">{s.reason || '—'}</td>
											</tr>
										{/each}
									</tbody>
								</table>
							</div>
						{/if}
					</Stack>
				</Collapse>
			{/if}

			<Section title="Provenance" level={3}>
				<Stack gap={12}>
					<KeyRows dense rows={keyProvenanceRows} />
					<Collapse label="Full provenance" quiet indent={false}>
						<KeyRows dense rows={provenanceRows} />
					</Collapse>
					{#if provenanceCommand}
						<Collapse label="Resolved command" indent={false}>
							<Screen><pre class="raw">{provenanceCommand}</pre></Screen>
						</Collapse>
					{/if}
					{#if provenanceEnvRows.length}
						<Collapse label="Environment overrides ({provenanceEnvRows.length})" indent={false}>
							<KeyRows dense rows={provenanceEnvRows} />
						</Collapse>
					{/if}
					{#if provenanceBuildVarsRows.length}
						<Collapse label="Build variables ({provenanceBuildVarsRows.length})" indent={false}>
							<KeyRows dense rows={provenanceBuildVarsRows} />
						</Collapse>
					{/if}
					{#if provenanceDefaultsRows.length}
						<Collapse label="Runtime defaults ({provenanceDefaultsRows.length})" indent={false}>
							<KeyRows dense rows={provenanceDefaultsRows} />
						</Collapse>
					{/if}
					{#if paramRows.length}
						<Collapse label="Effective parameters ({paramRows.length})" indent={false}>
							<KeyRows dense rows={paramRows} />
						</Collapse>
					{/if}
					{#if affinityRows.length}
						<Section title="Process affinity" level={3}>
							<Stack gap={8}>
								<KeyRows dense rows={affinityRows} />
								{#if runNumaRows.length}
									<div class="table-wrap">
										<table class="bench-table compact">
											<thead>
												<tr>
													<th>NUMA node</th>
													<th class="numcol">Peak RSS</th>
													<th class="numcol">Peak anon / file</th>
													<th class="numcol">Steady-state RSS</th>
													<th class="numcol">Steady anon / file</th>
												</tr>
											</thead>
											<tbody>
												{#each runNumaRows as nr (nr.node)}
													<tr>
														<td class="mono">node {nr.node}</td>
														<td class="numcol">{nr.peak ? bytes(nr.peak.bytes) : '—'}</td>
														<td class="numcol muted">{nr.peak ? `${bytes(nr.peak.anonBytes)} / ${bytes(nr.peak.fileBytes)}` : '—'}</td>
														<td class="numcol">{nr.steady ? bytes(nr.steady.bytes) : '—'}</td>
														<td class="numcol muted">{nr.steady ? `${bytes(nr.steady.anonBytes)} / ${bytes(nr.steady.fileBytes)}` : '—'}</td>
													</tr>
												{/each}
											</tbody>
										</table>
									</div>
								{/if}
								{#if run.affinityReport?.warnings.length}
									<List>
										{#each run.affinityReport.warnings as w, i (`${i}:${w}`)}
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
	.expandable {
		cursor: pointer;
	}
	.expandable:hover td {
		background: var(--nebu-surface-sunken);
	}
	.case-head-inline {
		display: inline-flex;
		gap: 4px;
		align-items: center;
	}
	.caret {
		display: inline-flex;
		color: var(--nebu-text-muted);
	}
	.detail-row td {
		background: var(--nebu-surface-sunken);
		padding: 10px 12px;
	}
	.trial-detail {
		display: flex;
		flex-direction: column;
		gap: 12px;
	}
	.detail-block {
		display: flex;
		flex-direction: column;
		gap: 6px;
	}
	.rank-fields {
		display: flex;
		flex-direction: column;
		gap: var(--nebu-space-3);
		padding-top: var(--nebu-space-2);
	}
	.rank-fields > :global(* + *:not(.error-text, .caption, .table-wrap)) {
		padding-top: var(--nebu-space-3);
		border-top: 1px solid color-mix(in srgb, var(--nebu-border) 42%, transparent);
	}
</style>
