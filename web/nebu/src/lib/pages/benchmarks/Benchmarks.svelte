<script lang="ts">
	import { untrack } from 'svelte';
	import { goto } from '$app/navigation';
	import { page } from '$app/state';
	import { NeoButton } from '#lib/neo/buttons/index.js';
	import { NeoCheckbox } from '#lib/neo/inputs/index.js';
	import { NeoPill } from '#lib/neo/pill/index.js';
	import { isCancel, reason, rpc } from '#lib/api/transport.js';
	import { ago, enumLabel, shortId, when } from '#lib/format.js';
	import { live } from '#lib/live/events.svelte.js';
	import { BenchmarkKind, BenchmarkState, BenchmarkStateSchema, type BenchmarkRun } from '#lib/proto/nebu/v1/benchmark_pb.js';
	import { toast } from '#lib/shell/notify.svelte.js';
	import Confirm from '#lib/ui/Confirm.svelte';
	import Empty from '#lib/ui/Empty.svelte';
	import List from '#lib/ui/List.svelte';
	import ListRow from '#lib/ui/ListRow.svelte';
	import LoadMore from '#lib/ui/LoadMore.svelte';
	import SearchBox from '#lib/ui/SearchBox.svelte';
	import Skeleton from '#lib/ui/Skeleton.svelte';
	import StateWord from '#lib/ui/StateWord.svelte';
	import Segmented from '#lib/ui/fields/Segmented.svelte';
	import Card from '#lib/ui/layout/Card.svelte';
	import PageHeader from '#lib/ui/layout/PageHeader.svelte';
	import Sheet from '#lib/ui/layout/Sheet.svelte';
	import Toolbar from '#lib/ui/layout/Toolbar.svelte';
	import { clockTick } from '#lib/ui/clock.svelte.js';
	import { benchmarkLamp, benchmarkShape } from '#lib/ui/status.js';
	import { serveTabs } from '#lib/pages/serve/tabs.js';
	import BenchCompare from '#lib/pages/benchmarks/BenchCompare.svelte';
	import BenchDetail from '#lib/pages/benchmarks/BenchDetail.svelte';
	import BenchLauncher from '#lib/pages/benchmarks/BenchLauncher.svelte';
	import { formatMsPerTok, formatTps, kindLabel, runTargetLabel } from '#lib/pages/benchmarks/benchmarks.js';
	import GaugeIcon from 'phosphor-svelte/lib/GaugeIcon';
	import PlayIcon from 'phosphor-svelte/lib/PlayIcon';
	import ScalesIcon from 'phosphor-svelte/lib/ScalesIcon';

	const pageSize = 50;

	let kind = $state<BenchmarkKind>(BenchmarkKind.UNSPECIFIED);
	let query = $state('');
	let runs = $state<BenchmarkRun[]>([]);
	let nextCursor = $state('');
	let loading = $state(false);
	let settled = $state(false);
	let listError = $state('');
	let launcherOpen = $state(false);

	// Up to two run IDs checked for A/B comparison: [baselineId, candidateId]
	let compareIds = $state<string[]>(
		untrack(() => {
			const a = page.url.searchParams.get('baseline') ?? '';
			const b = page.url.searchParams.get('candidate') ?? '';
			return a && b ? [a, b] : [];
		})
	);

	const selectedId = $derived(page.url.searchParams.get('run') ?? '');
	const compareBaseline = $derived(page.url.searchParams.get('baseline') ?? '');
	const compareCandidate = $derived(page.url.searchParams.get('candidate') ?? '');
	const compareOpen = $derived(compareBaseline !== '' && compareCandidate !== '');
	const panelOpen = $derived(compareOpen || selectedId !== '');

	let abort: AbortController | undefined;

	async function fetchPage(cursor: string, append: boolean) {
		abort?.abort();
		const ac = new AbortController();
		abort = ac;
		loading = true;
		try {
			const res = await rpc.benchmarks.listBenchmarks(
				{
					kind,
					query: query.trim(),
					cursor,
					limit: append ? pageSize : Math.max(runs.length, pageSize)
				},
				{ signal: ac.signal }
			);
			if (ac.signal.aborted) return;
			runs = append ? [...runs, ...res.benchmarks] : res.benchmarks;
			nextCursor = res.nextCursor;
			listError = '';
		} catch (err) {
			if (isCancel(err) || ac.signal.aborted) return;
			listError = reason(err);
		} finally {
			if (!ac.signal.aborted) {
				loading = false;
				settled = true;
			}
		}
	}

	// Reloads when filters or live benchmark events change
	$effect(() => {
		void kind;
		void query;
		void live.benchmarksVersion;
		void live.snapshotVersion;
		const delay = untrack(() => (settled ? 200 : 0));
		const timer = setTimeout(() => void fetchPage('', false), delay);
		return () => {
			clearTimeout(timer);
			abort?.abort();
		};
	});

	function openRun(id: string) {
		void goto(`/benchmarks?run=${encodeURIComponent(id)}`);
	}

	function openCompare(a: string, b: string) {
		compareIds = [a, b];
		void goto(`/benchmarks?baseline=${encodeURIComponent(a)}&candidate=${encodeURIComponent(b)}`);
	}

	function swapCompare() {
		if (!compareOpen) return;
		openCompare(compareCandidate, compareBaseline);
	}

	function closePanel() {
		void goto('/benchmarks');
	}

	function toggleCompare(id: string) {
		if (compareIds.includes(id)) {
			compareIds = compareIds.filter((x) => x !== id);
			return;
		}
		if (compareIds.length < 2) {
			compareIds = [...compareIds, id];
		} else {
			// Replace candidate with newly selected run so switching B is one click
			compareIds = [compareIds[0]!, id];
		}
	}

	function startCompareFrom(id: string) {
		if (!compareIds.includes(id)) {
			compareIds = compareIds.length >= 2 ? [id, compareIds[1]!] : [id, ...compareIds];
		}
		if (compareIds.length === 2) {
			openCompare(compareIds[0]!, compareIds[1]!);
		} else {
			toast.info('Pick one more benchmark run to compare');
		}
	}

	async function deleteRun(run: BenchmarkRun) {
		try {
			await rpc.benchmarks.deleteBenchmark({ id: run.id });
			toast.success(`Deleted ${run.name || shortId(run.id)}`);
			onDeleted(run.id);
		} catch (err) {
			toast.error('Delete failed', reason(err));
		}
	}

	function onDeleted(id: string) {
		runs = runs.filter((r) => r.id !== id);
		compareIds = compareIds.filter((x) => x !== id);
		if (selectedId === id || compareBaseline === id || compareCandidate === id) {
			closePanel();
		}
	}

	function decodeCell(r: BenchmarkRun): { value: string; tip?: string } {
		const dec = r.summary?.decodeTokensPerSecond;
		if (dec && dec > 0) {
			const mpt = formatMsPerTok(r.summary?.msPerToken, dec);
			return { value: formatTps(dec), tip: mpt || undefined };
		}
		if (r.state === BenchmarkState.RUNNING) return { value: 'running' };
		if (r.state === BenchmarkState.FAILED) return { value: 'failed', tip: r.error || undefined };
		if (r.state === BenchmarkState.CANCELLED) return { value: 'cancelled' };
		return { value: '—' };
	}

	function compareBadge(id: string): string {
		const i = compareIds.indexOf(id);
		return i === 0 ? 'A' : i === 1 ? 'B' : '';
	}
</script>

{#snippet toolbar()}
	<Toolbar>
		<Segmented
			bind:value={kind}
			aria="Benchmark kind"
			options={[
				{ value: BenchmarkKind.UNSPECIFIED, label: 'All' },
				{ value: BenchmarkKind.ONLINE, label: 'Online' },
				{ value: BenchmarkKind.OFFLINE, label: 'Offline' }
			]}
		/>
		<SearchBox bind:value={query} label="Search runs" width="16rem" />
		{#if compareIds.length > 0}
			<span class="compare-bar">
				{#if compareIds.length === 2}
					<NeoButton elevation={2} color="primary" onclick={() => openCompare(compareIds[0]!, compareIds[1]!)}>
						{#snippet icon()}<ScalesIcon size={16} />{/snippet}
						Compare A/B
					</NeoButton>
				{:else}
					<span class="caption">1 selected — pick 1 more to compare</span>
				{/if}
				<NeoButton text onclick={() => (compareIds = [])}>Clear</NeoButton>
			</span>
		{/if}
		<span class="push">
			<NeoButton class="primary" elevation={2} onclick={() => (launcherOpen = true)}>
				{#snippet icon()}<PlayIcon size={16} />{/snippet}
				New benchmark
			</NeoButton>
		</span>
	</Toolbar>
{/snippet}

{#snippet list()}
	<Card flush>
		{#snippet tools()}{@render toolbar()}{/snippet}
		{#if !settled}
			<Skeleton rows={5} leading="24px" primary="24ch" secondary="28ch" facts={3} menu={false} />
		{:else if listError && runs.length === 0}
			<Empty text="Could not load benchmarks" hint={listError} action="Retry" onclick={() => void fetchPage('', false)} />
		{:else if runs.length === 0}
			{#if query.trim() !== '' || kind !== BenchmarkKind.UNSPECIFIED}
				<Empty
					icon={GaugeIcon}
					text="No matching benchmarks"
					action="Clear filters"
					onclick={() => {
						kind = BenchmarkKind.UNSPECIFIED;
						query = '';
					}}
				/>
			{:else}
				<Empty
					icon={GaugeIcon}
					text="No benchmarks yet"
					hint="Run an online prompt suite against a served model or an offline llama-bench parameter sweep."
					action="New benchmark"
					primary
					onclick={() => (launcherOpen = true)}
				/>
			{/if}
		{:else}
			<List head={{ primary: 'Run', secondary: 'Target', facts: ['Decode', 'Prompt', 'When'] }}>
				{#each runs as r (r.id)}
					{@const slotMark = compareBadge(r.id)}
					<ListRow
						lamp={benchmarkLamp(r.state)}
						shape={benchmarkShape(r.state)}
						primary={r.name || shortId(r.id)}
						primaryTip={[r.id, enumLabel(BenchmarkStateSchema, r.state), r.error].filter(Boolean).join('\n')}
						secondary={panelOpen ? undefined : runTargetLabel(r, live)}
						secondaryWidth="28ch"
						facts={[
							decodeCell(r),
							{ value: formatTps(r.summary?.promptTokensPerSecond) || '' },
							{ value: ago(r.createdAt, clockTick.now), tip: when(r.createdAt) }
						]}
						selected={selectedId === r.id || (compareOpen && (compareBaseline === r.id || compareCandidate === r.id))}
						onclick={() => openRun(r.id)}
					>
						{#snippet leading()}
							<span class="pick">
								<NeoCheckbox
									checked={compareIds.includes(r.id)}
									aria-label={`Select ${r.name || shortId(r.id)} for comparison`}
									onchange={() => toggleCompare(r.id)}
								/>
								{#if slotMark}
									<button type="button" class="ab" class:cand={slotMark === 'B'} aria-label={`Comparison slot ${slotMark}`} onclick={() => toggleCompare(r.id)}>{slotMark}</button>
								{/if}
							</span>
						{/snippet}
						{#snippet badges()}
							<StateWord label={kindLabel(r.kind)} lamp={r.kind === BenchmarkKind.ONLINE ? 'primary' : 'muted'} />
							{#each r.tags.slice(0, 2) as tag (tag)}
								<NeoPill size="small" tinted label={tag} />
							{/each}
						{/snippet}
						{#snippet action()}
							<Confirm label="Delete" question="Delete {r.name || shortId(r.id)}?" danger onconfirm={() => deleteRun(r)} />
						{/snippet}
					</ListRow>
				{/each}
			</List>
			<LoadMore next={nextCursor} {loading} onmore={() => void fetchPage(nextCursor, true)} />
		{/if}
	</Card>
{/snippet}

<PageHeader tabs={serveTabs} active="benchmarks" />

<Sheet open={panelOpen} onclose={closePanel} {list} wide>
	{#if compareOpen}
		{#key `${compareBaseline}:${compareCandidate}`}
			<BenchCompare
				baselineId={compareBaseline}
				candidateId={compareCandidate}
				onswap={swapCompare}
				onclose={closePanel}
				onselect={openRun}
			/>
		{/key}
	{:else if selectedId}
		{#key selectedId}
			<BenchDetail id={selectedId} onclose={closePanel} ondeleted={onDeleted} oncompare={startCompareFrom} />
		{/key}
	{/if}
</Sheet>

{#if launcherOpen}
	<BenchLauncher bind:open={launcherOpen} oncreated={(run) => openRun(run.id)} />
{/if}

<style>
	.compare-bar {
		display: inline-flex;
		gap: var(--nebu-space-2);
		align-items: center;
	}
	.pick {
		display: inline-flex;
		gap: 4px;
		align-items: center;
	}
	.ab {
		display: inline-flex;
		align-items: center;
		justify-content: center;
		width: 16px;
		height: 16px;
		padding: 0;
		font-family: inherit;
		font-size: 10px;
		font-weight: 500;
		color: var(--nebu-text-muted);
		cursor: pointer;
		background: var(--nebu-surface-sunken);
		border: 1px solid var(--nebu-border-strong);
		border-radius: 3px;
	}
	.ab.cand {
		color: var(--neo-color-primary);
		border-color: var(--neo-color-primary);
	}
</style>
