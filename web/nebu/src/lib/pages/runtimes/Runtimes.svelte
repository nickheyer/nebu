<script lang="ts">
	import { onMount } from 'svelte';
	import { goto } from '$app/navigation';
	import { reason, rpc } from '#lib/api/transport.js';
	import { enumLabel, num } from '#lib/format.js';
	import { live } from '#lib/live/events.svelte.js';
	import { EventKind } from '#lib/proto/nebu/v1/event_pb.js';
	import { ModelKindSchema } from '#lib/proto/nebu/v1/model_pb.js';
	import { ApiFlavorSchema, type RuntimeStatus } from '#lib/proto/nebu/v1/runtime_pb.js';
	import { toast } from '#lib/shell/notify.svelte.js';
	import { NeoPill } from '#lib/neo/pill/index.js';
	import Empty from '#lib/ui/Empty.svelte';
	import List from '#lib/ui/List.svelte';
	import ListRow from '#lib/ui/ListRow.svelte';
	import Tip from '#lib/ui/Tip.svelte';

	import Skeleton from '#lib/ui/Skeleton.svelte';
	import Card from '#lib/ui/layout/Card.svelte';
	import PageHeader from '#lib/ui/layout/PageHeader.svelte';
	import Sheet from '#lib/ui/layout/Sheet.svelte';
	import { compactBelow } from '#lib/ui/list.svelte.js';
	import RuntimePanel from '#lib/pages/runtimes/RuntimePanel.svelte';
	import { serveTabs } from '#lib/pages/serve/tabs.js';
	import EngineIcon from 'phosphor-svelte/lib/EngineIcon';

	let { id = '', tab = 'installs' }: { id?: string; tab?: string } = $props();

	let runtimes = $state<RuntimeStatus[]>([]);
	let loaded = $state(false);
	let error = $state('');
	let listWidth = $state(0);
	const slim = $derived(id !== '' && listWidth > 0 && listWidth < compactBelow);

	async function load() {
		try {
			runtimes = (await rpc.runtimes.listRuntimes({})).runtimes;
			error = '';
		} catch (err) {
			error = reason(err);
			toast.error('Could not load runtimes', error);
		} finally {
			loaded = true;
		}
	}

	onMount(() => {
		void load();
		const stops = [EventKind.INSTALL, EventKind.HOST, EventKind.BUILD].map((k) => live.on(k, () => void load()));
		return () => stops.forEach((s) => s());
	});

	const sorted = $derived([...runtimes].sort((a, b) => Number(b.compatible) - Number(a.compatible) || (a.runtime?.name ?? '').localeCompare(b.runtime?.name ?? '')));
	const selected = $derived(runtimes.find((r) => r.runtime?.id === id));
	// How many installs this host holds of each runtime, plus probed capability flags across those installs
	const installsBy = $derived.by(() => {
		const by = new Map<string, { count: number; bench: boolean; mtp: boolean; spec: boolean; moeCache: boolean; features: string[] }>();
		for (const i of live.installs.values()) {
			const cur = by.get(i.runtimeId) ?? { count: 0, bench: false, mtp: false, spec: false, moeCache: false, features: [] };
			cur.count++;
			if (i.facts.bench) cur.bench = true;
			if (i.facts.moe_cache) cur.moeCache = true;
			if (i.facts.spec_types) {
				const specs = i.facts.spec_types.split(',').map((s) => s.trim().toLowerCase()).filter(Boolean);
				if (specs.length) cur.spec = true;
				if (specs.includes('draft-mtp')) cur.mtp = true;
			}
			if (i.facts.features && cur.features.length === 0) {
				cur.features = i.facts.features.split(',').map((s) => s.trim()).filter(Boolean);
			}
			by.set(i.runtimeId, cur);
		}
		return by;
	});

	function installs(r: RuntimeStatus): number {
		return installsBy.get(r.runtime?.id ?? '')?.count ?? 0;
	}

	function capsOf(r: RuntimeStatus) {
		return installsBy.get(r.runtime?.id ?? '');
	}



	function about(r: RuntimeStatus): string {
		const rt = r.runtime;
		return [rt?.description ?? '', rt?.formats.length ? `formats ${rt.formats.join(', ')}` : '', `api ${enumLabel(ApiFlavorSchema, rt?.api ?? 0)}`, `model kind ${(rt?.kinds.length ? rt.kinds : [rt?.kind ?? 0]).map((k) => enumLabel(ModelKindSchema, k)).join(', ')}`].filter(Boolean).join('\n');
	}

	function href(runtimeId: string, t: string): string {
		return `/runtimes/${encodeURIComponent(runtimeId)}${t === 'installs' ? '' : `/${t}`}`;
	}

	function open(r: RuntimeStatus) {
		void goto(href(r.runtime?.id ?? '', 'installs'));
	}

	function showTab(t: string) {
		void goto(href(id, t), { replace: true, reset: false });
	}
</script>

{#snippet list()}
	<div class="catalog" bind:clientWidth={listWidth}>
		<Card flush>
			{#if !loaded}
				<Skeleton rows={5} secondary={false} facts={1} action={false} menu={false} />
			{:else if error && runtimes.length === 0}
				<Empty text="Could not load runtimes" hint={error} action="Retry" onclick={() => void load()} />
			{:else if sorted.length === 0}
				<Empty icon={EngineIcon} text="No runtimes" />
			{:else}
				<List head={{ primary: 'Runtime', facts: ['State', 'Installs'] }}>
					{#each sorted as r (r.runtime?.id)}
						{@const n = installs(r)}
						{@const caps = capsOf(r)}
						<ListRow
							lamp={r.compatible && n > 0 ? 'success' : 'muted'}
							shape={r.compatible && n > 0 ? 'filled' : 'hollow'}
							primary={r.runtime?.name ?? ''}
							primaryTip={about(r)}
							secondary={slim || r.compatible ? undefined : (r.unmet[0] ?? 'incompatible')}
							secondaryKind="message"
							secondaryWidth="28ch"
							secondaryTip={r.unmet.length > 1 ? r.unmet.join('\n') : undefined}
							facts={[{ value: !r.compatible ? 'unsupported here' : n > 0 ? 'installed' : 'not installed', tip: r.compatible ? undefined : r.unmet.join('\n') || undefined }, { value: num(n) }]}
							selected={r.runtime?.id === id}
							onclick={() => open(r)}
						>
							{#snippet badges()}
								{#if !slim && caps}
									{#if caps.bench}<NeoPill size="small" tinted color="primary" label="llama-bench" />{/if}
									{#if caps.mtp}<NeoPill size="small" tinted color="success" label="MTP" />{:else if caps.spec}<NeoPill size="small" tinted label="speculative" />{/if}
									{#if caps.moeCache}<NeoPill size="small" tinted color="primary" label="MoE cache" />{/if}
									{#if caps.features.length}<Tip text={caps.features.join(', ')} tag="span"><NeoPill size="small" tinted label={caps.features.length <= 2 ? caps.features.join(', ') : `${caps.features.slice(0, 2).join(', ')} +${caps.features.length - 2}`} /></Tip>{/if}
								{/if}
							{/snippet}
						</ListRow>
					{/each}
				</List>
			{/if}
		</Card>
	</div>
{/snippet}

<PageHeader tabs={serveTabs} active="runtimes" />

<Sheet open={id !== ''} onclose={() => goto('/runtimes')} {list} wide={tab === 'defaults'}>
	{#if selected}
		{#key selected.runtime?.id}
			<RuntimePanel status={selected} {tab} ontab={showTab} onclose={() => goto('/runtimes')} />
		{/key}
	{:else if !loaded}
		<Skeleton rows={4} kind="facts" />
	{:else}
		<Empty text="No such runtime" action="Back" href="/runtimes" />
	{/if}
</Sheet>

<style>
	.catalog {
		min-width: 0;
	}
</style>
