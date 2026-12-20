<script lang="ts">
	import { untrack } from 'svelte';
	import { timestampFromDate } from '@bufbuild/protobuf/wkt';
	import { goto } from '$app/navigation';
	import { page } from '$app/state';
	import { NeoButton } from '#lib/neo/buttons/index.js';
	import { ListQuery } from '#lib/api/list.svelte.js';
	import { isCancel, reason, rpc } from '#lib/api/transport.js';
	import { clock, ms, num, pct, tokensPerSecond, when } from '#lib/format.js';
	import { live } from '#lib/live/events.svelte.js';
	import { launchEntry } from '#lib/pages/serve/serve.js';
	import { EventKind } from '#lib/proto/nebu/v1/event_pb.js';
	import { TraceKind, type Trace } from '#lib/proto/nebu/v1/gateway_pb.js';
	import { prefs } from '#lib/state/prefs.svelte.js';
	import { viewport } from '#lib/state/viewport.svelte.js';
	import Count from '#lib/ui/Count.svelte';
	import Dialog from '#lib/ui/Dialog.svelte';
	import Empty from '#lib/ui/Empty.svelte';
	import Facts from '#lib/ui/Facts.svelte';
	import List from '#lib/ui/List.svelte';
	import ListRow from '#lib/ui/ListRow.svelte';
	import LoadMore from '#lib/ui/LoadMore.svelte';
	import Pop from '#lib/ui/Pop.svelte';
	import Skeleton from '#lib/ui/Skeleton.svelte';
	import Str from '#lib/ui/Str.svelte';
	import Tip from '#lib/ui/Tip.svelte';
	import Duration from '#lib/ui/fields/Duration.svelte';
	import MultiSelect from '#lib/ui/fields/MultiSelect.svelte';
	import Picker from '#lib/ui/fields/Picker.svelte';
	import Segmented from '#lib/ui/fields/Segmented.svelte';
	import Select from '#lib/ui/fields/Select.svelte';
	import Text from '#lib/ui/fields/Text.svelte';
	import Card from '#lib/ui/layout/Card.svelte';
	import PageHeader from '#lib/ui/layout/PageHeader.svelte';
	import Sheet from '#lib/ui/layout/Sheet.svelte';
	import Toolbar from '#lib/ui/layout/Toolbar.svelte';
	import { clockTick } from '#lib/ui/clock.svelte.js';
	import { statusClassLamp } from '#lib/ui/status.js';
	import { gatewayHeaderTabs } from '#lib/pages/gateway/tabs.js';
	import Timeline from '#lib/pages/traffic/Timeline.svelte';
	import TracePanel from '#lib/pages/traffic/TracePanel.svelte';
	import { decodeTps, draftAcceptancePct, finished, isShed, isWindow, kindWord, marks, promptTps, rangeStartDefault, stamp, started, traceKinds, ttft, windowFacts, windowMs, type Window } from '#lib/pages/traffic/traffic.js';
	import ArrowBendUpRightIcon from 'phosphor-svelte/lib/ArrowBendUpRightIcon';
	import ArrowsClockwiseIcon from 'phosphor-svelte/lib/ArrowsClockwiseIcon';
	import ClockIcon from 'phosphor-svelte/lib/ClockIcon';
	import FunnelIcon from 'phosphor-svelte/lib/FunnelIcon';
	import FunnelXIcon from 'phosphor-svelte/lib/FunnelXIcon';
	import PauseIcon from 'phosphor-svelte/lib/PauseIcon';
	import PlayIcon from 'phosphor-svelte/lib/PlayIcon';
	import PulseIcon from 'phosphor-svelte/lib/PulseIcon';
	import ShieldWarningIcon from 'phosphor-svelte/lib/ShieldWarningIcon';
	import TranslateIcon from 'phosphor-svelte/lib/TranslateIcon';

	let { traceId = '' }: { traceId?: string } = $props();

	const initial = untrack(() => page.url.searchParams);
	const urlFrom = Number(initial.get('from') ?? '');
	const urlTo = Number(initial.get('to') ?? '');
	const opened = Date.now();

	let route = $state<string | undefined>(initial.get('route') || undefined);
	let kinds = $state<TraceKind[]>([]);
	let statusClasses = $state<number[]>([]);
	let windowId = $state<Window>(isWindow(initial.get('window')) ? (initial.get('window') as Window) : isWindow(prefs.trafficWindow) ? (prefs.trafficWindow as Window) : '5m');
	let fromAgo = $state(urlFrom > 0 ? Math.max(1, Math.round((opened - urlFrom) / 1000)) : rangeStartDefault);
	let toAgo = $state(urlTo > 0 ? Math.max(0, Math.round((opened - urlTo) / 1000)) : 0);
	let anchor = $state(opened);
	let paused = $state(false);
	let frozen = $state(0);
	let pinned = $state.raw(new Map<string, Trace>());
	let nodeIds = $state<string[]>([]);
	let objectiveNames = $state<string[]>([]);
	let fairness = $state('');
	let view = $state<'list' | 'timeline'>(prefs.trafficTimeline ? 'timeline' : 'list');
	let stats = $state<Trace[]>([]);
	let statsSettled = $state(false);
	let statsError = $state('');
	// The filter row stands open on a window with room for it, a narrow one opening it as a dialog when asked
	let filtersOpen = $state(untrack(() => !viewport.mobile));

	$effect(() => {
		prefs.trafficWindow = windowId;
		prefs.trafficTimeline = view === 'timeline';
	});

	// A range is held as offsets from the moment either was last set
	$effect(() => {
		void fromAgo;
		void toAgo;
		anchor = untrack(() => Date.now());
	});

	const now = $derived(paused ? frozen : clockTick.now);
	const rangeFrom = $derived(anchor - fromAgo * 1000);
	const rangeTo = $derived(anchor - toAgo * 1000);
	const bounds = $derived(windowId === 'range' ? { from: rangeFrom, to: rangeTo } : { from: now - windowMs[windowId], to: 0 });
	// The window edge asked of the daemon, moved once a minute
	const queryFrom = $derived(windowId === 'range' ? rangeFrom : Math.floor(bounds.from / 60_000) * 60_000);
	const queryTo = $derived(windowId === 'range' ? rangeTo : 0);

	type Params = { route: string; kinds: TraceKind[]; statusClasses: number[]; from: number; to: number; nodeIds: string[]; objectives: string[]; fairness: string };
	const params = $derived<Params>({ route: route ?? '', kinds, statusClasses, from: queryFrom, to: queryTo, nodeIds, objectives: objectiveNames, fairness: fairness.trim() });

	function request(p: Params) {
		return {
			route: p.route,
			kinds: p.kinds,
			statusClasses: p.statusClasses,
			nodeIds: p.nodeIds,
			objectives: p.objectives,
			fairnessId: p.fairness,
			from: p.from ? timestampFromDate(new Date(p.from)) : undefined,
			to: p.to ? timestampFromDate(new Date(p.to)) : undefined
		};
	}

	const list = new ListQuery<Trace, Params>(
		async (p, cursor, limit, signal) => {
			const res = await rpc.gateway.listTraces({ ...request(p), cursor, limit }, { signal });
			return { items: res.traces, next: res.nextCursor };
		},
		[],
		50
	);

	let statsAbort: AbortController | undefined;
	// Every trace of the window for the facts and the timeline, without bodies
	async function loadStats(p: Params) {
		statsAbort?.abort();
		const ac = new AbortController();
		statsAbort = ac;
		try {
			const res = await rpc.gateway.listTraces({ ...request(p), limit: 0 }, { signal: ac.signal });
			if (ac.signal.aborted) return;
			stats = res.traces;
			statsError = '';
		} catch (err) {
			if (isCancel(err) || ac.signal.aborted) return;
			statsError = reason(err);
		} finally {
			if (!ac.signal.aborted) statsSettled = true;
		}
	}

	$effect(() => {
		const p = params;
		void list.load(p);
		void loadStats(p);
	});

	// Refetches both lists at most once a second while traces stream in, a paused page holding still
	$effect(() => {
		let timer: ReturnType<typeof setTimeout> | undefined;
		const stop = live.on(EventKind.TRACE, () => {
			if (paused || timer) return;
			timer = setTimeout(() => {
				timer = undefined;
				if (paused) return;
				list.refresh();
				void loadStats(untrack(() => params));
			}, 1000);
		});
		return () => {
			clearTimeout(timer);
			stop();
			statsAbort?.abort();
		};
	});

	// The query string the filters keep
	const search = $derived.by(() => {
		const q = new URLSearchParams();
		if (route) q.set('route', route);
		q.set('window', windowId);
		if (windowId === 'range') {
			q.set('from', String(Math.round(rangeFrom)));
			q.set('to', String(Math.round(rangeTo)));
		}
		return `?${q.toString()}`;
	});

	$effect(() => {
		const s = search;
		if (s !== location.search) void goto(`${location.pathname}${s}`, { replace: true, shallow: true, reset: false });
	});

	// Stream copies win over fetched ones, a paused page keeping the copies it had
	const fresh = $derived(paused ? pinned : new Map(live.traces.map((t) => [t.id, t])));
	const rows = $derived(list.items.map((t) => fresh.get(t.id) ?? t));
	const windowed = $derived(stats.map((t) => fresh.get(t.id) ?? t).filter((t) => started(t) >= bounds.from && (bounds.to === 0 || started(t) < bounds.to)));
	const done = $derived(windowed.filter((t) => finished(t) !== undefined));
	const end = $derived(bounds.to || now);
	const attainment = $derived.by(() => {
		const byObjective = new Map<string, { met: number; total: number }>();
		for (const t of done) {
			if (!t.objective) continue;
			const b = byObjective.get(t.objective) ?? { met: 0, total: 0 };
			b.total++;
			if (t.objectiveAttained) b.met++;
			byObjective.set(t.objective, b);
		}
		return [...byObjective.entries()].map(([name, b]) => ({ label: `${name} met`, value: pct((b.met / b.total) * 100) }));
	});
	const facts = $derived(windowFacts(windowed, bounds.from, end, attainment));

	// How many filters hold a value, which rides on the button that opens them
	const filterCount = $derived((route !== undefined ? 1 : 0) + [kinds, statusClasses, nodeIds, objectiveNames].filter((f) => f.length > 0).length + (fairness.trim() !== '' ? 1 : 0));
	const activeFilters = $derived(filterCount > 0);
	const nodes = $derived([...live.nodes.values()].map((n) => ({ value: n.id, label: n.name || n.id })));
	const objectives = $derived([...live.objectives.values()].map((o) => ({ value: o.name, label: o.name })));
	const kindOptions = traceKinds.map((k) => ({ value: k, label: kindWord(k) }));
	const statusOptions = [2, 3, 4, 5].map((c) => ({ value: c, label: `${c}xx` }));
	const windowOptions: { value: Window; label: string }[] = [
		{ value: '1m', label: 'Live 1m' },
		{ value: '5m', label: 'Live 5m' },
		{ value: '15m', label: 'Live 15m' },
		{ value: 'range', label: 'Range' }
	];
	const endpoints = $derived([...live.pools.values()].flatMap((p) => (p.status?.endpoints ?? []).map((e) => e.address)));
	const rangeLabel = $derived(`${stamp(rangeFrom, now)} to ${stamp(rangeTo, now)}`);

	function nodeName(id: string): string {
		return live.nodes.get(id)?.name || id;
	}

	async function fetchRoutes(query: string, cursor: string, limit: number, signal: AbortSignal) {
		const res = await rpc.gateway.listRoutes({ query, cursor, limit }, { signal });
		return { items: res.routes.map((r) => ({ value: r.name, label: r.name })), next: res.nextCursor };
	}

	function togglePause() {
		if (!paused) {
			frozen = Date.now();
			pinned = new Map(live.traces.map((t) => [t.id, t]));
		}
		paused = !paused;
	}

	function windowChanged(w: Window | undefined) {
		if (w === 'range') {
			fromAgo = Math.round(windowMs[untrack(() => (isWindow(prefs.trafficWindow) && prefs.trafficWindow !== 'range' ? prefs.trafficWindow : '5m')) as Exclude<Window, 'range'>] / 1000);
			toAgo = 0;
		}
	}

	function clearFilters() {
		route = undefined;
		kinds = [];
		statusClasses = [];
		nodeIds = [];
		objectiveNames = [];
		fairness = '';
	}

	function durationOf(t: Trace): string {
		if (isShed(t)) return 'rejected';
		const f = finished(t);
		return f === undefined ? 'running' : ms(f - started(t));
	}

	function durationTip(t: Trace): string {
		const first = ttft(t);
		const pTps = promptTps(t);
		const dTps = decodeTps(t);
		const acc = draftAcceptancePct(t);
		const lines = [
			`time to first token ${first === undefined ? 'N/A' : ms(first)}`,
			`${num(t.promptTokens)} prompt, ${num(t.completionTokens)} completion`,
			`${num(t.cachedTokens)} cached`,
			...(pTps ? [`prompt ${tokensPerSecond(pTps)}${t.promptEvalMs > 0 ? ` (${ms(t.promptEvalMs)})` : ''}`] : []),
			...(dTps ? [`decode ${tokensPerSecond(dTps)}${t.predictMs > 0 ? ` (${ms(t.predictMs)})` : ''}`] : []),
			...(acc !== undefined ? [`draft ${num(t.draftAccepted)}/${num(t.draftOffered)} (${pct(acc, 1)})`] : [])
		];
		return isShed(t) && t.error ? [t.error, ...lines].join('\n') : lines.join('\n');
	}

	function decodeFact(t: Trace): { value: string; tip?: string } {
		const dTps = decodeTps(t);
		if (!dTps) return { value: '' };
		const pTps = promptTps(t);
		const acc = draftAcceptancePct(t);
		const lines = [
			`decode ${tokensPerSecond(dTps)}${t.predictMs > 0 ? ` (${ms(t.predictMs)})` : ''}`,
			...(pTps ? [`prompt ${tokensPerSecond(pTps)}${t.promptEvalMs > 0 ? ` (${ms(t.promptEvalMs)})` : ''}`] : []),
			...(acc !== undefined ? [`draft acceptance ${pct(acc, 1)} (${num(t.draftAccepted)}/${num(t.draftOffered)})`] : [])
		];
		return { value: tokensPerSecond(dTps), tip: lines.join('\n') };
	}

	function hrefOf(id: string): string {
		return `/traffic/${encodeURIComponent(id)}${search}`;
	}

	function close() {
		void goto(`/traffic${search}`);
	}
</script>

{#snippet rangeFields()}
	<Duration bind:value={fromAgo} base="s" label="From, ago" message={fromAgo <= toAgo ? 'Start time is after end time' : undefined} />
	<Duration bind:value={toAgo} base="s" label="To, ago" info="Leave empty for now" emptyZero />
{/snippet}

<!-- Every filter sits in one row under the toolbar, which a narrow screen opens as a dialog over the list -->
{#snippet filterFields()}
	<Picker bind:value={route} fetch={fetchRoutes} label="Route" compact clearable current={route} />
	<MultiSelect bind:value={kinds} options={kindOptions} label="Kind" compact />
	<MultiSelect bind:value={statusClasses} options={statusOptions} label="Status" compact />
	{#if nodes.length > 1}<MultiSelect bind:value={nodeIds} options={nodes} label="Node" compact search={nodes.length > 8} />{/if}
	{#if objectives.length}<MultiSelect bind:value={objectiveNames} options={objectives} label="Objective" compact search={objectives.length > 8} />{/if}
	<Text bind:value={fairness} label="Fairness id" compact max={64} mono />
{/snippet}

{#snippet toolbar()}
	<Toolbar>
		<Select bind:value={windowId} options={windowOptions} label="Window" compact fit onchange={windowChanged} />
		{#if windowId === 'range'}
			<Pop placement="bottom-start" width="22rem">
				{#snippet content()}{@render rangeFields()}{/snippet}
				<NeoButton elevation={2}>{#snippet icon()}<ClockIcon size={18} />{/snippet}{rangeLabel}</NeoButton>
			</Pop>
		{/if}
		<NeoButton text aria-pressed={paused} color={paused ? 'primary' : undefined} onclick={togglePause}>
			{#snippet icon()}{#if paused}<PlayIcon size={18} />{:else}<PauseIcon size={18} />{/if}{/snippet}
			{paused ? 'Resume' : 'Pause'}
		</NeoButton>
		<NeoButton elevation={2} toggle checked={filtersOpen} color={filtersOpen || filterCount ? 'primary' : undefined} aria-expanded={filtersOpen} aria-label={filterCount ? `Filters, ${filterCount} set` : 'Filters'} onclick={() => (filtersOpen = !filtersOpen)}>
			{#snippet icon()}<FunnelIcon size={18} weight={filterCount ? 'fill' : 'regular'} />{/snippet}
			Filters{#if filterCount}<Count n={filterCount} after />{/if}
		</NeoButton>
		<span class="push"><Segmented bind:value={view} options={[{ value: 'list', label: 'List' }, { value: 'timeline', label: 'Timeline' }]} aria="View" /></span>
	</Toolbar>
{/snippet}

{#snippet head()}
	<Card>
		{#if !statsSettled}
			<Skeleton rows={1} kind="strip" />
		{:else if statsError}
			<Empty text="Could not load traffic statistics" hint={statsError} action="Retry" onclick={() => loadStats(params)} />
		{:else}
			<Facts items={facts} />
		{/if}
	</Card>
{/snippet}

{#snippet emptyList()}
	{#if activeFilters}
		<Empty icon={FunnelXIcon} text="No requests match" action="Clear filters" onclick={clearFilters} />
	{:else if windowId === 'range'}
		<Empty icon={PulseIcon} text="No requests in the range" action="Live 5m" onclick={() => (windowId = '5m')} />
	{:else if live.ready && live.routes.size === 0}
		<Empty icon={PulseIcon} text="No requests" hint="Start serving a model to receive requests." action={launchEntry(live).long} href={launchEntry(live).href} primary />
	{:else}
		<Empty icon={PulseIcon} text="No requests" hint="Requests sent to the gateway are listed here as they arrive" action="Open chat" href="/chat" />
	{/if}
{/snippet}

{#snippet listCard()}
	<Card flush>
		{#snippet tools()}{@render toolbar()}{/snippet}
		{#if !viewport.mobile && (filtersOpen || filterCount)}
			<div class="filterbar dense">
				{#if filtersOpen}<div class="filters">{@render filterFields()}</div>{/if}
				{#if filterCount}<span class="clear"><NeoButton text onclick={clearFilters}>Clear filters</NeoButton></span>{/if}
			</div>
		{/if}
		{#if view === 'timeline' && statsSettled && !statsError}
			<Timeline traces={windowed} {endpoints} from={bounds.from} to={end} {now} href={hrefOf} {nodeName} />
		{/if}
		{#if !list.settled}
			<Skeleton rows={6} primary="9ch" secondary="8ch" facts={2} action={false} menu={false} />
		{:else if list.error}
			<Empty text="Requests failed to load" hint={list.error} action="Retry" onclick={() => list.refresh()} />
		{:else if rows.length === 0}
			{@render emptyList()}
		{:else}
			<List head={{ primary: 'Time', secondary: 'Kind', instrument: 'Route', facts: ['Status', 'Decode', 'Duration'] }}>
				{#each rows as t (t.id)}
					<ListRow
						lamp={t.status ? statusClassLamp(t.status) : 'warning'}
						shape={finished(t) === undefined ? 'half' : 'filled'}
						primary={clock(t.startedAt)}
						primaryKind="text"
						primaryWidth="9ch"
						primaryTip={when(t.startedAt)}
						secondary={kindWord(t.kind)}
						secondaryWidth="8ch"
						facts={[
							{ value: t.status ? String(t.status) : 'running', tip: t.error || undefined },
							decodeFact(t),
							{ value: durationOf(t), tip: durationTip(t) }
						]}
						selected={t.id === traceId}
						onclick={() => goto(hrefOf(t.id))}
					>
						{#snippet instrument()}
							<span class="routecell">
								<Str value={t.route || 'no route'} color={t.route ? undefined : 'muted'} width="100%" />
								{#each marks(t, nodeName) as m (m.id)}
									<Tip text={m.tip} tag="span">
										<span class="mark muted" aria-label={m.tip} role="img">
											{#if m.id === 'forwarded'}<ArrowBendUpRightIcon size={16} />{:else if m.id === 'translated'}<TranslateIcon size={16} />{:else if m.id === 'failedOpen'}<ShieldWarningIcon size={16} />{:else}<ArrowsClockwiseIcon size={16} /><span class="caption">{m.count}</span>{/if}
										</span>
									</Tip>
								{/each}
							</span>
						{/snippet}
					</ListRow>
				{/each}
			</List>
			<LoadMore next={list.next} loading={list.loading} onmore={() => list.more()} />
		{/if}
	</Card>
{/snippet}

<PageHeader tabs={gatewayHeaderTabs} active="traffic" />

{#if viewport.mobile}
	<Dialog bind:open={filtersOpen} title="Filters" confirm="Show requests" onconfirm={() => (filtersOpen = false)}>
		<div class="stack dense">{@render filterFields()}</div>
		{#snippet footer()}
			{#if filterCount}<NeoButton text onclick={clearFilters}>Clear filters</NeoButton>{/if}
		{/snippet}
	</Dialog>
{/if}

<Sheet open={traceId !== ''} onclose={close} {head} list={listCard}>
	{#if traceId}
		{#key traceId}
			<TracePanel id={traceId} onclose={close} />
		{/key}
	{/if}
</Sheet>

<style>
	/* The filters fill the row and the clear button ends it, under the button that opens them */
	.filterbar {
		display: flex;
		gap: var(--nebu-space-2);
		align-items: flex-start;
		padding: 0 var(--nebu-card-pad) var(--nebu-space-3);
	}
	.filters {
		display: grid;
		flex: 1 1 auto;
		grid-template-columns: repeat(auto-fit, minmax(11rem, 1fr));
		gap: var(--nebu-space-2);
		min-width: 0;
	}
	.clear {
		display: inline-flex;
		flex: 0 0 auto;
		align-items: center;
		min-height: var(--nebu-control);
		margin-left: auto;
	}
	.stack {
		display: flex;
		flex-direction: column;
		gap: var(--nebu-space-3);
	}
	.routecell {
		display: flex;
		flex: 1 1 auto;
		gap: var(--nebu-space-2);
		align-items: center;
		min-width: 0;
	}
	.mark {
		display: inline-flex;
		flex: 0 0 auto;
		gap: 2px;
		align-items: center;
	}
</style>
