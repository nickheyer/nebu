<script lang="ts">
	import { NeoButton } from '#lib/neo/buttons/index.js';
	import { NeoPill } from '#lib/neo/pill/index.js';
	import { isCancel, reason, rpc } from '#lib/api/transport.js';
	import { ms, pct, shortId, when } from '#lib/format.js';
	import { live } from '#lib/live/events.svelte.js';
	import { BenchmarkExportFormat, type BenchmarkComparison, type BenchmarkRun } from '#lib/proto/nebu/v1/benchmark_pb.js';
	import { toast } from '#lib/shell/notify.svelte.js';
	import Collapse from '#lib/ui/Collapse.svelte';
	import Empty from '#lib/ui/Empty.svelte';
	import Facts, { type FactItem } from '#lib/ui/Facts.svelte';
	import List from '#lib/ui/List.svelte';
	import ListRow from '#lib/ui/ListRow.svelte';
	import Skeleton from '#lib/ui/Skeleton.svelte';
	import StateWord from '#lib/ui/StateWord.svelte';
	import FieldRow from '#lib/ui/fields/FieldRow.svelte';
	import Text from '#lib/ui/fields/Text.svelte';
	import { fieldTip } from '#lib/ui/fields/tip.js';
	import PanelHeader from '#lib/ui/layout/PanelHeader.svelte';
	import Section from '#lib/ui/layout/Section.svelte';
	import Stack from '#lib/ui/layout/Stack.svelte';
	import type { Lamp } from '#lib/ui/status.js';
	import { installLabel } from '#lib/pages/serve/serve.js';
	import {
		downloadBenchmarkExport,
		formatMsPerTok,
		formatSignedBytes,
		formatSignedMsPerTok,
		formatSpeedup,
		formatSpeedupPct,
		formatTps,
		kindLabel,
		parseKeyValueMap,
		summarizeAffinity
	} from '#lib/pages/benchmarks/benchmarks.js';
	import ArrowsLeftRightIcon from 'phosphor-svelte/lib/ArrowsLeftRightIcon';
	import DownloadSimpleIcon from 'phosphor-svelte/lib/DownloadSimpleIcon';
	import FileTextIcon from 'phosphor-svelte/lib/FileTextIcon';

	let {
		baselineId,
		candidateId,
		onswap,
		onclose,
		onselect
	}: {
		baselineId: string;
		candidateId: string;
		onswap: () => void;
		onclose: () => void;
		onselect?: (id: string) => void;
	} = $props();

	let comparison = $state<BenchmarkComparison | undefined>(undefined);
	let loading = $state(true);
	let error = $state('');
	let exporting = $state(false);
	let matchDimsCsv = $state('');
	let ignoreParamsCsv = $state('');
	let baseFilterText = $state('');
	let candFilterText = $state('');
	let debouncedMatchDimsCsv = $state('');
	let debouncedIgnoreParamsCsv = $state('');
	let debouncedBaseFilterText = $state('');
	let debouncedCandFilterText = $state('');

	$effect(() => {
		const md = matchDimsCsv;
		const ig = ignoreParamsCsv;
		const bf = baseFilterText;
		const cf = candFilterText;
		const timer = setTimeout(() => {
			debouncedMatchDimsCsv = md;
			debouncedIgnoreParamsCsv = ig;
			debouncedBaseFilterText = bf;
			debouncedCandFilterText = cf;
		}, 250);
		return () => clearTimeout(timer);
	});

	function parseCsvList(raw: string): string[] {
		return raw
			.split(/[\s,]+/)
			.map((s) => s.trim())
			.filter(Boolean);
	}

	async function exportComparison(format: BenchmarkExportFormat) {
		if (exporting) return;
		exporting = true;
		try {
			const filename = await downloadBenchmarkExport(baselineId, format, candidateId);
			toast.success(`Exported ${filename}`);
		} catch (err) {
			toast.error('Export failed', reason(err));
		} finally {
			exporting = false;
		}
	}

	$effect(() => {
		const a = baselineId;
		const b = candidateId;
		const matchDimensions = parseCsvList(debouncedMatchDimsCsv);
		const ignoreParams = parseCsvList(debouncedIgnoreParamsCsv);
		const baselineFilter = parseKeyValueMap(debouncedBaseFilterText);
		const candidateFilter = parseKeyValueMap(debouncedCandFilterText);
		void live.benchmarksVersion;
		const abort = new AbortController();
		loading = true;
		error = '';
		rpc.benchmarks
			.compareBenchmarks(
				{
					baselineId: a,
					candidateId: b,
					matchDimensions,
					ignoreParams,
					baselineFilter,
					candidateFilter
				},
				{ signal: abort.signal }
			)
			.then((res) => {
				if (abort.signal.aborted) return;
				comparison = res.comparison;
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

	function speedupLamp(ratio: number): Lamp | undefined {
		if (!ratio || ratio <= 0) return undefined;
		if (ratio >= 1.02) return 'success';
		if (ratio <= 0.98) return 'error';
		return undefined;
	}

	function latencyDeltaLamp(delta: number): Lamp | undefined {
		if (delta <= -0.05) return 'success';
		if (delta >= 0.05) return 'error';
		return undefined;
	}

	function installDesc(run: BenchmarkRun | undefined): string {
		if (!run) return '—';
		const inst = run.installId ? live.installs.get(run.installId) : undefined;
		const label = inst ? installLabel(inst) : run.installId;
		return [label, run.buildCommit ? run.buildCommit.slice(0, 10) : ''].filter(Boolean).join(' · ') || '—';
	}

	const headline = $derived.by((): FactItem[] => {
		const cmp = comparison;
		if (!cmp) return [];
		const conclusive = cmp.comparable && !cmp.inconclusive;
		const caveat = !cmp.comparable ? 'not comparable' : cmp.inconclusive ? 'inconclusive' : '';
		const withCaveat = (baseNote: string) => (caveat ? `${baseNote} · ${caveat}` : baseNote);
		const out: FactItem[] = [];
		if (cmp.decodeSpeedup > 0) {
			out.push({
				id: 'decode-speedup',
				label: 'Decode speedup',
				value: formatSpeedup(cmp.decodeSpeedup),
				note: withCaveat(formatSpeedupPct(cmp.decodeSpeedup)),
				lamp: conclusive ? speedupLamp(cmp.decodeSpeedup) : 'muted'
			});
		}
		if (cmp.msPerTokenDelta !== 0) {
			out.push({
				id: 'ms-delta',
				label: 'ms/token delta',
				value: formatSignedMsPerTok(cmp.msPerTokenDelta),
				note: withCaveat(cmp.msPerTokenDelta < 0 ? 'lower latency' : 'higher latency'),
				lamp: conclusive ? latencyDeltaLamp(cmp.msPerTokenDelta) : 'muted'
			});
		}
		if (cmp.promptSpeedup > 0) {
			out.push({
				id: 'prompt-speedup',
				label: 'Prompt speedup',
				value: formatSpeedup(cmp.promptSpeedup),
				note: withCaveat(formatSpeedupPct(cmp.promptSpeedup)),
				lamp: conclusive ? speedupLamp(cmp.promptSpeedup) : 'muted'
			});
		}
		if (cmp.deviceVramDeltaBytes !== 0n) {
			out.push({
				id: 'vram-delta',
				label: 'VRAM delta',
				value: formatSignedBytes(cmp.deviceVramDeltaBytes),
				note: withCaveat(cmp.deviceVramDeltaBytes < 0n ? 'less VRAM' : 'more VRAM'),
				lamp: conclusive ? (cmp.deviceVramDeltaBytes < 0n ? 'success' : 'warning') : 'muted'
			});
		}
		return out;
	});

	type SettingRow = { label: string; baseline: string; candidate: string; mono?: boolean };

	const settingDiffs = $derived.by((): SettingRow[] => {
		const cmp = comparison;
		if (!cmp) return [];
		const rows: SettingRow[] = [];
		if (cmp.installChanged) {
			rows.push({
				label: 'install / commit',
				baseline: installDesc(cmp.baseline),
				candidate: installDesc(cmp.candidate),
				mono: true
			});
		}
		if (cmp.affinityChanged) {
			rows.push({
				label: 'affinity',
				baseline: summarizeAffinity(cmp.baseline?.affinity),
				candidate: summarizeAffinity(cmp.candidate?.affinity),
				mono: true
			});
		}
		for (const d of cmp.paramDiffs) {
			rows.push({
				label: d.key,
				baseline: d.baseline || '—',
				candidate: d.candidate || '—',
				mono: true
			});
		}
		return rows;
	});

	const hasTtft = $derived((comparison?.trials ?? []).some((t) => t.baselineTtftMs > 0 || t.candidateTtftMs > 0));
	const hasAcceptance = $derived((comparison?.trials ?? []).some((t) => t.baselineAcceptance > 0 || t.candidateAcceptance > 0));
	const hasTrialVram = $derived((comparison?.trials ?? []).some((t) => t.baselineVramBytes > 0n || t.candidateVramBytes > 0n));
</script>

<PanelHeader title="Compare benchmarks" subtitle="Baseline (A) vs candidate (B)" {onclose}>
	{#snippet tools()}
		<NeoButton text disabled={exporting} onclick={() => exportComparison(BenchmarkExportFormat.JSON)}>
			{#snippet icon()}<FileTextIcon size={16} />{/snippet}
			JSON
		</NeoButton>
		<NeoButton text disabled={exporting} onclick={() => exportComparison(BenchmarkExportFormat.ZIP)}>
			{#snippet icon()}<DownloadSimpleIcon size={16} />{/snippet}
			ZIP
		</NeoButton>
		<NeoButton elevation={2} onclick={onswap}>
			{#snippet icon()}<ArrowsLeftRightIcon size={16} />{/snippet}
			Swap A/B
		</NeoButton>
	{/snippet}
</PanelHeader>

<div class="body">
	{#if loading && !comparison}
		<Skeleton rows={6} kind="facts" />
	{:else if error && !comparison}
		<Empty text="Comparison failed" hint={error} action="Close" onclick={onclose} />
	{:else if comparison}
		<Stack gap={24}>
			<div class="pair">
				<button type="button" class="run-box" onclick={() => comparison?.baseline && onselect?.(comparison.baseline.id)}>
					<span class="run-head">
						<StateWord label="Baseline A" lamp="muted" />
						<span class="caption">{comparison.baseline ? kindLabel(comparison.baseline.kind) : ''}</span>
					</span>
					<span class="run-name">{comparison.baseline?.name || shortId(baselineId)}</span>
					<span class="caption mono">{installDesc(comparison.baseline)}</span>
					{#if comparison.baseline?.createdAt}
						<span class="caption">{when(comparison.baseline.createdAt)}</span>
					{/if}
				</button>
				<button type="button" class="run-box" onclick={() => comparison?.candidate && onselect?.(comparison.candidate.id)}>
					<span class="run-head">
						<StateWord label="Candidate B" lamp="primary" />
						<span class="caption">{comparison.candidate ? kindLabel(comparison.candidate.kind) : ''}</span>
					</span>
					<span class="run-name">{comparison.candidate?.name || shortId(candidateId)}</span>
					<span class="caption mono">{installDesc(comparison.candidate)}</span>
					{#if comparison.candidate?.createdAt}
						<span class="caption">{when(comparison.candidate.createdAt)}</span>
					{/if}
				</button>
			</div>

			{#if headline.length}
				<Facts items={headline} size="section" />
			{/if}

			{#if !comparison.comparable || comparison.inconclusive || comparison.compatibilityWarnings.length || comparison.reliabilityWarnings.length}
				<Section title="Comparability & statistical reliability" level={3}>
					<Stack gap={8}>
						<div class="status-pills">
							<NeoPill size="small" tinted={comparison.comparable} label={comparison.comparable ? `${comparison.matchedTrialCount} matched trial(s)` : 'not comparable'} />
							{#if comparison.matchedDimensions.length}
								<NeoPill size="small" label={`dims: ${comparison.matchedDimensions.join(', ')}`} />
							{/if}
							{#if comparison.inconclusive}
								<NeoPill size="small" label="inconclusive" />
							{/if}
						</div>
						{#if comparison.compatibilityWarnings.length || comparison.reliabilityWarnings.length}
							<List>
								{#each comparison.compatibilityWarnings as w, i (`cw:${i}:${w}`)}
									<ListRow lamp="warning" primary={w} secondary="compatibility" primaryKind="message" />
								{/each}
								{#each comparison.reliabilityWarnings as rw, i (`rw:${i}:${rw.code}`)}
									<ListRow
										lamp={rw.severity === 'critical' ? 'error' : 'warning'}
										primary={rw.message}
										secondary={`${rw.code}${rw.metric ? ` · ${rw.metric}` : ''}`}
										primaryKind="message"
									/>
								{/each}
							</List>
						{/if}
					</Stack>
				</Section>
			{/if}

			<Collapse label="Match dimensions & trial filters" quiet indent={false}>
				<div class="filter-fields">
					<FieldRow>
						<Text bind:value={matchDimsCsv} label="Match dimensions" info={fieldTip('match_dimensions', 'Comma-separated parameters used to pair trials')} placeholder="ubatch, load_mode" mono />
						<Text bind:value={ignoreParamsCsv} label="Ignore params" info={fieldTip('ignore_params', 'Comma-separated parameters ignored when pairing trials')} placeholder="threads" mono />
					</FieldRow>
					<FieldRow>
						<Text bind:value={baseFilterText} label="Baseline filter" info={fieldTip('baseline_filter', 'Filter baseline trials by key=value pairs')} placeholder="ubatch=512" mono />
						<Text bind:value={candFilterText} label="Candidate filter" info={fieldTip('candidate_filter', 'Filter candidate trials by key=value pairs')} placeholder="ubatch=512" mono />
					</FieldRow>
				</div>
			</Collapse>

			<Section title="Setting differences" level={3}>
				{#if settingDiffs.length}
					<div class="table-wrap">
						<table class="cmp-table">
							<thead>
								<tr>
									<th>Setting</th>
									<th>Baseline (A)</th>
									<th>Candidate (B)</th>
								</tr>
							</thead>
							<tbody>
								{#each settingDiffs as row (row.label)}
									<tr>
										<td class="mono">{row.label}</td>
										<td class:mono={row.mono} class="muted">{row.baseline}</td>
										<td class:mono={row.mono}>{row.candidate}</td>
									</tr>
								{/each}
							</tbody>
						</table>
					</div>
				{:else}
					<p class="secondary">No differences in install, affinity, or effective parameters.</p>
				{/if}
			</Section>

			<Section title="Per-trial comparison" level={3}>
				{#if comparison.trials.length}
					<div class="table-wrap">
						<table class="cmp-table">
							<thead>
								<tr>
									<th>Trial</th>
									<th class="numcol">Decode A → B</th>
									<th class="numcol">Speedup</th>
									<th class="numcol">ms/tok Δ</th>
									<th class="numcol">Prompt A → B</th>
									{#if hasTtft}<th class="numcol">TTFT A → B</th>{/if}
									{#if hasTrialVram}<th class="numcol">VRAM Δ</th>{/if}
									{#if hasAcceptance}<th class="numcol">Accept A → B</th>{/if}
									<th class="numcol">Sig</th>
								</tr>
							</thead>
							<tbody>
								{#each comparison.trials as tr, idx (`${tr.name}:${idx}`)}
									{@const rowConclusive = tr.statisticallySignificant && !tr.overlappingDistributions}
									{@const decLamp = rowConclusive ? speedupLamp(tr.decodeSpeedup) : undefined}
									{@const latLamp = rowConclusive ? latencyDeltaLamp(tr.msPerTokenDelta) : undefined}
									<tr>
										<td class="trial-name">{tr.name}</td>
										<td class="numcol">
											{#if tr.baselineDecodeTps > 0 || tr.candidateDecodeTps > 0}
												<span class="muted">{formatTps(tr.baselineDecodeTps) || '—'}</span> → {formatTps(tr.candidateDecodeTps) || '—'}
											{:else}
												—
											{/if}
										</td>
										<td class="numcol" class:success-text={decLamp === 'success'} class:error-text={decLamp === 'error'}>
											{#if tr.decodeSpeedup > 0}
												{formatSpeedup(tr.decodeSpeedup)}
												<span class="caption">{formatSpeedupPct(tr.decodeSpeedup)}</span>
											{:else}
												—
											{/if}
										</td>
										<td
											class="numcol"
											class:success-text={latLamp === 'success'}
											class:error-text={latLamp === 'error'}
											title={`${formatMsPerTok(tr.baselineMsPerToken)} → ${formatMsPerTok(tr.candidateMsPerToken)}`}
										>
											{#if tr.baselineMsPerToken > 0 && tr.candidateMsPerToken > 0}
												{formatSignedMsPerTok(tr.msPerTokenDelta)}
											{:else}
												—
											{/if}
										</td>
										<td class="numcol">
											{#if tr.baselinePromptTps > 0 || tr.candidatePromptTps > 0}
												<span class="muted">{formatTps(tr.baselinePromptTps) || '—'}</span> → {formatTps(tr.candidatePromptTps) || '—'}
												{#if tr.promptSpeedup > 0}
													<span class="caption">({formatSpeedup(tr.promptSpeedup)})</span>
												{/if}
											{:else}
												—
											{/if}
										</td>
										{#if hasTtft}
											<td class="numcol">
												{#if tr.baselineTtftMs > 0 || tr.candidateTtftMs > 0}
													<span class="muted">{tr.baselineTtftMs > 0 ? ms(tr.baselineTtftMs) : '—'}</span> → {tr.candidateTtftMs > 0 ? ms(tr.candidateTtftMs) : '—'}
												{:else}
													—
												{/if}
											</td>
										{/if}
										{#if hasTrialVram}
											<td class="numcol">
												{#if tr.baselineVramBytes > 0n && tr.candidateVramBytes > 0n}
													{formatSignedBytes(tr.vramDeltaBytes)}
												{:else}
													—
												{/if}
											</td>
										{/if}
										{#if hasAcceptance}
											<td class="numcol">
												{#if tr.baselineAcceptance > 0 || tr.candidateAcceptance > 0}
													<span class="muted">{tr.baselineAcceptance > 0 ? pct(tr.baselineAcceptance * 100, 1) : '—'}</span> → {tr.candidateAcceptance > 0 ? pct(tr.candidateAcceptance * 100, 1) : '—'}
												{:else}
													—
												{/if}
											</td>
										{/if}
										<td class="numcol" title={tr.reliabilityWarnings.map((w) => w.message).join(' | ') || undefined}>
											{#if tr.statisticallySignificant}
												<span class="success-text mono">p={tr.pValue.toFixed(3)}</span>
											{:else if tr.overlappingDistributions}
												<span class="warning-text mono">overlap</span>
											{:else if tr.reliabilityWarnings.length}
												<span class="muted">low N</span>
											{:else}
												—
											{/if}
										</td>
									</tr>
								{/each}
							</tbody>
						</table>
					</div>
				{:else}
					<Empty text="No matching trials" hint="The baseline and candidate runs do not share comparable trials under the current match dimensions and filters." />
				{/if}
			</Section>
		</Stack>
	{/if}
</div>

<style>
	.body {
		margin-top: var(--nebu-space-4);
	}
	.pair {
		display: grid;
		grid-template-columns: repeat(2, minmax(0, 1fr));
		gap: var(--nebu-space-3);
	}
	@media (max-width: 600px) {
		.pair {
			grid-template-columns: minmax(0, 1fr);
		}
	}
	.run-box {
		display: flex;
		flex-direction: column;
		gap: 4px;
		min-width: 0;
		padding: var(--nebu-space-3);
		font: inherit;
		color: inherit;
		text-align: left;
		cursor: pointer;
		background: var(--nebu-surface-sunken);
		border: 1px solid var(--nebu-border);
		border-radius: var(--neo-border-radius);
		transition: border-color var(--nebu-fast) var(--nebu-ease);
	}
	.run-box:hover {
		border-color: var(--neo-color-primary);
	}
	.run-head {
		display: flex;
		gap: var(--nebu-space-2);
		align-items: center;
		justify-content: space-between;
	}
	.run-name {
		font-weight: 500;
		overflow: hidden;
		text-overflow: ellipsis;
		white-space: nowrap;
	}
	.table-wrap {
		overflow-x: auto;
		border: 1px solid var(--nebu-border);
		border-radius: var(--neo-border-radius);
	}
	.cmp-table {
		width: 100%;
		border-collapse: collapse;
		font-size: var(--nebu-text-secondary);
		font-variant-numeric: tabular-nums;
	}
	.cmp-table th,
	.cmp-table td {
		padding: 6px 10px;
		text-align: left;
		border-bottom: 1px solid var(--nebu-border);
		vertical-align: top;
	}
	.cmp-table th {
		font-size: var(--nebu-text-caption);
		font-weight: 500;
		color: var(--nebu-text-muted);
		background: var(--nebu-surface-sunken);
		white-space: nowrap;
	}
	.cmp-table tbody tr:last-child td {
		border-bottom: 0;
	}
	.numcol {
		text-align: right;
		white-space: nowrap;
	}
	.trial-name {
		font-weight: 500;
		min-width: 10rem;
	}
	.status-pills {
		display: flex;
		flex-wrap: wrap;
		gap: 6px;
		align-items: center;
	}
	.filter-fields {
		display: flex;
		flex-direction: column;
		gap: var(--nebu-space-3);
		padding-top: var(--nebu-space-2);
	}
	.filter-fields > :global(* + *) {
		padding-top: var(--nebu-space-3);
		border-top: 1px solid color-mix(in srgb, var(--nebu-border) 42%, transparent);
	}
</style>
