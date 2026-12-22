<script lang="ts">
	import { clone } from '@bufbuild/protobuf';
	import { NeoButton } from '#lib/neo/buttons/index.js';
	import { reason, rpc } from '#lib/api/transport.js';
	import { live } from '#lib/live/events.svelte.js';
	import { SettingsSchema, ToolServerKind, type ToolServer } from '#lib/proto/nebu/v1/settings_pb.js';
	import { toast } from '#lib/shell/notify.svelte.js';
	import Dialog from '#lib/ui/Dialog.svelte';
	import StateWord from '#lib/ui/StateWord.svelte';
	import Code from '#lib/ui/fields/Code.svelte';
	import { parseMcpJson, serverTarget, type ParsedMcpServer } from '#lib/pages/settings/toolHelpers.js';
	import WarningIcon from 'phosphor-svelte/lib/WarningIcon';

	let {
		open = $bindable(false),
		existingNames = [],
		onedit
	}: {
		open?: boolean;
		existingNames?: string[];
		onedit?: (draft: ToolServer) => void;
	} = $props();

	let text = $state('');
	let busy = $state(false);
	let saveError = $state('');

	const examples = {
		githubHttp: JSON.stringify(
			{
				mcpServers: {
					github: {
						type: 'http',
						url: 'https://api.githubcopilot.com/mcp/',
						headers: {
							Authorization: 'Bearer <YOUR_GITHUB_PAT>'
						}
					}
				}
			},
			null,
			2
		),
		stdio: JSON.stringify(
			{
				mcpServers: {
					github: {
						command: 'docker',
						args: ['run', '-i', '--rm', '-e', 'GITHUB_PERSONAL_ACCESS_TOKEN', 'ghcr.io/github/github-mcp-server'],
						env: {
							GITHUB_PERSONAL_ACCESS_TOKEN: '<YOUR_GITHUB_PAT>'
						}
					}
				}
			},
			null,
			2
		)
	};

	const parsed = $derived.by((): { items: ParsedMcpServer[]; error: string } => {
		if (!text.trim()) return { items: [], error: '' };
		try {
			return { items: parseMcpJson(text), error: '' };
		} catch (err) {
			return { items: [], error: err instanceof Error ? err.message : String(err) };
		}
	});

	const conflicts = $derived(parsed.items.filter((x) => existingNames.includes(x.server.name)).map((x) => x.server.name));
	const needs = $derived(!text.trim() ? 'Paste an MCP JSON config' : parsed.error ? 'Fix JSON errors' : parsed.items.length === 0 ? 'No servers found' : '');

	$effect(() => {
		if (!open) return;
		saveError = '';
	});

	function openInEditor() {
		const first = parsed.items[0];
		if (!first || !onedit) return;
		open = false;
		onedit(first.server);
	}

	async function importAll() {
		if (parsed.items.length === 0) return;
		busy = true;
		saveError = '';
		try {
			const base = live.settings ?? (await rpc.settings.getSettings({})).settings;
			if (!base) throw new Error('The server returned no settings');
			const settings = clone(SettingsSchema, base);
			const nextList = [...settings.toolServers];
			let added = 0;
			let updated = 0;
			for (const { server } of parsed.items) {
				const idx = nextList.findIndex((t) => t.name === server.name);
				if (idx >= 0) {
					const prev = nextList[idx]!;
					server.id = prev.id;
					nextList[idx] = server;
					updated++;
				} else {
					nextList.push(server);
					added++;
				}
			}
			settings.toolServers = nextList;
			await rpc.settings.updateSettings({ settings });
			const parts: string[] = [];
			if (added) parts.push(`added ${added}`);
			if (updated) parts.push(`updated ${updated}`);
			toast.success(`Imported MCP config (${parts.join(', ')})`);
			text = '';
			open = false;
		} catch (err) {
			saveError = reason(err);
		} finally {
			busy = false;
		}
	}
</script>

<Dialog
	bind:open
	title="Import MCP JSON"
	confirm={parsed.items.length > 1 ? `Import ${parsed.items.length} servers` : 'Import'}
	{busy}
	{needs}
	width="full"
	onconfirm={importAll}
>
	<p class="secondary unmeasured">
		Paste a standard <code class="mono">mcpServers</code>, <code class="mono">servers</code> (VS Code), or single-server JSON snippet. Both HTTP and stdio servers are detected automatically.
	</p>
	<div class="presets">
		<span class="caption">Examples:</span>
		<NeoButton text onclick={() => (text = examples.githubHttp)}>GitHub HTTP</NeoButton>
		<NeoButton text onclick={() => (text = examples.stdio)}>Docker stdio</NeoButton>
		{#if text.trim()}
			<NeoButton text onclick={() => (text = '')}>Clear</NeoButton>
		{/if}
	</div>

	<Code bind:value={text} language="json" rows={10} label="Configuration JSON" copy={false} />

	{#if parsed.error}
		<p class="error-text secondary unmeasured">{parsed.error}</p>
	{:else if parsed.items.length > 0}
		<div class="preview-list">
			{#each parsed.items as item (item.server.name)}
				{@const exists = existingNames.includes(item.server.name)}
				{@const secretCount = Object.keys(item.server.headers).length + Object.keys(item.server.env).length}
				<div class="preview-item">
					<div class="preview-head">
						<span class="name">{item.server.name}</span>
						<StateWord label={item.server.kind === ToolServerKind.HTTP ? 'MCP over HTTP' : 'MCP over stdio'} lamp="primary" />
						<StateWord label={exists ? 'replaces existing' : 'new'} lamp={exists ? 'warning' : 'success'} />
						{#if secretCount > 0}
							<span class="caption">{secretCount} {item.server.kind === ToolServerKind.HTTP ? (secretCount === 1 ? 'header' : 'headers') : secretCount === 1 ? 'env var' : 'env vars'}</span>
						{/if}
					</div>
					<div class="target mono ellipsis">{serverTarget(item.server)}</div>
					{#if item.warnings.length > 0}
						<div class="warnings">
							{#each item.warnings as w, i (i)}
								<span class="warn-line warning-text"><WarningIcon size={13} />{w}</span>
							{/each}
						</div>
					{/if}
				</div>
			{/each}
		</div>
	{/if}

	{#if conflicts.length > 0}
		<p class="warning-text secondary unmeasured">
			Existing {conflicts.length === 1 ? 'server' : 'servers'} ({conflicts.join(', ')}) will be replaced on import.
		</p>
	{/if}

	{#snippet footer()}
		{#if saveError}
			<span class="error-text">{saveError}</span>
		{:else if parsed.items.length === 1 && onedit}
			<NeoButton text onclick={openInEditor}>Edit in form first</NeoButton>
		{/if}
	{/snippet}
</Dialog>

<style>
	.presets {
		display: flex;
		flex-wrap: wrap;
		gap: var(--nebu-space-2);
		align-items: center;
	}
	.preview-list {
		display: flex;
		flex-direction: column;
		gap: var(--nebu-space-2);
	}
	.preview-item {
		display: flex;
		flex-direction: column;
		gap: 4px;
		padding: var(--nebu-space-3);
		background: var(--nebu-surface-sunken);
		border: 1px solid var(--nebu-border);
		border-radius: var(--neo-border-radius);
		min-width: 0;
	}
	.preview-head {
		display: flex;
		flex-wrap: wrap;
		gap: var(--nebu-space-2);
		align-items: center;
	}
	.name {
		font-weight: 500;
	}
	.target {
		color: var(--nebu-text-muted);
		font-size: var(--nebu-text-caption);
	}
	.warnings {
		display: flex;
		flex-direction: column;
		gap: 2px;
		margin-top: 2px;
	}
	.warn-line {
		display: inline-flex;
		gap: 6px;
		align-items: center;
		font-size: var(--nebu-text-caption);
	}
</style>
