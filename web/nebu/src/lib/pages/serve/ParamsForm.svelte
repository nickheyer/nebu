<script lang="ts">
	import { SvelteSet } from 'svelte/reactivity';
	import type { ParamState } from '#lib/proto/nebu/v1/estimate_pb.js';
	import { ParamList, ParamType, type Param } from '#lib/proto/nebu/v1/runtime_pb.js';
	import Collapse from '#lib/ui/Collapse.svelte';
	import ParamField from '#lib/pages/serve/ParamField.svelte';

	// Every parameter of a runtime by group under the heading its page gives it, each offered once the values it depends on call for it
	let {
		params,
		values = $bindable({}),
		supplied = {},
		states = [],
		// The word before what an unset parameter rests on
		restingWord = 'Default',
		// The heading over the parameters that name no group of their own
		title = 'Parameters'
	}: { params: Param[]; values?: Record<string, string>; supplied?: Record<string, string>; states?: ParamState[]; restingWord?: string; title?: string } = $props();

	type Group = { title: string; plain: Param[]; advanced: Param[] };
	type Cell = { param: Param; units: number };

	// Pixels a control needs across, capped to two columns so rows stay readable
	const cellMin = 280;
	const gap = 24;
	let width = $state(0);
	const columns = $derived(Math.max(1, Math.min(2, Math.floor((width + gap) / (cellMin + gap)))));

	// Scaled lists another list's control fills, which draw no control of their own
	const folded = $derived(new Set(params.map((p) => p.scaledIn).filter(Boolean)));
	const opened = new SvelteSet<string>();
	// Advanced params seen holding a value, which stay in view while their group is closed
	const pinned = new SvelteSet<string>();

	$effect(() => {
		for (const p of params) if (p.advanced && (values[p.name] ?? '') !== '') pinned.add(p.name);
	});

	function stateOf(name: string): ParamState | undefined {
		return states.find((s) => s.name === name);
	}

	// Whether a parameter is set, or a parameter it depends on holds a value that calls for it
	function offered(p: Param): boolean {
		if (!p.when.length || (values[p.name] ?? '') !== '') return true;
		return p.when.some((w) => {
			const v = values[w.param] ?? '';
			return w.values.length ? w.values.includes(v) : v !== '';
		});
	}

	// Hide inapplicable unset parameters when the planner reports model-aware states (e.g. n_cpu_moe on dense models)
	function applicable(p: Param): boolean {
		if ((values[p.name] ?? '') !== '') return true;
		const st = stateOf(p.name);
		if (states.length > 0 && p.solved && (p.type === ParamType.INT || p.type === ParamType.FLOAT) && p.max === 0 && !st) return false;
		return true;
	}

	// One group per heading in first seen order, a group offering nothing left out
	const groups = $derived.by(() => {
		const by = new Map<string, Group>();
		for (const p of params) {
			if (folded.has(p.name) || !offered(p) || !applicable(p)) continue;
			const head = p.group || title;
			const g = by.get(head) ?? { title: head, plain: [], advanced: [] };
			by.set(head, g);
			(p.advanced ? g.advanced : g.plain).push(p);
		}
		return [...by.values()];
	});

	// The params a closed group keeps in view, its everyday ones and the advanced ones holding a value
	function standing(g: Group): Param[] {
		return [...g.plain, ...g.advanced.filter((p) => pinned.has(p.name))];
	}

	const coreGroups = $derived(groups.filter((g) => g.plain.length > 0 || standing(g).length > 0));
	const extraGroups = $derived(coreGroups.length > 0 ? groups.filter((g) => g.plain.length === 0 && standing(g).length === 0) : []);
	const primaryGroups = $derived(coreGroups.length > 0 ? coreGroups : groups);

	// Rows that each fill the form's width, a list of files alone on one and the rest spread evenly over as few as hold them
	function rows(list: Param[]): Cell[][] {
		const out: Cell[][] = [];
		let run: Cell[] = [];
		const flush = () => {
			const total = run.reduce((n, c) => n + c.units, 0);
			const cap = total === 0 ? 0 : Math.ceil(total / Math.ceil(total / columns));
			let row: Cell[] = [];
			let used = 0;
			for (const c of run) {
				if (row.length && used + c.units > cap) {
					out.push(row);
					row = [];
					used = 0;
				}
				row.push(c);
				used += c.units;
			}
			if (row.length) out.push(row);
			run = [];
		};
		for (const param of list) {
			if (param.list !== ParamList.UNSPECIFIED) {
				flush();
				out.push([{ param, units: columns }]);
			} else {
				run.push({ param, units: Math.min(columns, param.type === ParamType.PATH || param.picks !== '' ? 2 : 1) });
			}
		}
		flush();
		return out;
	}

	function fold(title: string, open: boolean) {
		if (open) opened.add(title);
		else opened.delete(title);
	}
</script>

{#snippet fields(list: Param[])}
	{#if list.length}
		<div class="rows">
			{#each rows(list) as row (row[0]!.param.name)}
				<div class="row">
					{#each row as c (c.param.name)}
						<div class="cell" style:--units={c.units}>
							<ParamField param={c.param} bind:values supplied={supplied[c.param.name]} state={stateOf(c.param.name)} {restingWord} />
						</div>
					{/each}
				</div>
			{/each}
		</div>
	{/if}
{/snippet}

{#snippet groupBlock(g: Group)}
	{@const open = opened.has(g.title)}
	<section class="group" aria-label={g.title}>
		{#if g.plain.length}
			<h3 class="title">{g.title}</h3>
			{@render fields(open ? g.plain : standing(g))}
			{#if g.advanced.length}
				<Collapse bind:open={() => open, (v) => fold(g.title, v)} label="Advanced {g.title.toLowerCase()}" quiet indent={false}>
					<div class="folded">{@render fields(g.advanced)}</div>
				</Collapse>
			{/if}
		{:else}
			<Collapse bind:open={() => open, (v) => fold(g.title, v)} label={g.title} group indent={false}>
				<div class="folded">{@render fields(g.advanced)}</div>
			</Collapse>
			{#if !open}{@render fields(standing(g))}{/if}
		{/if}
	</section>
{/snippet}

<!-- Core groups stand open under distinct area rules; pure-advanced groups tuck into one disclosure unless holding a set value -->
<div class="params" bind:clientWidth={width}>
	{#each primaryGroups as g (g.title)}
		{@render groupBlock(g)}
	{/each}
	{#if extraGroups.length}
		<div class="more-groups">
			<Collapse label="More parameter groups" note={String(extraGroups.length)} quiet indent={false}>
				<div class="extra-list">
					{#each extraGroups as g (g.title)}
						{@render groupBlock(g)}
					{/each}
				</div>
			</Collapse>
		</div>
	{/if}
</div>

<style>
	.params {
		display: flex;
		flex-direction: column;
		gap: var(--nebu-space-4);
		min-width: 0;
	}
	.group {
		display: flex;
		flex-direction: column;
		gap: var(--nebu-space-3);
		min-width: 0;
	}
	.group + .group,
	.more-groups {
		padding-top: var(--nebu-space-4);
		border-top: 1px solid var(--nebu-border);
	}
	.extra-list {
		display: flex;
		flex-direction: column;
		gap: var(--nebu-space-2);
		padding-top: var(--nebu-space-2);
	}
	.extra-list .group + .group {
		padding-top: var(--nebu-space-2);
		border-top: 1px solid color-mix(in srgb, var(--nebu-border) 50%, transparent);
	}
	.title {
		font-size: var(--nebu-text-caption);
		font-weight: 500;
		line-height: 20px;
		letter-spacing: 0.04em;
		text-transform: uppercase;
		color: var(--nebu-text-muted);
	}
	.rows {
		display: flex;
		flex-direction: column;
		gap: var(--nebu-space-3);
		min-width: 0;
	}
	/* Every row spans the form, separated subtly from the next row inside the same group */
	.row {
		display: flex;
		gap: var(--nebu-space-5);
		align-items: flex-start;
		min-width: 0;
	}
	.rows > .row + .row {
		padding-top: var(--nebu-space-3);
		border-top: 1px solid color-mix(in srgb, var(--nebu-border) 42%, transparent);
	}
	.cell {
		flex: var(--units) 1 0;
		min-width: 0;
	}
	/* What a fold opens hangs from a rule under its trigger, apart from the fields that stand open */
	.folded {
		margin-left: 7px;
		padding: var(--nebu-space-2) 0 var(--nebu-space-1) var(--nebu-space-3);
		border-left: 2px solid var(--nebu-border);
		animation: nebu-reveal 220ms var(--nebu-settle) backwards;
	}
</style>
