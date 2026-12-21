import { bytes, enumLabel, thin } from '#lib/format.js';
import type { Live } from '#lib/live/events.svelte.js';
import { CpuPolicy, CpuPolicySchema, MemoryPolicy, MemoryPolicySchema, type Affinity } from '#lib/proto/nebu/v1/affinity_pb.js';
import { BenchmarkExportFormat, BenchmarkKind, type BenchmarkProfileCounter, type BenchmarkRun } from '#lib/proto/nebu/v1/benchmark_pb.js';
import { rpc } from '#lib/api/transport.js';
import { modelPhrase } from '#lib/pages/serve/serve.js';

export function kindLabel(kind: BenchmarkKind): string {
	switch (kind) {
		case BenchmarkKind.ONLINE:
			return 'Online';
		case BenchmarkKind.OFFLINE:
			return 'Offline';
		default:
			return 'Unknown';
	}
}

export function formatTps(n: number | undefined): string {
	if (!n || n <= 0) return '';
	return `${n >= 100 ? n.toFixed(1) : n.toFixed(2)}${thin}tok/s`;
}

export function formatMsPerTok(n: number | undefined, decodeTps?: number): string {
	const v = n && n > 0 ? n : decodeTps && decodeTps > 0 ? 1000 / decodeTps : 0;
	if (v <= 0) return '';
	return `${v >= 100 ? v.toFixed(1) : v.toFixed(2)}${thin}ms/tok`;
}

export function formatSpeedup(ratio: number | undefined): string {
	if (!ratio || ratio <= 0) return '';
	return `${ratio.toFixed(2)}x`;
}

export function formatSpeedupPct(ratio: number | undefined): string {
	if (!ratio || ratio <= 0) return '';
	const delta = (ratio - 1) * 100;
	return `${delta >= 0 ? '+' : ''}${delta.toFixed(1)}%`;
}

export function formatSignedMsPerTok(delta: number): string {
	if (!Number.isFinite(delta) || delta === 0) return `0.00${thin}ms/tok`;
	const sign = delta > 0 ? '+' : '-';
	const abs = Math.abs(delta);
	return `${sign}${abs >= 100 ? abs.toFixed(1) : abs.toFixed(2)}${thin}ms/tok`;
}

export function formatSignedBytes(delta: bigint): string {
	if (delta === 0n) return `0${thin}B`;
	const sign = delta > 0n ? '+' : '-';
	const abs = delta < 0n ? -delta : delta;
	return `${sign}${bytes(abs)}`;
}

// Formats ascending integer IDs as compact ranges such as 0-3,5
export function formatRanges(ids: number[]): string {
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

// Parses a comma- or space-separated list of non-negative integers for sweep grids
export function parseUintList(raw: string): { values: number[]; error?: string } {
	const trimmed = raw.trim();
	if (!trimmed) return { values: [] };
	const values: number[] = [];
	for (const token of trimmed.split(/[\s,]+/)) {
		if (!token) continue;
		if (!/^\d+$/.test(token)) {
			return { values: [], error: `Invalid number: ${token}` };
		}
		const n = Number(token);
		if (!Number.isSafeInteger(n) || n > 0xffffffff) {
			return { values: [], error: `Out of range: ${token}` };
		}
		values.push(n);
	}
	return { values };
}

// Extracts device VRAM usage from hardware peak or recorded device.* measurements
export function peakVramBytes(run: BenchmarkRun | undefined): bigint {
	if (!run) return 0n;
	if (run.hardware && run.hardware.gpuVramPeakBytes > 0n) {
		return run.hardware.gpuVramPeakBytes;
	}
	let sum = 0n;
	for (const m of run.measurements) {
		if (m.key === 'device.used' && m.bytes > 0n) return m.bytes;
		if (!m.key.startsWith('device.')) continue;
		if (m.key === 'device.total' || m.key === 'device.free' || m.key === 'device.unaccounted' || m.key === 'device.failed') continue;
		if (m.bytes > 0n) sum += m.bytes;
	}
	return sum;
}

export function formatCv(cv: number | undefined): string {
	if (!cv || !Number.isFinite(cv) || cv <= 0) return '';
	return `${(cv * 100).toFixed(2)}%`;
}

export function formatEnergy(jPerTok: number | undefined): string {
	if (!jPerTok || !Number.isFinite(jPerTok) || jPerTok <= 0) return '';
	return `${jPerTok >= 100 ? jPerTok.toFixed(1) : jPerTok.toFixed(2)}${thin}J/tok`;
}

export function formatElapsedMs(msVal: bigint | number | undefined): string {
	const totalMs = typeof msVal === 'bigint' ? Number(msVal) : (msVal ?? 0);
	if (!Number.isFinite(totalMs) || totalMs <= 0) return '0s';
	if (totalMs < 1000) return `${Math.round(totalMs)}${thin}ms`;
	const secs = totalMs / 1000;
	if (secs < 60) return `${secs.toFixed(1)}s`;
	const mins = Math.floor(secs / 60);
	const remSecs = Math.round(secs % 60);
	if (mins < 60) return `${mins}m ${remSecs}s`;
	const hrs = Math.floor(mins / 60);
	const remMins = mins % 60;
	return `${hrs}h ${remMins}m`;
}

export function formatSamplesList(samples: number[]): string {
	if (!samples.length) return '';
	return samples.map((v) => (v >= 100 ? v.toFixed(1) : v.toFixed(2))).join(', ');
}

// Human-readable target label for a benchmark run
export function runTargetLabel(run: BenchmarkRun, live: Live): string {
	const slotName = run.provenance?.slotName || (run.slotId ? live.slots.get(run.slotId)?.name : undefined);
	const instName = run.instanceId ? live.instances.get(run.instanceId)?.name : undefined;
	const model = modelPhrase(run);
	const target = run.online?.target || '';
	const parts = [slotName ? `slot ${slotName}` : instName || target, model].filter(Boolean);
	if (parts.length === 2 && parts[0] === parts[1]) return parts[0]!;
	return parts.join(' · ') || run.runtimeId || '';
}

export function summarizeAffinity(aff: Affinity | undefined): string {
	if (!aff) return 'default';
	const parts: string[] = [];
	if (aff.cpuPolicy !== CpuPolicy.UNSPECIFIED) parts.push(`cpu=${enumLabel(CpuPolicySchema, aff.cpuPolicy)}`);
	if (aff.memoryPolicy !== MemoryPolicy.UNSPECIFIED) parts.push(`mem=${enumLabel(MemoryPolicySchema, aff.memoryPolicy)}`);
	if (aff.numaNode) parts.push(`numa=${aff.numaNode}`);
	if (aff.cacheDomains) parts.push(`ccd=${aff.cacheDomains}`);
	if (aff.physicalCoresOnly) parts.push('physical-only');
	if (aff.strict) parts.push('strict');
	return parts.length ? parts.join(', ') : 'default';
}

export function profilerCategoryLabel(category: string): string {
	switch (category) {
		case 'metrics_delta':
			return 'Metrics delta';
		case 'profile':
			return 'Profile endpoint';
		case 'runtime_timings':
		case 'timings':
			return 'Runtime timings';
		case '':
			return 'General';
		default:
			return category.replaceAll('_', ' ');
	}
}

export function groupProfileCounters(counters: BenchmarkProfileCounter[]): { category: string; label: string; items: BenchmarkProfileCounter[] }[] {
	const preferred = ['metrics_delta', 'profile', 'runtime_timings', 'timings'];
	const map = new Map<string, BenchmarkProfileCounter[]>();
	for (const c of counters) {
		const cat = c.category || '';
		const list = map.get(cat) ?? [];
		list.push(c);
		map.set(cat, list);
	}
	const rank = (cat: string) => {
		const idx = preferred.indexOf(cat);
		return idx >= 0 ? idx : preferred.length;
	};
	return [...map.entries()]
		.sort(([a], [b]) => rank(a) - rank(b) || a.localeCompare(b))
		.map(([category, items]) => ({
			category,
			label: profilerCategoryLabel(category),
			items: [...items].sort((a, b) => a.name.localeCompare(b.name))
		}));
}

export function formatCounterValue(c: BenchmarkProfileCounter): string {
	const v = c.value;
	if (!Number.isFinite(v)) return String(v);
	const abs = Math.abs(v);
	if (Number.isInteger(v) && abs < 1e9) return v.toLocaleString();
	if (abs >= 1000) return v.toLocaleString(undefined, { maximumFractionDigits: 1 });
	if (abs >= 1) return v.toFixed(2);
	return v.toPrecision(3);
}

// Parses comma- or newline-separated key=value pairs for filter or override inputs.
export function parseKeyValueMap(raw: string): Record<string, string> {
	const out: Record<string, string> = {};
	for (const part of raw.split(/[\n,]+/)) {
		const trimmed = part.trim();
		if (!trimmed) continue;
		const eq = trimmed.indexOf('=');
		if (eq <= 0) continue;
		const k = trimmed.slice(0, eq).trim();
		const v = trimmed.slice(eq + 1).trim();
		if (k) out[k] = v;
	}
	return out;
}

// Triggers a browser download of a redacted JSON or ZIP benchmark bundle.
export async function downloadBenchmarkExport(id: string, format: BenchmarkExportFormat, compareWithId = ''): Promise<string> {
	const res = await rpc.benchmarks.exportBenchmark({
		id,
		compareWithId,
		format,
		includeTelemetry: true
	});
	const bytesCopy = new Uint8Array(res.data);
	const blob = new Blob([bytesCopy], { type: res.contentType || 'application/octet-stream' });
	const url = URL.createObjectURL(blob);
	let clicked = false;
	try {
		const a = document.createElement('a');
		a.href = url;
		a.download = res.filename || `benchmark-${id.slice(0, 12)}.${format === BenchmarkExportFormat.ZIP ? 'zip' : 'json'}`;
		document.body.appendChild(a);
		a.click();
		clicked = true;
		a.remove();
	} finally {
		if (clicked) {
			setTimeout(() => URL.revokeObjectURL(url), 60_000);
		} else {
			URL.revokeObjectURL(url);
		}
	}
	return res.filename;
}
