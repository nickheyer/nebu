<script lang="ts">
	import { onMount } from 'svelte';
	import { goto } from '$app/navigation';
	import { NeoButton } from '#lib/neo/buttons/index.js';
	import { NeoPill } from '#lib/neo/pill/index.js';
	import { reason, rpc } from '#lib/api/transport.js';
	import { enumLabel, num } from '#lib/format.js';
	import { live } from '#lib/live/events.svelte.js';
	import type { CustomRuntime } from '#lib/proto/nebu/v1/custom_pb.js';
	import { EventKind } from '#lib/proto/nebu/v1/event_pb.js';
	import { ModelKindSchema } from '#lib/proto/nebu/v1/model_pb.js';
	import { ApiFlavorSchema, type RuntimeStatus } from '#lib/proto/nebu/v1/runtime_pb.js';
	import { toast } from '#lib/shell/notify.svelte.js';
	import Empty from '#lib/ui/Empty.svelte';
	import List from '#lib/ui/List.svelte';
	import ListRow from '#lib/ui/ListRow.svelte';
	import Tip from '#lib/ui/Tip.svelte';
	import Skeleton from '#lib/ui/Skeleton.svelte';
	import Card from '#lib/ui/layout/Card.svelte';
	import PageHeader from '#lib/ui/layout/PageHeader.svelte';
	import Sheet from '#lib/ui/layout/Sheet.svelte';
	import Stack from '#lib/ui/layout/Stack.svelte';
	import { compactBelow } from '#lib/ui/list.svelte.js';
	import CustomRuntimePanel from '#lib/pages/runtimes/CustomRuntimePanel.svelte';
	import RuntimePanel from '#lib/pages/runtimes/RuntimePanel.svelte';
	import { serveTabs } from '#lib/pages/serve/tabs.js';
	import EngineIcon from 'phosphor-svelte/lib/EngineIcon';
	import PlusIcon from 'phosphor-svelte/lib/PlusIcon';

	let { id = '', tab = '' }: { id?: string; tab?: string } = $props();

	let runtimes = $state<RuntimeStatus[]>([]);
	let customRuntimes = $state<CustomRuntime[]>([]);
	let customDir = $state('');
	let loaded = $state(false);
	let error = $state('');
	let listWidth = $state(0);
	const slim = $derived(id !== '' && listWidth > 0 && listWidth < compactBelow);

	async function load() {
		try {
			const [rtRes, customRes] = await Promise.all([
				rpc.runtimes.listRuntimes({}),
				rpc.custom.listCustomRuntimes({}).catch(() => ({ runtimes: [] as CustomRuntime[], customDir: '', watchDirs: [] as string[] }))
			]);
			runtimes = rtRes.runtimes;
			customRuntimes = customRes.runtimes;
			customDir = customRes.customDir;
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
		const stops = [EventKind.INSTALL, EventKind.HOST, EventKind.BUILD, EventKind.CUSTOM_RUNTIME].map((k) => live.on(k, () => void load()));
		return () => stops.forEach((s) => s());
	});

	const customSorted = $derived(
		[...customRuntimes].sort((a, b) => (a.spec?.name || a.id).localeCompare(b.spec?.name || b.id))
	);
	const customById = $derived(new Map(customSorted.map((c) => [c.id, c])));

	const sorted = $derived(
		[...runtimes]
			.filter((r) => !customById.has(r.runtime?.id ?? ''))
			.sort((a, b) => Number(b.compatible) - Number(a.compatible) || (a.runtime?.name ?? '').localeCompare(b.runtime?.name ?? ''))
	);

	const isNewCustom = $derived(id === '_new');
	const selectedCustom = $derived(customById.get(id));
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
		if (rt?.custom) {
			return [rt.description, 'black-box custom runtime (any model or model-less)'].filter(Boolean).join('\n');
		}
		return [
			rt?.description ?? '',
			rt?.formats.length ? `formats ${rt.formats.join(', ')}` : '',
			`api ${enumLabel(ApiFlavorSchema, rt?.api ?? 0)}`,
			`model kind ${(rt?.kinds.length ? rt.kinds : [rt?.kind ?? 0]).map((k) => enumLabel(ModelKindSchema, k)).join(', ')}`
		]
			.filter(Boolean)
			.join('\n');
	}

	function href(runtimeId: string, t: string): string {
		return `/runtimes/${encodeURIComponent(runtimeId)}${!t || t === 'installs' || t === 'spec' ? '' : `/${t}`}`;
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
		<Stack gap={16}>
			<Card>
				<div class="custom-head">
					<div class="custom-title-col">
						<h3 class="section-title">Custom runtimes</h3>
						{#if customDir && !slim}
							<span class="secondary mono-hint">Watched folder: <code>{customDir}</code></span>
						{/if}
					</div>
					<NeoButton color="primary" onclick={() => void goto('/runtimes/_new')}>
						{#snippet icon()}<PlusIcon size={16} />{/snippet}
						New custom runtime
					</NeoButton>
				</div>
				{#if customSorted.length === 0}
					<p class="secondary empty-hint">
						No custom runtimes yet. Create one here or drop a <code>&lt;id&gt;/runtime.yaml</code> folder into the watched directory.
					</p>
				{:else}
					<div class="custom-list">
						<List head={{ primary: 'Custom runtime', facts: ['State', 'Files'] }}>
							{#each customSorted as c (c.id)}
								{@const fileCount = c.files.filter((f) => !f.dir).length}
								<ListRow
									lamp={c.valid ? 'success' : 'error'}
									shape="filled"
									primary={c.spec?.name || c.id}
									primaryTip={c.spec?.description || c.specPath}
									secondary={slim ? undefined : c.valid ? (c.spec?.description || c.id) : c.error}
									secondaryKind="message"
									secondaryColor={c.valid ? 'muted' : 'error'}
									secondaryWidth="32ch"
									facts={[{ value: c.valid ? 'ready' : 'invalid' }, { value: num(fileCount) }]}
									selected={c.id === id}
									onclick={() => void goto(`/runtimes/${encodeURIComponent(c.id)}`)}
								>
									{#snippet badges()}
										{#if !slim}
											<NeoPill size="small" tinted color="primary" label="custom" />
											{#if c.readOnly}<NeoPill size="small" tinted label="read-only" />{/if}
										{/if}
									{/snippet}
								</ListRow>
							{/each}
						</List>
					</div>
				{/if}
			</Card>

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
							{@const isCustom = r.runtime?.custom === true}
							<ListRow
								lamp={r.compatible && (n > 0 || isCustom) ? 'success' : 'muted'}
								shape={r.compatible && (n > 0 || isCustom) ? 'filled' : 'hollow'}
								primary={r.runtime?.name ?? ''}
								primaryTip={about(r)}
								secondary={slim || r.compatible ? undefined : (r.unmet[0] ?? 'incompatible')}
								secondaryKind="message"
								secondaryWidth="28ch"
								secondaryTip={r.unmet.length > 1 ? r.unmet.join('\n') : undefined}
								facts={[
									{
										value: !r.compatible ? 'unsupported here' : isCustom ? 'ready' : n > 0 ? 'installed' : 'not installed',
										tip: r.compatible ? undefined : r.unmet.join('\n') || undefined
									},
									{ value: isCustom ? 'built-in' : num(n) }
								]}
								selected={r.runtime?.id === id}
								onclick={() => open(r)}
							>
								{#snippet badges()}
									{#if !slim && isCustom}
										<NeoPill size="small" tinted color="primary" label="custom" />
									{/if}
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
		</Stack>
	</div>
{/snippet}

<PageHeader tabs={serveTabs} active="runtimes" />

<Sheet open={id !== ''} onclose={() => goto('/runtimes')} {list} wide={tab === 'defaults' || isNewCustom || selectedCustom !== undefined}>
	{#if isNewCustom}
		<CustomRuntimePanel
			isNew={true}
			{customDir}
			onclose={() => goto('/runtimes')}
			onsaved={(savedId) => {
				void load();
				void goto(`/runtimes/${encodeURIComponent(savedId)}`);
			}}
		/>
	{:else if selectedCustom}
		{#key selectedCustom.id}
			<CustomRuntimePanel
				runtime={selectedCustom}
				tab={tab || 'spec'}
				{customDir}
				ontab={showTab}
				onclose={() => goto('/runtimes')}
				onsaved={() => void load()}
				ondeleted={() => {
					void load();
					void goto('/runtimes');
				}}
			/>
		{/key}
	{:else if selected}
		{#key selected.runtime?.id}
			<RuntimePanel status={selected} tab={tab || 'installs'} ontab={showTab} onclose={() => goto('/runtimes')} />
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
	.custom-head {
		display: flex;
		justify-content: space-between;
		align-items: center;
		gap: var(--nebu-space-3);
		flex-wrap: wrap;
	}
	.custom-title-col {
		display: flex;
		flex-direction: column;
		gap: 2px;
		min-width: 0;
	}
	.section-title {
		margin: 0;
		font-size: var(--nebu-text-md);
		font-weight: 600;
	}
	.mono-hint {
		font-size: var(--nebu-text-xs);
		overflow-wrap: anywhere;
	}
	.empty-hint {
		margin: var(--nebu-space-2) 0 0;
		font-size: var(--nebu-text-sm);
	}
	.custom-list {
		margin-top: var(--nebu-space-3);
	}
</style>
