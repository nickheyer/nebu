<script lang="ts">
	import { clone } from '@bufbuild/protobuf';
	import { NeoButton } from '#lib/neo/buttons/index.js';
	import { NeoInput } from '#lib/neo/inputs/index.js';
	import type { ListQuery } from '#lib/api/list.svelte.js';
	import { reason, rpc } from '#lib/api/transport.js';
	import { plural } from '#lib/format.js';
	import { live } from '#lib/live/events.svelte.js';
	import { SettingsSchema, ToolServerKind, type ToolServer } from '#lib/proto/nebu/v1/settings_pb.js';
	import { ToolServerState, type ToolInfo, type ToolServerStatus } from '#lib/proto/nebu/v1/tools_pb.js';
	import type { HeaderTab } from '#lib/shell/chrome.svelte.js';
	import { toast } from '#lib/shell/notify.svelte.js';
	import CopyButton from '#lib/ui/CopyButton.svelte';
	import Dot from '#lib/ui/Dot.svelte';
	import Empty from '#lib/ui/Empty.svelte';
	import List from '#lib/ui/List.svelte';
	import ListRow from '#lib/ui/ListRow.svelte';
	import LoadMore from '#lib/ui/LoadMore.svelte';
	import type { MenuItem } from '#lib/ui/Menu.svelte';
	import SearchBox from '#lib/ui/SearchBox.svelte';
	import Skeleton from '#lib/ui/Skeleton.svelte';
	import StateWord from '#lib/ui/StateWord.svelte';
	import Tip from '#lib/ui/Tip.svelte';
	import Switch from '#lib/ui/fields/Switch.svelte';
	import Card from '#lib/ui/layout/Card.svelte';
	import PageHeader from '#lib/ui/layout/PageHeader.svelte';
	import Sheet from '#lib/ui/layout/Sheet.svelte';
	import ImportToolsDialog from '#lib/pages/settings/ImportToolsDialog.svelte';
	import ToolEditor from '#lib/pages/settings/ToolEditor.svelte';
	import TryTool from '#lib/pages/settings/TryTool.svelte';
	import {
		inspectToolSchema,
		isServerFailing,
		serverDotShape,
		serverLamp,
		serverStateLabel,
		serverTarget,
		serverToolSummary,
		toolInnerName
	} from '#lib/pages/settings/toolHelpers.js';
	import { toolKinds } from '#lib/pages/settings/webhooks.js';
	import ArrowsClockwiseIcon from 'phosphor-svelte/lib/ArrowsClockwiseIcon';
	import CodeIcon from 'phosphor-svelte/lib/CodeIcon';
	import LockIcon from 'phosphor-svelte/lib/LockIcon';
	import PlayIcon from 'phosphor-svelte/lib/PlayIcon';
	import PlusIcon from 'phosphor-svelte/lib/PlusIcon';
	import WarningCircleIcon from 'phosphor-svelte/lib/WarningCircleIcon';
	import WrenchIcon from 'phosphor-svelte/lib/WrenchIcon';

	let { tabs, servers }: { tabs: HeaderTab[]; servers: ListQuery<ToolServerStatus, Record<string, never>> } = $props();

	const rows = $derived(servers.items.map((st) => (st.nodeId ? st : (live.toolServers.get(st.server?.name ?? '') ?? st))));
	const existingNames = $derived(rows.filter((st) => !st.nodeId && st.server?.name).map((st) => st.server!.name));

	let query = $state('');
	const visibleRows = $derived.by(() => {
		const q = query.trim().toLowerCase();
		if (!q) return rows;
		return rows.filter((st) => {
			const t = st.server;
			if (!t) return false;
			if (t.name.toLowerCase().includes(q)) return true;
			if (serverTarget(t).toLowerCase().includes(q)) return true;
			if ((toolKinds.find((k) => k.value === t.kind)?.label ?? '').toLowerCase().includes(q)) return true;
			return st.tools.some((tool) => tool.name.toLowerCase().includes(q) || tool.innerName.toLowerCase().includes(q) || tool.description.toLowerCase().includes(q));
		});
	});

	let open = $state(false);
	let editingId = $state<string | undefined>(undefined);
	let editingFallback = $state<ToolServer | undefined>(undefined);
	let importDraft = $state<ToolServer | undefined>(undefined);
	let importOpen = $state(false);
	let trying = $state<ToolServerStatus | undefined>(undefined);
	let tryInitialTool = $state<string | undefined>(undefined);
	let tryOpen = $state(false);
	let toggleFailures = $state(0);
	let reconnectingName = $state<string | undefined>(undefined);

	// Per-server tool explorer filter & expanded schema inspection state
	let toolSearch = $state<Record<string, string>>({});
	let toolFilter = $state<Record<string, 'all' | 'readonly' | 'write'>>({});
	let schemaOpen = $state<Record<string, boolean>>({});
	let rawSchemaOpen = $state<Record<string, boolean>>({});

	const activeStatus = $derived(editingId ? rows.find((st) => !st.nodeId && st.server?.id === editingId) : undefined);
	const activeServer = $derived(activeStatus?.server ?? editingFallback);

	function edit(t: ToolServer | undefined, seeded?: ToolServer) {
		editingId = t?.id;
		editingFallback = t;
		importDraft = seeded;
		open = true;
	}

	function close() {
		open = false;
		editingId = undefined;
		editingFallback = undefined;
		importDraft = undefined;
	}

	// Writes the settings back with one stored tool server changed, refusing when it is gone
	async function write(t: ToolServer, change: (list: ToolServer[]) => ToolServer[]) {
		const base = live.settings ?? (await rpc.settings.getSettings({})).settings;
		if (!base) throw new Error('The server returned no settings');
		if (!base.toolServers.some((x) => x.id === t.id)) throw new Error(`${t.name} was deleted`);
		const settings = clone(SettingsSchema, base);
		settings.toolServers = change(settings.toolServers);
		await rpc.settings.updateSettings({ settings });
	}

	async function toggle(t: ToolServer, on: boolean) {
		try {
			await write(t, (list) => list.map((x) => (x.id === t.id ? { ...x, enabled: on } : x)));
		} catch (err) {
			toggleFailures++;
			toast.error(`${t.name} failed to ${on ? 'enable' : 'disable'}`, reason(err));
		}
	}

	async function remove(t: ToolServer) {
		try {
			await write(t, (list) => list.filter((x) => x.id !== t.id));
			toast.success(`Deleted ${t.name}`);
			if (editingId === t.id) close();
		} catch (err) {
			toast.error('Delete failed', reason(err));
		}
	}

	async function reconnect(name: string) {
		reconnectingName = name;
		try {
			const res = await rpc.tools.reconnectToolServer({ name });
			if (res.status?.state === ToolServerState.READY) {
				toast.success(`Connected ${name}`);
			} else if (res.status?.error) {
				toast.error(`${name} failed to connect`, res.status.error);
			}
		} catch (err) {
			toast.error('Reconnect failed', reason(err));
		} finally {
			reconnectingName = undefined;
		}
	}

	function tryServer(st: ToolServerStatus, toolName?: string) {
		trying = st;
		tryInitialTool = toolName;
		tryOpen = true;
	}

	function menuOf(st: ToolServerStatus): MenuItem[] {
		const t = st.server;
		const items: MenuItem[] = [{ label: 'Try tools', onclick: () => tryServer(st), disabled: st.tools.length === 0 }];
		if (!t || st.nodeId) return items;
		if (t.enabled && (t.kind === ToolServerKind.HTTP || t.kind === ToolServerKind.STDIO)) {
			items.push({ label: 'Reconnect', onclick: () => reconnect(t.name) });
		}
		items.push({ label: 'Edit', onclick: () => edit(t) });
		items.push({ label: 'Delete', danger: true, divider: true, confirm: `Delete ${t.name}?`, onclick: () => remove(t) });
		return items;
	}

	function shortKind(t: ToolServer, st: ToolServerStatus): string {
		if (st.nodeId) return live.nodes.get(st.nodeId)?.name ?? st.nodeId;
		switch (t.kind) {
			case ToolServerKind.HTTP:
				return 'MCP · HTTP';
			case ToolServerKind.STDIO:
				return 'MCP · stdio';
			case ToolServerKind.SEARCH:
				return t.provider === 'brave' ? 'Search · Brave' : 'Search · SearXNG';
			case ToolServerKind.FETCH:
				return 'Page fetch';
			default:
				return '';
		}
	}

	function filteredTools(key: string, list: ToolInfo[], serverName: string): ToolInfo[] {
		const mode = toolFilter[key] ?? 'all';
		const q = (toolSearch[key] ?? '').trim().toLowerCase();
		return list.filter((tool) => {
			if (mode === 'readonly' && !tool.readOnly) return false;
			if (mode === 'write' && tool.readOnly) return false;
			if (!q) return true;
			const inner = toolInnerName(tool, serverName).toLowerCase();
			return inner.includes(q) || tool.name.toLowerCase().includes(q) || tool.description.toLowerCase().includes(q);
		});
	}

	function formatJsonPretty(raw: string): string {
		try {
			return JSON.stringify(JSON.parse(raw), null, 2);
		} catch {
			return raw;
		}
	}
</script>

{#snippet list()}
	<Card title="Tool servers" flush>
		{#snippet tools()}
			<NeoButton elevation={1} onclick={() => (importOpen = true)}>
				{#snippet icon()}<CodeIcon size={16} />{/snippet}
				Import JSON
			</NeoButton>
			<NeoButton class="primary" elevation={2} onclick={() => edit(undefined)}>
				{#snippet icon()}<PlusIcon size={16} />{/snippet}
				Tool server
			</NeoButton>
		{/snippet}

		{#if !servers.settled}
			<Skeleton rows={3} secondary="16ch" facts={2} />
		{:else if servers.error}
			<Empty text={servers.error} action="Retry" onclick={() => servers.refresh()} />
		{:else if rows.length === 0}
			<Empty
				icon={WrenchIcon}
				text="No tool servers"
				hint="Connect MCP servers (HTTP or stdio), web search, or page fetch to give chats, bots, and Morpheus external tools."
				action="Import MCP JSON"
				onclick={() => (importOpen = true)}
			/>
		{:else}
			{#if rows.length > 2}
				<div class="toolbar">
					<SearchBox bind:value={query} label="Filter servers or tools" width="24rem" />
					{#if query.trim()}
						<span class="secondary">{visibleRows.length} of {rows.length}</span>
					{/if}
				</div>
			{/if}

			{#if visibleRows.length === 0}
				<Empty text="No matching tool servers" hint='No servers or tools matched "{query}".' action="Clear filter" onclick={() => (query = '')} />
			{:else}
				<List head={{ primary: 'Server', secondary: 'Target', facts: ['Kind', 'Tools'], action: 'Enabled' }}>
					{#each visibleRows as st (st.ref || st.server?.name)}
						{@const t = st.server}
						{#if t}
							{@const rowKey = st.ref || t.name}
							{@const target = serverTarget(t)}
							{@const stats = serverToolSummary(st)}
							{@const failing = isServerFailing(st)}
							{@const toolText = stats.filtered ? `${stats.offered} / ${stats.total} tools` : plural(stats.offered, 'tool')}
							{@const toolTip = stats.offered > 0 ? `${stats.readOnly} read-only, ${stats.mutating} write` : undefined}
							{@const shownTools = filteredTools(rowKey, st.tools, t.name)}
							<ListRow
								primary={t.name}
								primaryTip={st.ref && st.ref !== t.name ? st.ref : undefined}
								secondary={target}
								secondaryKind="address"
								secondaryTip={target || undefined}
								secondaryWidth="32ch"
								facts={[
									{ value: shortKind(t, st), tip: st.nodeId ? `Managed by mesh node ${shortKind(t, st)}` : undefined },
									{ value: toolText, tip: toolTip }
								]}
								selected={open && editingId === t.id && !st.nodeId}
								onclick={st.nodeId ? undefined : () => edit(t)}
								menu={menuOf(st)}
							>
								{#snippet leading()}
									<Dot lamp={serverLamp(st)} shape={serverDotShape(st)} label={serverStateLabel(st)} />
								{/snippet}

								{#snippet badges()}
									{#if failing}
										<StateWord label={serverStateLabel(st)} lamp="error" />
									{:else if st.state === ToolServerState.CONNECTING}
										<StateWord label="connecting" lamp="warning" />
									{/if}
								{/snippet}

								{#snippet action()}
									{#if st.nodeId}
										<Tip text="Managed by {shortKind(t, st)}" tag="span"><span class="locked"><LockIcon size={16} /></span></Tip>
									{:else}
										{#key `${t.enabled}:${toggleFailures}`}<Switch checked={t.enabled} onchange={(on) => toggle(t, on)} />{/key}
									{/if}
								{/snippet}

								{#snippet below()}
									{#if st.error}
										<div class="row-error">
											<WarningCircleIcon size={15} />
											<span class="row-error-text mono">{st.error}</span>
											{#if !st.nodeId && t.enabled}
												<NeoButton text loading={reconnectingName === t.name} onclick={() => reconnect(t.name)}>
													{#snippet icon()}<ArrowsClockwiseIcon size={14} />{/snippet}
													Retry
												</NeoButton>
											{/if}
										</div>
									{/if}
								{/snippet}

								{#snippet expand()}
									{#if st.tools.length === 0}
										<div class="empty-tools">
											{#if st.error}
												<span class="error-text secondary">Server is not connected — check the error above or click the row to edit configuration.</span>
											{:else if !t.enabled}
												<span class="secondary">Server is turned off.</span>
											{:else if stats.total > 0}
												<span class="secondary">All {stats.total} discovered tools are currently excluded by Allowed tools.</span>
											{:else}
												<span class="secondary">No tools offered yet.</span>
											{/if}
										</div>
									{:else}
										<div class="tool-explorer">
											<div class="explorer-head">
												{#if st.tools.length > 4}
													<div class="explorer-search">
														<NeoInput
															value={toolSearch[rowKey] ?? ''}
															oninput={(e) => (toolSearch[rowKey] = (e.currentTarget as HTMLInputElement).value)}
															onclear={() => (toolSearch[rowKey] = '')}
															elevation={-1}
															floating={false}
															clearable
															width="100%"
															placeholder="Search {st.tools.length} tools…"
															aria-label="Search tools on {t.name}"
														/>
													</div>
												{/if}
												{#if stats.readOnly > 0 && stats.mutating > 0}
													<div class="filter-pills" role="group" aria-label="Filter by access">
														{#each [['all', `All (${st.tools.length})`], ['readonly', `Read-only (${stats.readOnly})`], ['write', `Write (${stats.mutating})`]] as [val, label] (val)}
															<button
																type="button"
																class="pill-btn"
																class:active={(toolFilter[rowKey] ?? 'all') === val}
																onclick={() => (toolFilter[rowKey] = val as 'all' | 'readonly' | 'write')}
															>
																{label}
															</button>
														{/each}
													</div>
												{/if}
												<span class="fill"></span>
												<span class="caption">{shownTools.length} shown</span>
											</div>

											<div class="tool-list">
												{#each shownTools as tool (tool.name)}
													{@const inner = toolInnerName(tool, t.name)}
													{@const tKey = `${rowKey}:${tool.name}`}
													{@const parsed = inspectToolSchema(tool.schema)}
													{@const expanded = !!schemaOpen[tKey]}
													<div class="tool-item">
														<div class="tool-main">
															<div class="tool-info">
																<div class="tool-title-line">
																	<span class="tool-name mono">{inner}</span>
																	<StateWord label={tool.readOnly ? 'read only' : 'write'} lamp={tool.readOnly ? 'muted' : 'warning'} />
																	{#if parsed.params.length > 0}
																		<span class="caption">{plural(parsed.params.length, 'param')}</span>
																	{/if}
																</div>
																{#if tool.description}
																	<p class="tool-desc unmeasured">{tool.description}</p>
																{/if}
															</div>
															<div class="tool-actions">
																<NeoButton text onclick={() => (schemaOpen[tKey] = !expanded)}>
																	{expanded ? 'Hide schema' : 'Schema'}
																</NeoButton>
																<NeoButton text onclick={() => tryServer(st, tool.name)}>
																	{#snippet icon()}<PlayIcon size={14} />{/snippet}
																	Try
																</NeoButton>
															</div>
														</div>

														{#if expanded}
															<div class="schema-box">
																<div class="schema-meta">
																	<span class="caption">Model tool name: <code class="mono">{tool.name}</code></span>
																	<span class="fill"></span>
																	<NeoButton text onclick={() => (rawSchemaOpen[tKey] = !rawSchemaOpen[tKey])}>
																		{rawSchemaOpen[tKey] ? 'Parameters' : 'Raw JSON'}
																	</NeoButton>
																	<CopyButton text={formatJsonPretty(tool.schema)} />
																</div>

																{#if rawSchemaOpen[tKey]}
																	<pre class="raw-schema screen">{formatJsonPretty(tool.schema)}</pre>
																{:else if parsed.error}
																	<p class="error-text caption unmeasured">Schema unreadable: {parsed.error}</p>
																{:else if parsed.params.length === 0}
																	<p class="secondary caption unmeasured">Takes no parameters.</p>
																{:else}
																	<div class="param-table">
																		{#each parsed.params as p (p.name)}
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
																{/if}
															</div>
														{/if}
													</div>
												{:else}
													<p class="secondary empty-filter">No tools match the current filter.</p>
												{/each}
											</div>
										</div>
									{/if}
								{/snippet}
							</ListRow>
						{/if}
					{/each}
				</List>
			{/if}
			<LoadMore next={servers.next} loading={servers.loading} onmore={() => servers.more()} />
		{/if}
	</Card>
{/snippet}

<PageHeader {tabs} active="tools" />

<Sheet {open} width={640} onclose={close} {list}>
	{#if open}
		{#key editingId ?? (importDraft ? `import:${importDraft.name}` : 'new')}
			<ToolEditor server={activeServer} initialDraft={importDraft} status={activeStatus} onclose={close} ontry={(st) => tryServer(st)} />
		{/key}
	{/if}
</Sheet>

<ImportToolsDialog
	bind:open={importOpen}
	{existingNames}
	onedit={(draft) => edit(undefined, draft)}
/>

{#if trying}<TryTool bind:open={tryOpen} server={trying} initialTool={tryInitialTool} />{/if}

<style>
	.toolbar {
		display: flex;
		gap: var(--nebu-space-3);
		align-items: center;
		padding: var(--nebu-space-3) var(--nebu-space-4);
		border-bottom: 1px solid var(--nebu-border);
	}
	.locked {
		display: inline-flex;
		color: var(--nebu-text-muted);
	}
	.row-error {
		display: flex;
		flex: 1 1 auto;
		gap: 8px;
		align-items: center;
		min-width: 0;
		padding: 6px 10px;
		background: color-mix(in srgb, var(--neo-color-error) 8%, transparent);
		border: 1px solid color-mix(in srgb, var(--neo-color-error) 28%, transparent);
		border-radius: var(--neo-border-radius);
		color: var(--neo-color-error);
	}
	.row-error :global(svg) {
		flex: 0 0 auto;
	}
	.row-error-text {
		flex: 1 1 auto;
		min-width: 0;
		font-size: var(--nebu-text-caption);
		color: var(--neo-text-color);
		overflow-wrap: anywhere;
	}
	.empty-tools {
		padding: var(--nebu-space-2) 0;
	}
	.tool-explorer {
		display: flex;
		flex-direction: column;
		gap: var(--nebu-space-2);
		padding: var(--nebu-space-3);
		background: var(--nebu-surface-sunken);
		border: 1px solid var(--nebu-border);
		border-radius: var(--neo-border-radius);
		min-width: 0;
	}
	.explorer-head {
		display: flex;
		flex-wrap: wrap;
		gap: var(--nebu-space-2);
		align-items: center;
		min-width: 0;
	}
	.explorer-search {
		flex: 1 1 200px;
		max-width: 300px;
		min-width: 0;
	}
	.filter-pills {
		display: inline-flex;
		gap: 4px;
		align-items: center;
	}
	.pill-btn {
		padding: 4px 10px;
		font: inherit;
		font-size: var(--nebu-text-caption);
		color: var(--nebu-text-muted);
		background: transparent;
		border: 1px solid var(--nebu-border);
		border-radius: 999px;
		cursor: pointer;
		transition:
			color var(--nebu-fast) var(--nebu-ease),
			border-color var(--nebu-fast) var(--nebu-ease),
			background var(--nebu-fast) var(--nebu-ease);
	}
	.pill-btn:hover {
		color: var(--neo-text-color);
		border-color: var(--nebu-border-strong);
	}
	.pill-btn.active {
		color: var(--neo-color-primary);
		border-color: var(--neo-color-primary);
		background: color-mix(in srgb, var(--neo-color-primary) 10%, transparent);
	}
	.tool-list {
		display: flex;
		flex-direction: column;
		max-height: 360px;
		overflow-y: auto;
		border-top: 1px solid var(--nebu-border);
	}
	.tool-item {
		display: flex;
		flex-direction: column;
		gap: var(--nebu-space-2);
		padding: 10px 4px;
		border-bottom: 1px solid color-mix(in srgb, var(--nebu-border) 60%, transparent);
	}
	.tool-item:last-child {
		border-bottom: none;
	}
	.tool-main {
		display: flex;
		gap: var(--nebu-space-3);
		align-items: flex-start;
		min-width: 0;
	}
	.tool-info {
		display: flex;
		flex: 1 1 auto;
		flex-direction: column;
		gap: 2px;
		min-width: 0;
	}
	.tool-title-line {
		display: flex;
		flex-wrap: wrap;
		gap: 8px;
		align-items: center;
	}
	.tool-name {
		font-weight: 500;
		font-size: var(--nebu-text-secondary);
		overflow-wrap: anywhere;
	}
	.tool-desc {
		font-size: var(--nebu-text-caption);
		color: var(--nebu-text-muted);
		line-height: 1.4;
		overflow-wrap: anywhere;
	}
	.tool-actions {
		display: inline-flex;
		flex: 0 0 auto;
		gap: 4px;
		align-items: center;
	}
	.schema-box {
		display: flex;
		flex-direction: column;
		gap: 8px;
		padding: 10px 12px;
		background: var(--neo-background-color);
		border: 1px solid var(--nebu-border);
		border-radius: var(--neo-border-radius);
	}
	.schema-meta {
		display: flex;
		gap: 8px;
		align-items: center;
		flex-wrap: wrap;
	}
	.param-table {
		display: flex;
		flex-direction: column;
		gap: 6px;
	}
	.param-row {
		display: grid;
		grid-template-columns: minmax(110px, 1.1fr) minmax(70px, 0.7fr) minmax(160px, 2.5fr);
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
	.raw-schema {
		margin: 0;
		padding: 10px 12px;
		max-height: 240px;
		overflow: auto;
		font-size: 12px;
	}
	.empty-filter {
		padding: var(--nebu-space-3);
		text-align: center;
	}
</style>
