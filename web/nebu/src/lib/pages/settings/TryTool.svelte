<script lang="ts">
	import { NeoButton } from '#lib/neo/buttons/index.js';
	import { reason, rpc } from '#lib/api/transport.js';
	import { ms, plural } from '#lib/format.js';
	import type { ToolPart, ToolServerStatus } from '#lib/proto/nebu/v1/tools_pb.js';
	import Collapse from '#lib/ui/Collapse.svelte';
	import CopyButton from '#lib/ui/CopyButton.svelte';
	import Dialog from '#lib/ui/Dialog.svelte';
	import JsonTree from '#lib/ui/JsonTree.svelte';
	import Mark from '#lib/ui/Mark.svelte';
	import Screen from '#lib/ui/Screen.svelte';
	import StateWord from '#lib/ui/StateWord.svelte';
	import Code from '#lib/ui/fields/Code.svelte';
	import Select from '#lib/ui/fields/Select.svelte';
	import { inspectToolSchema, seedToolArgs, toolInnerName } from '#lib/pages/settings/toolHelpers.js';

	// Calls one of a server's tools with arguments seeded from its schema and shows what it answered
	let {
		open = $bindable(false),
		server,
		initialTool
	}: {
		open?: boolean;
		server: ToolServerStatus;
		initialTool?: string;
	} = $props();

	let tool = $state<string | undefined>(undefined);
	let args = $state('{}');
	let valid = $state(true);
	let seedError = $state('');
	let hasOptional = $state(false);
	let busy = $state(false);
	let error = $state('');
	let result = $state<{ parts: ToolPart[]; failed: boolean; tookMs: number } | undefined>(undefined);
	let rawMode = $state<Record<number, boolean>>({});
	let paramsOpen = $state(true);

	const serverName = $derived(server.server?.name ?? '');
	const selected = $derived(server.tools.find((x) => x.name === tool));
	const schemaInfo = $derived(inspectToolSchema(selected?.schema ?? ''));

	$effect(() => {
		if (!open) return;
		const wanted = initialTool && server.tools.some((t) => t.name === initialTool) ? initialTool : server.tools[0]?.name;
		tool = wanted;
		result = undefined;
		rawMode = {};
	});

	$effect(() => {
		const seeded = seedToolArgs(selected?.schema ?? '', false);
		args = seeded.text;
		seedError = seeded.error;
		hasOptional = seeded.hasOptional;
		result = undefined;
		rawMode = {};
		error = '';
	});

	function fillArgs(includeOptional: boolean) {
		const seeded = seedToolArgs(selected?.schema ?? '', includeOptional);
		args = seeded.text;
		seedError = seeded.error;
	}

	function tryParseJson(text: string): { ok: true; value: unknown } | { ok: false } {
		const t = text.trim();
		if (!t || (t[0] !== '{' && t[0] !== '[')) return { ok: false };
		try {
			return { ok: true, value: JSON.parse(t) };
		} catch {
			return { ok: false };
		}
	}

	async function run() {
		if (!tool) return;
		busy = true;
		error = '';
		try {
			const res = await rpc.tools.callTool({ name: tool, arguments: args, nodeId: server.nodeId });
			result = { parts: res.parts, failed: res.failed, tookMs: res.tookMs };
			rawMode = {};
		} catch (err) {
			error = reason(err);
		} finally {
			busy = false;
		}
	}
</script>

<Dialog
	bind:open
	title="Try {serverName}"
	confirm="Run"
	cancel="Close"
	{busy}
	needs={!tool ? 'Pick a tool' : !valid ? 'The arguments are not valid JSON' : ''}
	onconfirm={run}
	width="full"
>
	<Select
		bind:value={tool}
		options={server.tools.map((t) => ({ value: t.name, label: toolInnerName(t, serverName), description: t.description }))}
		search={server.tools.length > 8}
		label="Tool"
	/>

	{#if selected}
		<div class="tool-meta">
			<div class="meta-line">
				<code class="mono">{selected.name}</code>
				<StateWord label={selected.readOnly ? 'read only' : 'write'} lamp={selected.readOnly ? 'muted' : 'warning'} />
			</div>
			{#if selected.description}
				<p class="secondary unmeasured">{selected.description}</p>
			{/if}
		</div>

		{#if schemaInfo.params.length > 0}
			<Collapse bind:open={paramsOpen} label="Parameters ({schemaInfo.params.length})" quiet indent={false}>
				<div class="param-list">
					{#each schemaInfo.params as p (p.name)}
						<div class="param-row">
							<span class="param-name mono">
								{p.name}{#if p.required}<span class="req" title="Required">*</span>{/if}
							</span>
							<span class="param-type mono">{p.type}</span>
							<span class="param-desc">
								{p.description || '—'}
								{#if p.enumValues?.length}
									<span class="enum-vals mono"> [{p.enumValues.map((v) => JSON.stringify(v)).join(', ')}]</span>
								{/if}
							</span>
						</div>
					{/each}
				</div>
			</Collapse>
		{/if}
	{/if}

	<div class="args-wrap">
		<div class="args-tools">
			<span class="caption">Arguments (JSON object)</span>
			<span class="fill"></span>
			<NeoButton text onclick={() => fillArgs(false)}>Required only</NeoButton>
			{#if hasOptional}
				<NeoButton text onclick={() => fillArgs(true)}>Fill optional</NeoButton>
			{/if}
		</div>
		<Code bind:value={args} bind:valid language="json" rows={7} />
	</div>

	{#if result}
		<div class="result-head">
			<Mark state={result.failed ? 'failed' : 'ok'} label={result.failed ? 'Failed' : 'Succeeded'} />
			<span class="secondary">{ms(result.tookMs)}</span>
			<span class="secondary">{plural(result.parts.length, 'part')}</span>
		</div>
		{#each result.parts as p, i (i)}
			{#if p.type === 'image'}
				<img class="partimg" src="data:{p.mediaType};base64,{p.data}" alt="Part {i + 1}" />
			{:else if p.type === 'audio'}
				<audio class="partaudio" controls src="data:{p.mediaType};base64,{p.data}"></audio>
			{:else}
				{@const jsonPart = tryParseJson(p.text)}
				<div class="part-block">
					<div class="part-bar">
						<span class="caption">{jsonPart.ok ? 'JSON response' : 'Text response'}</span>
						<span class="fill"></span>
						{#if jsonPart.ok}
							<NeoButton text onclick={() => (rawMode[i] = !rawMode[i])}>{rawMode[i] ? 'Tree' : 'Raw'}</NeoButton>
						{/if}
						<CopyButton text={p.text} />
					</div>
					<Screen maxHeight="40vh">
						{#if jsonPart.ok && !rawMode[i]}
							<div class="part"><JsonTree value={jsonPart.value} depth={2} /></div>
						{:else}
							<div class="part">{p.text}</div>
						{/if}
					</Screen>
				</div>
			{/if}
		{/each}
	{/if}

	{#snippet footer()}
		{#if error || seedError}<span class="error-text">{error || seedError}</span>{/if}
	{/snippet}
</Dialog>

<style>
	.tool-meta {
		display: flex;
		flex-direction: column;
		gap: 4px;
		padding: var(--nebu-space-2) var(--nebu-space-3);
		background: var(--nebu-surface-sunken);
		border: 1px solid var(--nebu-border);
		border-radius: var(--neo-border-radius);
	}
	.meta-line {
		display: flex;
		gap: 8px;
		align-items: center;
		flex-wrap: wrap;
	}
	.param-list {
		display: flex;
		flex-direction: column;
		gap: 6px;
		padding: 8px 10px;
		background: var(--nebu-surface-sunken);
		border: 1px solid var(--nebu-border);
		border-radius: var(--neo-border-radius);
		max-height: 180px;
		overflow-y: auto;
	}
	.param-row {
		display: grid;
		grid-template-columns: minmax(100px, 1fr) minmax(70px, 0.7fr) minmax(150px, 2.4fr);
		gap: 10px;
		align-items: baseline;
		font-size: var(--nebu-text-caption);
		padding-top: 4px;
		border-top: 1px solid color-mix(in srgb, var(--nebu-border) 45%, transparent);
	}
	.param-row:first-child {
		padding-top: 0;
		border-top: none;
	}
	.param-name {
		font-weight: 500;
		overflow-wrap: anywhere;
	}
	.req {
		color: var(--neo-color-error);
		margin-left: 2px;
	}
	.param-type {
		color: var(--neo-color-primary);
		font-size: 12px;
	}
	.param-desc {
		color: var(--nebu-text-muted);
		overflow-wrap: anywhere;
	}
	.enum-vals {
		color: var(--nebu-text-faint);
		font-size: 11px;
	}
	.args-wrap {
		display: flex;
		flex-direction: column;
		gap: 4px;
	}
	.args-tools {
		display: flex;
		gap: 8px;
		align-items: center;
	}
	.result-head {
		display: flex;
		gap: var(--nebu-space-3);
		align-items: center;
	}
	.part-block {
		display: flex;
		flex-direction: column;
		gap: 4px;
	}
	.part-bar {
		display: flex;
		gap: 8px;
		align-items: center;
	}
	.part {
		white-space: pre-wrap;
		overflow-wrap: anywhere;
	}
	.partimg {
		max-width: 100%;
		border-radius: var(--neo-border-radius);
	}
	.partaudio {
		width: 100%;
	}
</style>
