<script lang="ts">
	import { toJson } from '@bufbuild/protobuf';
	import { NeoButton } from '#lib/neo/buttons/index.js';
	import { isCancel, reason, rpc } from '#lib/api/transport.js';
	import { bytes, enumLabel } from '#lib/format.js';
	import {
		BenchmarkPhase,
		BenchmarkPhaseSchema,
		GetBenchmarkTelemetryResponseSchema,
		type BenchmarkPhaseSpan,
		type BenchmarkTelemetrySample,
		type GpuTelemetrySample
	} from '#lib/proto/nebu/v1/benchmark_pb.js';
	import { toast } from '#lib/shell/notify.svelte.js';
	import Empty from '#lib/ui/Empty.svelte';
	import Skeleton from '#lib/ui/Skeleton.svelte';
	import Segmented from '#lib/ui/fields/Segmented.svelte';
	import Select from '#lib/ui/fields/Select.svelte';
	import type { Option } from '#lib/ui/fields/types.js';
	import DownloadSimpleIcon from 'phosphor-svelte/lib/DownloadSimpleIcon';

	type MetricKey = 'power' | 'gpuUtil' | 'vram' | 'pcie' | 'clocks' | 'temp' | 'cpuUtil';

	interface MetricDef {
		key: MetricKey;
		label: string;
		unit: string;
		secondaryLabel?: string;
		format: (v: number) => string;
	}

	const METRICS: MetricDef[] = [
		{ key: 'gpuUtil', label: 'GPU util', unit: '%', format: (v) => `${v.toFixed(1)}%` },
		{ key: 'power', label: 'Power', unit: 'W', format: (v) => `${v.toFixed(1)} W` },
		{ key: 'vram', label: 'VRAM', unit: 'GiB', format: (v) => `${v.toFixed(2)} GiB` },
		{ key: 'pcie', label: 'PCIe TX/RX', unit: 'MB/s', secondaryLabel: 'RX', format: (v) => `${v.toFixed(1)} MB/s` },
		{ key: 'clocks', label: 'Clocks', unit: 'MHz', secondaryLabel: 'Mem', format: (v) => `${Math.round(v)} MHz` },
		{ key: 'temp', label: 'Temp', unit: '°C', format: (v) => `${v.toFixed(0)} °C` },
		{ key: 'cpuUtil', label: 'CPU util', unit: '%', format: (v) => `${v.toFixed(1)}%` }
	];
	const METRIC_OPTIONS: Option<MetricKey>[] = METRICS.map((m) => ({ value: m.key, label: m.label }));

	const PHASE_COLORS: Record<number, { fill: string; swatch: string; label: string }> = {
		[BenchmarkPhase.LOADING]: { fill: 'rgba(234, 179, 8, 0.16)', swatch: '#eab308', label: 'loading' },
		[BenchmarkPhase.WARMUP]: { fill: 'rgba(168, 85, 247, 0.14)', swatch: '#a855f7', label: 'warmup' },
		[BenchmarkPhase.PREFILL]: { fill: 'rgba(59, 130, 246, 0.16)', swatch: '#3b82f6', label: 'prefill' },
		[BenchmarkPhase.DECODE]: { fill: 'rgba(34, 197, 94, 0.16)', swatch: '#22c55e', label: 'decode' },
		[BenchmarkPhase.MIXED]: { fill: 'rgba(20, 184, 166, 0.16)', swatch: '#14b8a6', label: 'mixed' },
		[BenchmarkPhase.IDLE]: { fill: 'rgba(148, 163, 184, 0.08)', swatch: '#94a3b8', label: 'idle' }
	};

	let { id, sampleCount = 0 }: { id: string; sampleCount?: number } = $props();

	let samples = $state<BenchmarkTelemetrySample[]>([]);
	let phaseSpans = $state<BenchmarkPhaseSpan[]>([]);
	let totalSamples = $state(0);
	let downsampled = $state(false);
	let loading = $state(true);
	let error = $state('');
	let exporting = $state<'csv' | 'json' | ''>('');
	let metric = $state<MetricKey>('gpuUtil');
	let selectedDevice = $state('');
	let hoverIdx = $state<number | null>(null);

	let lastLoadedId = '';

	$effect(() => {
		const target = id;
		const count = sampleCount;
		void count;
		const abort = new AbortController();
		if (target !== lastLoadedId) {
			lastLoadedId = target;
			selectedDevice = '';
		}
		loading = true;
		error = '';
		hoverIdx = null;
		rpc.benchmarks
			.getBenchmarkTelemetry({ id: target, maxPoints: 400 }, { signal: abort.signal })
			.then((res) => {
				if (abort.signal.aborted) return;
				samples = res.samples;
				phaseSpans = res.phaseSpans;
				totalSamples = res.totalSamples;
				downsampled = res.downsampled;
				if (selectedDevice) {
					const present = new Set<string>();
					for (const s of res.samples) {
						for (const g of s.gpus) present.add(gpuFilterValue(g));
					}
					if (!present.has(selectedDevice)) selectedDevice = '';
				}
				if (!hasMetricData(res.samples, metric)) {
					const fallback = METRICS.find((m) => hasMetricData(res.samples, m.key));
					if (fallback) metric = fallback.key;
				}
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

	function gpuFilterValue(g: GpuTelemetrySample): string {
		return g.deviceId || String(g.deviceIndex);
	}

	function gpuDisplayLabel(g: GpuTelemetrySample): string {
		return g.deviceId || `gpu${g.deviceIndex}`;
	}

	const devices = $derived.by((): { value: string; label: string }[] => {
		const byVal = new Map<string, string>();
		for (const s of samples) {
			for (const g of s.gpus) {
				const v = gpuFilterValue(g);
				if (!byVal.has(v)) byVal.set(v, gpuDisplayLabel(g));
			}
		}
		return [...byVal.entries()]
			.sort(([a], [b]) => a.localeCompare(b))
			.map(([value, label]) => ({ value, label }));
	});

	function sampleGpus(s: BenchmarkTelemetrySample): GpuTelemetrySample[] {
		if (!selectedDevice) return s.gpus;
		return s.gpus.filter((g) => gpuFilterValue(g) === selectedDevice);
	}

	function extractValues(s: BenchmarkTelemetrySample, key: MetricKey): { primary?: number; secondary?: number } {
		const gpus = sampleGpus(s);
		switch (key) {
			case 'gpuUtil': {
				if (!gpus.length) return {};
				return { primary: gpus.reduce((a, g) => a + g.gpuUtilPct, 0) / gpus.length };
			}
			case 'power': {
				if (!gpus.length) return {};
				return { primary: gpus.reduce((a, g) => a + g.powerWatts, 0) };
			}
			case 'vram': {
				if (!gpus.length) return {};
				const total = gpus.reduce((a, g) => a + Number(g.vramUsedBytes), 0);
				return { primary: total / (1024 ** 3) };
			}
			case 'pcie': {
				if (!gpus.length) return {};
				return {
					primary: gpus.reduce((a, g) => a + g.pcieTxMbps, 0),
					secondary: gpus.reduce((a, g) => a + g.pcieRxMbps, 0)
				};
			}
			case 'clocks': {
				if (!gpus.length) return {};
				return {
					primary: gpus.reduce((a, g) => a + g.smClockMhz, 0) / gpus.length,
					secondary: gpus.reduce((a, g) => a + g.memClockMhz, 0) / gpus.length
				};
			}
			case 'temp': {
				if (!gpus.length) return {};
				return { primary: Math.max(...gpus.map((g) => g.tempC)) };
			}
			case 'cpuUtil': {
				if (!s.cpu) return {};
				return { primary: s.cpu.utilPct };
			}
		}
	}

	function hasMetricData(list: BenchmarkTelemetrySample[], key: MetricKey): boolean {
		for (const s of list) {
			const v = extractValues(s, key);
			if ((v.primary !== undefined && v.primary > 0) || (v.secondary !== undefined && v.secondary > 0)) {
				return true;
			}
		}
		return false;
	}

	const activeMetric = $derived(METRICS.find((m) => m.key === metric) ?? METRICS[0]!);

	// SVG geometry
	const W = 680;
	const H = 190;
	const PAD_L = 48;
	const PAD_R = 14;
	const PAD_T = 14;
	const PAD_B = 26;
	const PLOT_W = W - PAD_L - PAD_R;
	const PLOT_H = H - PAD_T - PAD_B;

	const series = $derived.by(() => {
		const pts = samples.map((s) => {
			const vals = extractValues(s, metric);
			return {
				sample: s,
				t: Number(s.offsetMs),
				primary: vals.primary,
				secondary: vals.secondary
			};
		});
		let maxT = 1;
		let maxY = 1;
		for (const p of pts) {
			if (Number.isFinite(p.t) && p.t > maxT) maxT = p.t;
			if (p.primary !== undefined && Number.isFinite(p.primary) && p.primary > maxY) maxY = p.primary;
			if (p.secondary !== undefined && Number.isFinite(p.secondary) && p.secondary > maxY) maxY = p.secondary;
		}
		for (const sp of phaseSpans) {
			const end = Number(sp.endOffsetMs);
			if (Number.isFinite(end) && end > maxT) maxT = end;
		}
		if (!Number.isFinite(maxY) || maxY <= 0) maxY = 1;
		else if (metric === 'gpuUtil') maxY = Math.max(100, maxY);
		else maxY = maxY * 1.1;

		const xOf = (t: number) => PAD_L + (Math.max(0, Number.isFinite(t) ? t : 0) / maxT) * PLOT_W;
		const yOf = (v: number) => PAD_T + PLOT_H - (Math.max(0, Number.isFinite(v) ? v : 0) / maxY) * PLOT_H;

		const buildPath = (pick: (p: (typeof pts)[number]) => number | undefined) => {
			let d = '';
			let open = false;
			for (const p of pts) {
				const v = pick(p);
				if (v === undefined || !Number.isFinite(v)) {
					open = false;
					continue;
				}
				d += `${open ? 'L' : 'M'}${xOf(p.t).toFixed(1)},${yOf(v).toFixed(1)} `;
				open = true;
			}
			return d.trim();
		};

		const buildDots = (pick: (p: (typeof pts)[number]) => number | undefined) => {
			const out: { x: number; y: number }[] = [];
			for (let i = 0; i < pts.length; i++) {
				const v = pick(pts[i]!);
				if (v === undefined || !Number.isFinite(v)) continue;
				const prev = i > 0 ? pick(pts[i - 1]!) : undefined;
				const next = i + 1 < pts.length ? pick(pts[i + 1]!) : undefined;
				if ((prev === undefined || !Number.isFinite(prev)) && (next === undefined || !Number.isFinite(next))) {
					out.push({ x: xOf(pts[i]!.t), y: yOf(v) });
				}
			}
			return out;
		};

		const bands = phaseSpans
			.filter((sp) => sp.phase !== BenchmarkPhase.UNSPECIFIED && sp.endOffsetMs > sp.startOffsetMs)
			.map((sp) => {
				const x1 = xOf(Number(sp.startOffsetMs));
				const x2 = xOf(Number(sp.endOffsetMs));
				const cfg = PHASE_COLORS[sp.phase] ?? PHASE_COLORS[BenchmarkPhase.IDLE]!;
				return { x: x1, w: Math.max(1, x2 - x1), fill: cfg.fill, label: cfg.label, phase: sp.phase };
			});

		const legendPhases = [...new Set(bands.map((b) => b.phase))]
			.map((p) => PHASE_COLORS[p])
			.filter((x): x is { fill: string; swatch: string; label: string } => Boolean(x));

		const yTicks = [0, 0.5, 1].map((f) => ({
			y: PAD_T + PLOT_H * (1 - f),
			label: formatAxisVal(maxY * f, metric)
		}));

		const xTicks = [0, 0.25, 0.5, 0.75, 1].map((f) => ({
			x: PAD_L + PLOT_W * f,
			label: `${((maxT * f) / 1000).toFixed(maxT >= 10000 ? 0 : 1)}s`
		}));

		return {
			pts,
			maxT,
			maxY,
			xOf,
			yOf,
			primaryPath: buildPath((p) => p.primary),
			secondaryPath: activeMetric.secondaryLabel ? buildPath((p) => p.secondary) : '',
			primaryDots: buildDots((p) => p.primary),
			secondaryDots: activeMetric.secondaryLabel ? buildDots((p) => p.secondary) : [],
			bands,
			legendPhases,
			yTicks,
			xTicks
		};
	});

	function formatAxisVal(v: number, key: MetricKey): string {
		if (key === 'vram') return v >= 10 ? v.toFixed(0) : v.toFixed(1);
		if (v >= 1000) return `${(v / 1000).toFixed(1)}k`;
		return String(Math.round(v));
	}

	const hovered = $derived(hoverIdx !== null ? series.pts[hoverIdx] : undefined);

	function onPointerMove(e: PointerEvent) {
		const svg = e.currentTarget as SVGSVGElement;
		const rect = svg.getBoundingClientRect();
		if (rect.width <= 0 || series.pts.length === 0) return;
		const relX = ((e.clientX - rect.left) / rect.width) * W;
		const targetT = Math.max(0, Math.min(series.maxT, ((relX - PAD_L) / PLOT_W) * series.maxT));
		let best = 0;
		let bestDist = Infinity;
		for (let i = 0; i < series.pts.length; i++) {
			const dist = Math.abs(series.pts[i]!.t - targetT);
			if (dist < bestDist) {
				bestDist = dist;
				best = i;
			}
		}
		hoverIdx = best;
	}

	function csvEscape(v: string, neutralizeFormula = false): string {
		let s = v;
		if (neutralizeFormula && s.length > 0 && /^[=+\-@\t\r]/.test(s)) {
			s = "'" + s;
		}
		if (s.includes(',') || s.includes('"') || s.includes('\n') || s.includes('\r')) {
			return `"${s.replaceAll('"', '""')}"`;
		}
		return s;
	}

	function toTelemetryCSV(list: BenchmarkTelemetrySample[]): string {
		const header = [
			'timestamp_ms', 'offset_ms', 'phase', 'trial_name',
			'device_id', 'device_index', 'gpu_util_pct', 'mem_util_pct',
			'vram_used_bytes', 'power_watts', 'sm_clock_mhz', 'mem_clock_mhz',
			'pstate', 'temp_c', 'pcie_gen', 'pcie_width', 'pcie_tx_mbps', 'pcie_rx_mbps',
			'cpu_util_pct', 'cpu_freq_mhz', 'cpu_rss_bytes', 'local_memory_ratio'
		];
		const lines = [header.join(',')];
		for (const s of list) {
			const phase = s.phase !== BenchmarkPhase.UNSPECIFIED ? enumLabel(BenchmarkPhaseSchema, s.phase) : '';
			const cpu = s.cpu;
			const cpuCols = cpu
				? [cpu.utilPct.toFixed(2), cpu.freqMhz.toFixed(1), String(cpu.rssBytes), cpu.localMemoryRatio.toFixed(4)]
				: ['', '', '', ''];
			if (s.gpus.length === 0) {
				lines.push([
					String(s.timestampMs), String(s.offsetMs), csvEscape(phase), csvEscape(s.trialName, true),
					'', '', '', '', '', '', '', '', '', '', '', '', '', '',
					...cpuCols
				].join(','));
				continue;
			}
			for (const g of s.gpus) {
				lines.push([
					String(s.timestampMs), String(s.offsetMs), csvEscape(phase), csvEscape(s.trialName, true),
					csvEscape(g.deviceId, true), String(g.deviceIndex),
					g.gpuUtilPct.toFixed(2), g.memUtilPct.toFixed(2), String(g.vramUsedBytes),
					g.powerWatts.toFixed(2), String(g.smClockMhz), String(g.memClockMhz),
					csvEscape(g.pstate, true), g.tempC.toFixed(1), String(g.pcieGen), String(g.pcieWidth),
					g.pcieTxMbps.toFixed(2), g.pcieRxMbps.toFixed(2),
					...cpuCols
				].join(','));
			}
		}
		return lines.join('\n') + '\n';
	}

	function triggerDownload(filename: string, mime: string, body: string) {
		const blob = new Blob([body], { type: mime });
		const url = URL.createObjectURL(blob);
		const a = document.createElement('a');
		a.href = url;
		a.download = filename;
		document.body.appendChild(a);
		a.click();
		a.remove();
		setTimeout(() => URL.revokeObjectURL(url), 1000);
	}

	async function exportData(fmt: 'csv' | 'json') {
		if (exporting) return;
		exporting = fmt;
		try {
			const res = await rpc.benchmarks.getBenchmarkTelemetry({ id, maxPoints: 0, deviceId: selectedDevice });
			const baseName = `benchmark-${id}-telemetry`;
			if (fmt === 'csv') {
				triggerDownload(`${baseName}.csv`, 'text/csv;charset=utf-8', toTelemetryCSV(res.samples));
			} else {
				const json = JSON.stringify(toJson(GetBenchmarkTelemetryResponseSchema, res), null, 2);
				triggerDownload(`${baseName}.json`, 'application/json;charset=utf-8', json + '\n');
			}
			toast.success(`Exported ${res.samples.length} samples as ${fmt.toUpperCase()}`);
		} catch (err) {
			toast.error('Export failed', reason(err));
		} finally {
			exporting = '';
		}
	}
</script>

<div class="telemetry-wrap">
	<div class="toolbar">
		<div class="metric-picker">
			<Segmented bind:value={metric} options={METRIC_OPTIONS} aria="Telemetry metric" />
		</div>
		<div class="actions dense">
			{#if devices.length > 1}
				<Select
					bind:value={() => selectedDevice || undefined, (v) => (selectedDevice = v ?? '')}
					options={devices}
					label="GPU"
					placeholder="All GPUs"
					clearable
					compact
					fit
				/>
			{/if}
			<NeoButton text loading={exporting === 'csv'} onclick={() => exportData('csv')}>
				{#snippet icon()}<DownloadSimpleIcon size={14} />{/snippet}
				CSV
			</NeoButton>
			<NeoButton text loading={exporting === 'json'} onclick={() => exportData('json')}>
				{#snippet icon()}<DownloadSimpleIcon size={14} />{/snippet}
				JSON
			</NeoButton>
		</div>
	</div>

	{#if loading}
		<Skeleton rows={3} kind="bars" />
	{:else if error}
		<Empty text="Telemetry failed to load" hint={error} />
	{:else if samples.length === 0}
		<Empty text="No telemetry samples recorded" />
	{:else}
		<div class="chart-box">
			<svg
				class="chart"
				viewBox="0 0 {W} {H}"
				role="img"
				aria-label="{activeMetric.label} over time"
				onpointermove={onPointerMove}
				onpointerleave={() => (hoverIdx = null)}
			>
				{#each series.bands as b, idx (idx)}
					<rect x={b.x} y={PAD_T} width={b.w} height={PLOT_H} fill={b.fill} />
				{/each}
				{#each series.yTicks as tick, idx (idx)}
					<line x1={PAD_L} y1={tick.y} x2={W - PAD_R} y2={tick.y} class="grid" />
					<text x={PAD_L - 6} y={tick.y + 3} text-anchor="end" class="axis">{tick.label}</text>
				{/each}
				{#each series.xTicks as tick, idx (idx)}
					<text x={tick.x} y={H - 6} text-anchor="middle" class="axis">{tick.label}</text>
				{/each}
				{#if series.secondaryPath}
					<path d={series.secondaryPath} fill="none" class="line-secondary" />
				{/if}
				{#if series.primaryPath}
					<path d={series.primaryPath} fill="none" class="line-primary" />
				{/if}
				{#each series.secondaryDots as pt, idx (idx)}
					<circle cx={pt.x} cy={pt.y} r="3" class="dot-secondary" />
				{/each}
				{#each series.primaryDots as pt, idx (idx)}
					<circle cx={pt.x} cy={pt.y} r="3" class="dot-primary" />
				{/each}
				{#if hovered}
					{@const hx = series.xOf(hovered.t)}
					<line x1={hx} y1={PAD_T} x2={hx} y2={PAD_T + PLOT_H} class="cursor" />
					{#if hovered.primary !== undefined}
						<circle cx={hx} cy={series.yOf(hovered.primary)} r="3.5" class="dot-primary" />
					{/if}
					{#if hovered.secondary !== undefined && activeMetric.secondaryLabel}
						<circle cx={hx} cy={series.yOf(hovered.secondary)} r="3.5" class="dot-secondary" />
					{/if}
				{/if}
			</svg>
		</div>

		<div class="meta-bar">
			<div class="legend">
				<span class="key"><span class="line-swatch primary"></span>{activeMetric.label}</span>
				{#if activeMetric.secondaryLabel}
					<span class="key"><span class="line-swatch secondary"></span>{activeMetric.secondaryLabel}</span>
				{/if}
				{#each series.legendPhases as ph (ph.label)}
					<span class="key"><span class="phase-swatch" style:background={ph.swatch}></span>{ph.label}</span>
				{/each}
			</div>
			<div class="readout mono">
				{#if hovered}
					{@const g0 = sampleGpus(hovered.sample)[0]}
					<span>{(hovered.t / 1000).toFixed(2)}s</span>
					{#if hovered.sample.phase !== BenchmarkPhase.UNSPECIFIED}
						<span>{enumLabel(BenchmarkPhaseSchema, hovered.sample.phase)}</span>
					{/if}
					{#if hovered.primary !== undefined}
						<span>{activeMetric.format(hovered.primary)}</span>
					{/if}
					{#if hovered.secondary !== undefined && activeMetric.secondaryLabel}
						<span>{activeMetric.secondaryLabel} {activeMetric.format(hovered.secondary)}</span>
					{/if}
					{#if g0?.pstate}
						<span>{g0.pstate}</span>
					{/if}
					{#if g0 && (g0.pcieGen > 0 || g0.pcieWidth > 0)}
						{@const linkText = [g0.pcieGen > 0 ? `Gen${g0.pcieGen}` : '', g0.pcieWidth > 0 ? `x${g0.pcieWidth}` : ''].filter(Boolean).join(' ')}
						<span>{linkText}</span>
					{/if}
					{#if g0 && g0.vramUsedBytes > 0n && metric !== 'vram'}
						<span>{bytes(g0.vramUsedBytes)}</span>
					{/if}
				{:else}
					<span class="muted">
						{totalSamples} samples{downsampled ? ` (plotted ${samples.length})` : ''} · hover to inspect
					</span>
				{/if}
			</div>
		</div>
	{/if}
</div>

<style>
	.telemetry-wrap {
		display: flex;
		flex-direction: column;
		gap: var(--nebu-space-2);
	}
	.toolbar {
		display: flex;
		flex-wrap: wrap;
		gap: var(--nebu-space-2);
		align-items: center;
		justify-content: space-between;
	}
	.metric-picker {
		flex: 1 1 16rem;
		min-width: 0;
	}
	.actions {
		display: flex;
		flex: 0 0 auto;
		gap: var(--nebu-space-2);
		align-items: center;
	}
	.chart-box {
		padding: 4px;
		background: var(--nebu-surface-sunken);
		border: 1px solid var(--nebu-border);
		border-radius: var(--neo-border-radius);
	}
	.chart {
		display: block;
		width: 100%;
		height: auto;
		cursor: crosshair;
		user-select: none;
	}
	.grid {
		stroke: var(--nebu-border);
		stroke-dasharray: 2 3;
		stroke-width: 1;
	}
	.axis {
		font-size: 10px;
		fill: var(--nebu-text-muted);
		font-variant-numeric: tabular-nums;
	}
	.line-primary {
		stroke: var(--nebu-steel);
		stroke-width: 1.75;
		stroke-linejoin: round;
		stroke-linecap: round;
	}
	.line-secondary {
		stroke: var(--neo-color-warning);
		stroke-width: 1.5;
		stroke-dasharray: 4 2;
		stroke-linejoin: round;
		stroke-linecap: round;
	}
	.cursor {
		stroke: var(--nebu-text-muted);
		stroke-dasharray: 2 2;
		stroke-width: 1;
	}
	.dot-primary {
		fill: var(--nebu-steel);
	}
	.dot-secondary {
		fill: var(--neo-color-warning);
	}
	.meta-bar {
		display: flex;
		flex-wrap: wrap;
		gap: var(--nebu-space-2);
		align-items: center;
		justify-content: space-between;
		font-size: var(--nebu-text-caption);
	}
	.legend {
		display: flex;
		flex-wrap: wrap;
		gap: 10px;
		align-items: center;
		color: var(--nebu-text-muted);
	}
	.key {
		display: inline-flex;
		gap: 5px;
		align-items: center;
	}
	.line-swatch {
		display: inline-block;
		width: 12px;
		height: 2px;
	}
	.line-swatch.primary {
		background: var(--nebu-steel);
	}
	.line-swatch.secondary {
		background: var(--neo-color-warning);
	}
	.phase-swatch {
		display: inline-block;
		width: 8px;
		height: 8px;
		border-radius: 2px;
		opacity: 0.7;
	}
	.readout {
		display: flex;
		flex-wrap: wrap;
		gap: 8px;
		font-variant-numeric: tabular-nums;
	}
</style>
