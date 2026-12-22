<script lang="ts">
	import { clone, create, equals } from '@bufbuild/protobuf';
	import { untrack } from 'svelte';
	import { NeoButton } from '#lib/neo/buttons/index.js';
	import { NeoCheckbox, NeoInput } from '#lib/neo/inputs/index.js';
	import { reason, rpc } from '#lib/api/transport.js';
	import { ms, plural } from '#lib/format.js';
	import { live } from '#lib/live/events.svelte.js';
	import { SettingsSchema, ToolServerKind, ToolServerSchema, type ToolServer } from '#lib/proto/nebu/v1/settings_pb.js';
	import { ToolServerState, type ToolInfo, type ToolServerStatus } from '#lib/proto/nebu/v1/tools_pb.js';
	import { toast } from '#lib/shell/notify.svelte.js';
	import Confirm from '#lib/ui/Confirm.svelte';
	import Dot from '#lib/ui/Dot.svelte';
	import StateWord from '#lib/ui/StateWord.svelte';
	import Tip from '#lib/ui/Tip.svelte';
	import Code from '#lib/ui/fields/Code.svelte';
	import FieldRow from '#lib/ui/fields/FieldRow.svelte';
	import FormSection from '#lib/ui/fields/FormSection.svelte';
	import KeyValues from '#lib/ui/fields/KeyValues.svelte';
	import SaveBar from '#lib/ui/fields/SaveBar.svelte';
	import Secret from '#lib/ui/fields/Secret.svelte';
	import Segmented from '#lib/ui/fields/Segmented.svelte';
	import Switch from '#lib/ui/fields/Switch.svelte';
	import Text from '#lib/ui/fields/Text.svelte';
	import PanelHeader from '#lib/ui/layout/PanelHeader.svelte';
	import Stack from '#lib/ui/layout/Stack.svelte';
	import ArgsList from '#lib/pages/settings/ArgsList.svelte';
	import {
		exportMcpJson,
		isValidServerName,
		parseMcpJson,
		serverDotShape,
		serverLamp,
		serverStateLabel,
		splitCommandLine,
		toolInnerName
	} from '#lib/pages/settings/toolHelpers.js';
	import { toolKinds } from '#lib/pages/settings/webhooks.js';
	import ArrowsClockwiseIcon from 'phosphor-svelte/lib/ArrowsClockwiseIcon';
	import ArticleIcon from 'phosphor-svelte/lib/ArticleIcon';
	import CodeIcon from 'phosphor-svelte/lib/CodeIcon';
	import GlobeIcon from 'phosphor-svelte/lib/GlobeIcon';
	import MagnifyingGlassIcon from 'phosphor-svelte/lib/MagnifyingGlassIcon';
	import PlayIcon from 'phosphor-svelte/lib/PlayIcon';
	import PlugsConnectedIcon from 'phosphor-svelte/lib/PlugsConnectedIcon';
	import PlusIcon from 'phosphor-svelte/lib/PlusIcon';
	import TerminalWindowIcon from 'phosphor-svelte/lib/TerminalWindowIcon';
	import WarningCircleIcon from 'phosphor-svelte/lib/WarningCircleIcon';
	import WarningIcon from 'phosphor-svelte/lib/WarningIcon';

	let {
		server,
		initialDraft,
		status,
		onclose,
		ontry
	}: {
		server?: ToolServer;
		initialDraft?: ToolServer;
		status?: ToolServerStatus;
		onclose: () => void;
		ontry?: (st: ToolServerStatus) => void;
	} = $props();

	const draft = untrack(() => server);
	const seedDraft = untrack(() => initialDraft);
	const editing = draft !== undefined;

	let s = $state(
		draft
			? clone(ToolServerSchema, draft)
			: seedDraft
				? clone(ToolServerSchema, seedDraft)
				: create(ToolServerSchema, { enabled: true, kind: ToolServerKind.HTTP })
	);
	const baseline = untrack(() => clone(ToolServerSchema, s));
	const dirty = $derived(!editing || !equals(ToolServerSchema, s, baseline));

	let saving = $state(false);
	let reconnecting = $state(false);
	let testing = $state(false);
	let error = $state<string | undefined>(undefined);
	let generation = $state(0);

	// Live probe result from "Test connection"
	let probe = $state<
		| {
				ok: boolean;
				tookMs: number;
				tools: ToolInfo[];
				serverName: string;
				serverVersion: string;
				error?: string;
		  }
		| undefined
	>(undefined);

	// Inline JSON paste / view panel
	let jsonOpen = $state(false);
	let jsonText = $state('');
	let jsonError = $state('');
	let jsonWarnings = $state<string[]>([]);

	// Allowed tools picker UI state
	let allowMode = $state<'all' | 'selected'>(untrack(() => (s.allowedTools.length > 0 ? 'selected' : 'all')));
	let toolFilter = $state('');
	let customTool = $state('');

	const kindCards = [
		{ value: ToolServerKind.HTTP, label: 'MCP over HTTP', description: 'Remote Streamable HTTP or SSE endpoint', icon: GlobeIcon },
		{ value: ToolServerKind.STDIO, label: 'MCP over stdio', description: 'Local command or Docker container', icon: TerminalWindowIcon },
		{ value: ToolServerKind.SEARCH, label: 'Web search', description: 'SearXNG or Brave web_search tool', icon: MagnifyingGlassIcon },
		{ value: ToolServerKind.FETCH, label: 'Page fetch', description: 'Built-in web_fetch page reader', icon: ArticleIcon }
	];

	const kindLabel = $derived(toolKinds.find((k) => k.value === s.kind)?.label ?? '');
	const isMcp = $derived(s.kind === ToolServerKind.HTTP || s.kind === ToolServerKind.STDIO);
	const commandHasSpaces = $derived(s.kind === ToolServerKind.STDIO && /\s/.test(s.command.trim()));

	const nameError = $derived.by(() => {
		const n = s.name.trim();
		if (!n) return undefined;
		if (!isValidServerName(n)) return 'Letters, digits, - and _ only (max 32 chars, no "__")';
		return undefined;
	});

	// Discovered tool catalog: prefer the most recent probe result, else live server catalog/tools.
	const catalog = $derived<ToolInfo[]>(probe?.ok ? probe.tools : (status?.catalog.length ? status.catalog : (status?.tools ?? [])));
	const catalogNames = $derived(new Set(catalog.map((t) => toolInnerName(t, s.name))));
	const unmatchedAllowed = $derived(s.allowedTools.filter((name) => !catalogNames.has(name)));

	const filteredCatalog = $derived.by(() => {
		const q = toolFilter.trim().toLowerCase();
		if (!q) return catalog;
		return catalog.filter((t) => {
			const inner = toolInnerName(t, s.name).toLowerCase();
			return inner.includes(q) || t.name.toLowerCase().includes(q) || t.description.toLowerCase().includes(q);
		});
	});

	// Keep s.allowedTools normalized to unprefixed inner names when toggling checkboxes.
	function isToolSelected(t: ToolInfo): boolean {
		const inner = toolInnerName(t, s.name);
		return s.allowedTools.includes(inner) || s.allowedTools.includes(t.name);
	}

	function toggleAllowed(name: string, checked: boolean) {
		const next = new Set(s.allowedTools);
		if (checked) next.add(name);
		else {
			next.delete(name);
			if (s.name) next.delete(`${s.name}__${name}`);
		}
		s.allowedTools = [...next];
	}

	function setAllowMode(mode: 'all' | 'selected') {
		allowMode = mode;
		if (mode === 'all') {
			s.allowedTools = [];
		} else if (s.allowedTools.length === 0 && catalog.length > 0) {
			// Start with all discovered tools checked so user can uncheck unwanted ones, or leave empty until chosen.
			s.allowedTools = catalog.map((t) => toolInnerName(t, s.name));
		}
	}

	function selectAllCatalog() {
		s.allowedTools = catalog.map((t) => toolInnerName(t, s.name));
	}

	function selectReadOnlyCatalog() {
		s.allowedTools = catalog.filter((t) => t.readOnly).map((t) => toolInnerName(t, s.name));
	}

	function clearAllowed() {
		s.allowedTools = [];
	}

	function addCustomAllowed() {
		const v = customTool.trim();
		if (!v) return;
		if (!s.allowedTools.includes(v)) s.allowedTools = [...s.allowedTools, v];
		customTool = '';
	}

	function pickKind(k: ToolServerKind) {
		if (editing || s.kind === k) return;
		s.kind = k;
		probe = undefined;
		if (k === ToolServerKind.SEARCH && !s.provider) s.provider = 'searxng';
		if (k !== ToolServerKind.SEARCH) {
			s.provider = '';
			s.searxngUrl = '';
			s.braveKey = '';
			s.braveKeySet = false;
		}
		if (k !== ToolServerKind.STDIO) {
			s.command = '';
			s.args = [];
			s.env = {};
			s.envKeysSet = [];
		}
		if (k !== ToolServerKind.HTTP) {
			s.url = '';
			s.headers = {};
			s.headerKeysSet = [];
		}
		if (k !== ToolServerKind.FETCH) {
			s.local = false;
		}
		generation++;
	}

	function pickProvider(p: string) {
		probe = undefined;
		if (p !== 'brave') {
			s.braveKey = '';
			s.braveKeySet = false;
		}
	}

	function splitPastedCommand() {
		const parts = splitCommandLine(s.command);
		if (parts.length < 2) return;
		s.command = parts[0]!;
		s.args = [...parts.slice(1), ...s.args];
		generation++;
	}

	function toggleJsonPanel() {
		jsonOpen = !jsonOpen;
		jsonError = '';
		jsonWarnings = [];
		if (jsonOpen) {
			jsonText = isMcp && (s.url || s.command) ? exportMcpJson(s) : '';
		}
	}

	function applyJson() {
		jsonError = '';
		jsonWarnings = [];
		try {
			const parsed = parseMcpJson(jsonText);
			const first = parsed[0]!;
			if (editing && first.server.kind !== s.kind) {
				throw new Error(`This server is ${kindLabel}; JSON defines a different transport kind`);
			}
			s.kind = first.server.kind;
			if (!editing || !s.name.trim()) s.name = first.server.name;
			s.enabled = first.server.enabled;
			if (first.server.kind === ToolServerKind.HTTP) {
				s.url = first.server.url;
				// Replace headers unless value is our own export placeholder
				const hdrs: Record<string, string> = {};
				const kept = new Set<string>(s.headerKeysSet);
				for (const [k, v] of Object.entries(first.server.headers)) {
					if (v === '<SAVED_IN_NEBU>') {
						kept.add(k);
					} else {
						hdrs[k] = v;
						kept.delete(k);
					}
				}
				s.headers = hdrs;
				s.headerKeysSet = editing ? [...kept] : [];
			} else if (first.server.kind === ToolServerKind.STDIO) {
				s.command = first.server.command;
				s.args = [...first.server.args];
				const env: Record<string, string> = {};
				const kept = new Set<string>(s.envKeysSet);
				for (const [k, v] of Object.entries(first.server.env)) {
					if (v === '<SAVED_IN_NEBU>') {
						kept.add(k);
					} else {
						env[k] = v;
						kept.delete(k);
					}
				}
				s.env = env;
				s.envKeysSet = editing ? [...kept] : [];
			}
			if (first.server.allowedTools.length > 0) {
				s.allowedTools = [...first.server.allowedTools];
				allowMode = 'selected';
			}
			jsonWarnings = first.warnings;
			probe = undefined;
			generation++;
			if (first.warnings.length === 0) {
				jsonOpen = false;
				toast.success('Applied MCP JSON to form');
			}
		} catch (err) {
			jsonError = err instanceof Error ? err.message : String(err);
		}
	}

	function discard() {
		if (!editing) {
			onclose();
			return;
		}
		s = clone(ToolServerSchema, baseline);
		allowMode = s.allowedTools.length > 0 ? 'selected' : 'all';
		probe = undefined;
		error = undefined;
		generation++;
	}

	const testable = $derived.by(() => {
		if (s.kind === ToolServerKind.SEARCH && s.provider === 'brave') return !!(s.braveKey.trim() || s.braveKeySet);
		if (s.kind === ToolServerKind.SEARCH) return /^https?:\/\/[^\s/]/i.test(s.searxngUrl.trim());
		if (s.kind === ToolServerKind.STDIO) return !!s.command.trim();
		if (s.kind === ToolServerKind.HTTP) return /^https?:\/\/[^\s/]/i.test(s.url.trim());
		return s.kind === ToolServerKind.FETCH;
	});

	async function testConnection() {
		testing = true;
		probe = undefined;
		try {
			const spec = clone(ToolServerSchema, s);
			spec.name = spec.name.trim();
			const res = await rpc.tools.testToolServer({ server: spec });
			probe = {
				ok: true,
				tookMs: res.tookMs,
				tools: res.tools,
				serverName: res.serverName,
				serverVersion: res.serverVersion
			};
		} catch (err) {
			probe = {
				ok: false,
				tookMs: 0,
				tools: [],
				serverName: '',
				serverVersion: '',
				error: reason(err)
			};
		} finally {
			testing = false;
		}
	}

	async function reconnect() {
		if (!draft?.name) return;
		reconnecting = true;
		try {
			const res = await rpc.tools.reconnectToolServer({ name: draft.name });
			if (res.status?.state === ToolServerState.READY) {
				toast.success(`Reconnected ${draft.name}`);
			} else if (res.status?.error) {
				toast.error(`${draft.name} failed to connect`, res.status.error);
			}
		} catch (err) {
			toast.error('Reconnect failed', reason(err));
		} finally {
			reconnecting = false;
		}
	}

	async function remove() {
		if (!draft) return;
		try {
			const base = live.settings ?? (await rpc.settings.getSettings({})).settings;
			if (!base) throw new Error('The server returned no settings');
			const settings = clone(SettingsSchema, base);
			settings.toolServers = settings.toolServers.filter((x) => x.id !== draft.id);
			await rpc.settings.updateSettings({ settings });
			toast.success(`Deleted ${draft.name}`);
			onclose();
		} catch (err) {
			error = reason(err);
		}
	}

	// Writes the whole tool server list back with this one replaced or appended
	async function save() {
		saving = true;
		error = undefined;
		try {
			const base = live.settings ?? (await rpc.settings.getSettings({})).settings;
			if (!base) throw new Error('The server returned no settings');
			const settings = clone(SettingsSchema, base);
			const next = clone(ToolServerSchema, s);
			next.name = next.name.trim();
			if (allowMode === 'all') next.allowedTools = [];
			if (next.kind !== ToolServerKind.SEARCH || next.provider !== 'brave') {
				next.braveKey = '';
				next.braveKeySet = false;
			}
			if (editing && !settings.toolServers.some((t) => t.id === next.id)) throw new Error(`${next.name} was deleted`);
			if (editing) settings.toolServers = settings.toolServers.map((t) => (t.id === next.id ? next : t));
			else if (settings.toolServers.some((t) => t.name === next.name)) throw new Error(`A tool server named ${next.name} already exists`);
			else settings.toolServers = [...settings.toolServers, next];
			await rpc.settings.updateSettings({ settings });
			toast.success(editing ? `Saved ${next.name}` : `Created ${next.name}`);
			onclose();
		} catch (err) {
			error = reason(err);
		} finally {
			saving = false;
		}
	}

	// What the server still needs, the first thing missing for its kind
	const missing = $derived.by(() => {
		if (!s.name.trim()) return 'Name the server';
		if (nameError) return 'Fix the server name';
		if (s.kind === ToolServerKind.SEARCH && s.provider === 'brave' && !s.braveKey.trim() && !s.braveKeySet) return 'Enter the Brave API key';
		if (s.kind === ToolServerKind.SEARCH && s.provider !== 'brave' && !s.searxngUrl.trim()) return 'Enter the SearXNG URL';
		if (s.kind === ToolServerKind.STDIO && !s.command.trim()) return 'Enter the command';
		if (s.kind === ToolServerKind.HTTP && !s.url.trim()) return 'Enter the endpoint URL';
		return '';
	});
</script>

{#snippet deleteButton()}
	<Confirm label="Delete" question="Delete {draft?.name}?" danger placement="top-start" onconfirm={remove} />
{/snippet}

<PanelHeader
	title={draft ? draft.name : 'New tool server'}
	subtitle={editing ? kindLabel : undefined}
	lamp={editing ? serverLamp(status) : undefined}
	shape={editing ? serverDotShape(status) : 'filled'}
	state={editing ? serverStateLabel(status) : undefined}
	{onclose}
>
	{#snippet tools()}
		{#if editing && status && status.tools.length > 0 && ontry}
			<NeoButton text title="Try tools" aria-label="Try tools" onclick={() => ontry(status)}>
				{#snippet icon()}<PlayIcon size={16} />{/snippet}
			</NeoButton>
		{/if}
		{#if editing && draft?.enabled && isMcp}
			<NeoButton text title="Reconnect now" aria-label="Reconnect now" loading={reconnecting} onclick={reconnect}>
				{#snippet icon()}<ArrowsClockwiseIcon size={16} />{/snippet}
			</NeoButton>
		{/if}
		{#if isMcp || !editing}
			<NeoButton text title={jsonOpen ? 'Hide JSON' : 'Paste or view MCP JSON'} aria-label="MCP JSON" onclick={toggleJsonPanel}>
				{#snippet icon()}<CodeIcon size={16} />{/snippet}
				JSON
			</NeoButton>
		{/if}
	{/snippet}
</PanelHeader>

<Stack gap={24}>
	{#if editing && status?.error}
		<div class="error-banner" role="alert">
			<div class="error-banner-head">
				<WarningCircleIcon size={16} />
				<span class="error-title">Connection issue</span>
				<span class="fill"></span>
				{#if draft?.enabled}
					<NeoButton text loading={reconnecting} onclick={reconnect}>
						{#snippet icon()}<ArrowsClockwiseIcon size={14} />{/snippet}
						Retry now
					</NeoButton>
				{/if}
			</div>
			<p class="error-body mono unmeasured">{status.error}</p>
		</div>
	{/if}

	{#if jsonOpen}
		<div class="json-drawer">
			<div class="json-head">
				<span class="secondary">Paste standard <code class="mono">mcpServers</code> JSON or copy this server's config</span>
			</div>
			<Code bind:value={jsonText} language="json" rows={8} copy />
			{#if jsonError}<p class="error-text secondary unmeasured">{jsonError}</p>{/if}
			{#if jsonWarnings.length > 0}
				<div class="warn-list">
					{#each jsonWarnings as w, i (i)}
						<span class="warn-line warning-text"><WarningIcon size={14} />{w}</span>
					{/each}
				</div>
			{/if}
			<div class="json-actions">
				<NeoButton elevation={1} disabled={!jsonText.trim()} onclick={applyJson}>Apply JSON to form</NeoButton>
				<NeoButton text onclick={() => (jsonOpen = false)}>Close</NeoButton>
			</div>
		</div>
	{/if}

	{#if !editing}
		<FormSection title="Transport">
			<div class="kind-grid" role="radiogroup" aria-label="Tool server kind">
				{#each kindCards as card (card.value)}
					{@const Icon = card.icon}
					<button
						type="button"
						class="kind-card"
						class:active={s.kind === card.value}
						role="radio"
						aria-checked={s.kind === card.value}
						onclick={() => pickKind(card.value)}
					>
						<span class="kind-icon"><Icon size={18} /></span>
						<span class="kind-text">
							<span class="kind-label">{card.label}</span>
							<span class="kind-desc">{card.description}</span>
						</span>
					</button>
				{/each}
			</div>
		</FormSection>
	{/if}

	<FormSection title="Server">
		<FieldRow>
			<Text
				bind:value={s.name}
				label="Name"
				info="Used to prefix MCP tools (e.g. github__list_issues) and reference this server in chats, routes, and bots"
				mono
				placeholder={s.kind === ToolServerKind.HTTP ? 'github' : s.kind === ToolServerKind.STDIO ? 'filesystem' : s.kind === ToolServerKind.SEARCH ? 'web' : 'fetch'}
				error={nameError}
				required
			/>
		</FieldRow>
		{#key generation}
			<Switch bind:checked={s.enabled} label="Enabled" info="Disable this server to keep its config saved without running or offering its tools" />
		{/key}
		{#if s.kind === ToolServerKind.FETCH}
			{#key generation}
				<Switch bind:checked={s.local} label="Allow local addresses" info="Permit web_fetch requests to this host and private LAN addresses" />
			{/key}
		{/if}
	</FormSection>

	{#key generation}
		{#if s.kind === ToolServerKind.SEARCH}
			<FormSection title="Search provider">
				<FieldRow>
					<Segmented
						bind:value={s.provider}
						options={[
							{ value: 'searxng', label: 'SearXNG' },
							{ value: 'brave', label: 'Brave' }
						]}
						label="Provider"
						onchange={pickProvider}
					/>
					{#if s.provider === 'brave'}
						<Secret bind:value={s.braveKey} set={s.braveKeySet} label="Brave API key" required={!s.braveKeySet} />
					{:else}
						<Text bind:value={s.searxngUrl} label="SearXNG URL" info="Requires JSON output format enabled in SearXNG settings.yml" type="url" mono placeholder="http://localhost:8888" required />
					{/if}
				</FieldRow>
			</FormSection>
		{:else if s.kind === ToolServerKind.STDIO}
			<FormSection title="Command">
				<Text
					bind:value={s.command}
					label="Executable"
					info="Program name on PATH or absolute binary path. Arguments go in the list below."
					mono
					placeholder="docker, npx, uvx, or /usr/local/bin/github-mcp-server"
					required
				/>
				{#if commandHasSpaces}
					<div class="split-hint">
						<span class="warning-text secondary">Spaces in executable will fail to spawn — split into command and arguments?</span>
						<NeoButton text onclick={splitPastedCommand}>Split command</NeoButton>
					</div>
				{/if}
				<ArgsList bind:value={s.args} command={s.command} />
				<KeyValues
					bind:value={s.env}
					bind:setKeys={s.envKeysSet}
					label="Environment variables"
					info="Passed to the spawned process. Saved values are write-only on the server — leave blank to keep, type to replace."
					keyLabel="Variable"
					valueLabel="Value"
					keyPlaceholder="GITHUB_PERSONAL_ACCESS_TOKEN"
					valuePlaceholder="Value or token"
					addLabel="Variable"
					secret
					mono
				/>
			</FormSection>
		{:else if s.kind === ToolServerKind.HTTP}
			<FormSection title="Endpoint">
				<Text
					bind:value={s.url}
					label="URL"
					info="Supports Streamable HTTP MCP servers and automatically falls back to legacy SSE endpoints"
					type="url"
					mono
					placeholder="https://api.githubcopilot.com/mcp/"
					required
				/>
				<KeyValues
					bind:value={s.headers}
					bind:setKeys={s.headerKeysSet}
					label="HTTP headers"
					info="Sent on every MCP request (e.g. Authorization: Bearer ...). Saved values are write-only — leave blank to keep, type to replace."
					keyLabel="Header"
					valueLabel="Value"
					keyPlaceholder="Authorization"
					valuePlaceholder="Bearer ..."
					addLabel="Header"
					secret
					mono
				/>
			</FormSection>
		{/if}
	{/key}

	<div class="test-bar">
		<NeoButton elevation={1} loading={testing} disabled={!testable} onclick={testConnection}>
			{#snippet icon()}<PlugsConnectedIcon size={16} />{/snippet}
			Test connection
		</NeoButton>
		{#if probe}
			<div class="probe-status" aria-live="polite">
				<Dot lamp={probe.ok ? 'success' : 'error'} />
				{#if probe.ok}
					{@const roCount = probe.tools.filter((t) => t.readOnly).length}
					<span class="secondary">
						Connected in {ms(probe.tookMs)} · {plural(probe.tools.length, 'tool')}{#if roCount > 0} ({roCount} read-only){/if}{#if probe.serverName} · {probe.serverName}{#if probe.serverVersion} {probe.serverVersion}{/if}{/if}
					</span>
				{:else}
					<span class="secondary error-text">{probe.error}</span>
				{/if}
			</div>
		{:else if !testable}
			<span class="secondary">Fill in connection details to test and discover tools</span>
		{/if}
	</div>

	<FormSection title="Allowed tools" info="Restrict which tools this server exposes to chats, routes, and bots">
		<Segmented
			value={allowMode}
			options={[
				{ value: 'all', label: catalog.length ? `All tools (${catalog.length})` : 'All tools' },
				{ value: 'selected', label: allowMode === 'selected' ? `Selected (${s.allowedTools.length})` : 'Selected only' }
			]}
			onchange={(v) => setAllowMode(v as 'all' | 'selected')}
		/>

		{#if allowMode === 'selected'}
			{#if catalog.length > 0}
				<div class="picker-toolbar">
					<NeoInput bind:value={toolFilter} elevation={-1} floating={false} clearable placeholder="Filter {catalog.length} tools…" width="100%" aria-label="Filter tools" />
					<div class="picker-actions">
						<NeoButton text onclick={selectAllCatalog}>All</NeoButton>
						<NeoButton text onclick={selectReadOnlyCatalog}>Read-only</NeoButton>
						<NeoButton text onclick={clearAllowed}>None</NeoButton>
					</div>
				</div>
				<div class="tool-checklist">
					{#each filteredCatalog as tool (tool.name)}
						{@const inner = toolInnerName(tool, s.name)}
						{@const checked = isToolSelected(tool)}
						<div class="tool-check-row" class:checked>
							<NeoCheckbox
								{checked}
								elevation={-1}
								onchange={(e) => toggleAllowed(inner, (e.currentTarget as HTMLInputElement).checked)}
							>
								{#snippet label()}
									<div class="tool-check-label">
										<div class="tool-check-head">
											<span class="tool-check-name mono">{inner}</span>
											<StateWord label={tool.readOnly ? 'read only' : 'write'} lamp={tool.readOnly ? 'muted' : 'warning'} />
										</div>
										{#if tool.description}
											<Tip text={tool.description} tag="span"><span class="tool-check-desc ellipsis">{tool.description}</span></Tip>
										{/if}
									</div>
								{/snippet}
							</NeoCheckbox>
						</div>
					{:else}
						<p class="secondary empty-filter">No tools match "{toolFilter}".</p>
					{/each}
				</div>
			{:else}
				<p class="secondary unmeasured">
					Test the connection above to browse and pick tools visually, or add exact unprefixed tool names below.
				</p>
			{/if}

			{#if unmatchedAllowed.length > 0}
				<div class="unmatched">
					<span class="caption">{catalog.length > 0 ? 'Custom / not in current catalog:' : 'Allowed tool names:'}</span>
					<div class="unmatched-list">
						{#each unmatchedAllowed as name (name)}
							<NeoCheckbox checked={true} elevation={-1} onchange={(e) => toggleAllowed(name, (e.currentTarget as HTMLInputElement).checked)}>
								{#snippet label()}<span class="mono">{name}</span>{/snippet}
							</NeoCheckbox>
						{/each}
					</div>
				</div>
			{/if}

			{#if catalog.length === 0}
				<div class="manual-add">
					<NeoInput
						bind:value={customTool}
						elevation={-1}
						floating={false}
						width="100%"
						placeholder="Tool name (e.g. get_file_contents)"
						onkeydown={(e) => {
							if (e.key === 'Enter') {
								e.preventDefault();
								addCustomAllowed();
							}
						}}
						aria-label="Add allowed tool name"
					/>
					<NeoButton elevation={1} disabled={!customTool.trim()} onclick={addCustomAllowed}>
						{#snippet icon()}<PlusIcon size={15} />{/snippet}
						Add
					</NeoButton>
				</div>
			{/if}
		{:else}
			<p class="secondary unmeasured">
				Every tool offered by this server{catalog.length ? ` (${plural(catalog.length, 'tool')} discovered)` : ''} is available. Mutating tools still require explicit permission per chat or route.
			</p>
		{/if}
	</FormSection>
</Stack>

<SaveBar
	{dirty}
	always={!editing}
	{saving}
	{error}
	label={editing ? 'Save' : 'Create'}
	needs={missing}
	leading={editing ? deleteButton : undefined}
	onsave={save}
	ondiscard={discard}
/>

<style>
	.error-banner {
		display: flex;
		flex-direction: column;
		gap: 6px;
		padding: var(--nebu-space-3);
		background: color-mix(in srgb, var(--neo-color-error) 8%, transparent);
		border: 1px solid color-mix(in srgb, var(--neo-color-error) 35%, transparent);
		border-left: 3px solid var(--neo-color-error);
		border-radius: var(--neo-border-radius);
	}
	.error-banner-head {
		display: flex;
		gap: 8px;
		align-items: center;
		color: var(--neo-color-error);
		font-weight: 500;
		font-size: var(--nebu-text-secondary);
	}
	.error-title {
		color: var(--neo-color-error);
	}
	.error-body {
		font-size: var(--nebu-text-caption);
		color: var(--neo-text-color);
		white-space: pre-wrap;
		overflow-wrap: anywhere;
	}
	.json-drawer {
		display: flex;
		flex-direction: column;
		gap: var(--nebu-space-3);
		padding: var(--nebu-space-3);
		background: var(--nebu-surface-sunken);
		border: 1px solid var(--nebu-border);
		border-radius: var(--neo-border-radius);
	}
	.json-head {
		display: flex;
		align-items: center;
		justify-content: space-between;
	}
	.json-actions {
		display: flex;
		gap: var(--nebu-space-2);
		align-items: center;
	}
	.warn-list {
		display: flex;
		flex-direction: column;
		gap: 4px;
	}
	.warn-line {
		display: inline-flex;
		gap: 6px;
		align-items: center;
		font-size: var(--nebu-text-caption);
	}
	.kind-grid {
		display: grid;
		grid-template-columns: repeat(auto-fit, minmax(210px, 1fr));
		gap: var(--nebu-space-2);
	}
	.kind-card {
		display: flex;
		gap: 10px;
		align-items: flex-start;
		padding: 10px 12px;
		text-align: left;
		font: inherit;
		color: inherit;
		background: var(--nebu-surface-sunken);
		border: 1px solid var(--nebu-border);
		border-radius: var(--neo-border-radius);
		cursor: pointer;
		transition:
			border-color var(--nebu-fast) var(--nebu-ease),
			background var(--nebu-fast) var(--nebu-ease),
			box-shadow var(--nebu-fast) var(--nebu-ease);
	}
	.kind-card:hover {
		border-color: var(--nebu-border-strong);
	}
	.kind-card.active {
		background: color-mix(in srgb, var(--neo-color-primary) 10%, var(--nebu-surface-sunken));
		border-color: var(--neo-color-primary);
		box-shadow: 0 0 0 1px color-mix(in srgb, var(--neo-color-primary) 35%, transparent);
	}
	.kind-icon {
		display: inline-flex;
		flex: 0 0 auto;
		margin-top: 2px;
		color: var(--nebu-text-muted);
	}
	.kind-card.active .kind-icon {
		color: var(--neo-color-primary);
	}
	.kind-text {
		display: flex;
		flex-direction: column;
		gap: 2px;
		min-width: 0;
	}
	.kind-label {
		font-weight: 500;
		font-size: var(--nebu-text-secondary);
		line-height: var(--nebu-leading-tight);
	}
	.kind-desc {
		font-size: var(--nebu-text-caption);
		color: var(--nebu-text-muted);
		line-height: 1.35;
	}
	.split-hint {
		display: flex;
		flex-wrap: wrap;
		gap: var(--nebu-space-2);
		align-items: center;
		justify-content: space-between;
		padding: 8px 10px;
		background: color-mix(in srgb, var(--neo-color-warning) 10%, transparent);
		border: 1px solid color-mix(in srgb, var(--neo-color-warning) 35%, transparent);
		border-radius: var(--neo-border-radius);
	}
	.test-bar {
		display: flex;
		flex-wrap: wrap;
		gap: var(--nebu-space-2) var(--nebu-space-3);
		align-items: center;
		padding: var(--nebu-space-3);
		background: var(--nebu-surface-sunken);
		border: 1px solid var(--nebu-border);
		border-radius: var(--neo-border-radius);
	}
	.probe-status {
		display: inline-flex;
		flex: 1 1 200px;
		gap: 8px;
		align-items: baseline;
		min-width: 0;
		overflow-wrap: anywhere;
	}
	.picker-toolbar {
		display: flex;
		gap: var(--nebu-space-2);
		align-items: center;
		min-width: 0;
	}
	.picker-toolbar :global(.neo-input-group) {
		flex: 1 1 0;
		min-width: 0;
	}
	.picker-actions {
		display: inline-flex;
		flex: 0 0 auto;
		gap: 2px;
		align-items: center;
	}
	.tool-checklist {
		display: flex;
		flex-direction: column;
		max-height: 280px;
		overflow-y: auto;
		border: 1px solid var(--nebu-border);
		border-radius: var(--neo-border-radius);
		background: var(--nebu-surface-sunken);
	}
	.tool-check-row {
		padding: 6px 10px;
		border-bottom: 1px solid color-mix(in srgb, var(--nebu-border) 60%, transparent);
	}
	.tool-check-row:last-child {
		border-bottom: none;
	}
	.tool-check-row :global(.neo-checkbox-container) {
		width: 100%;
		align-items: flex-start;
	}
	.tool-check-label {
		display: flex;
		flex-direction: column;
		gap: 2px;
		min-width: 0;
		width: 100%;
	}
	.tool-check-head {
		display: flex;
		gap: 8px;
		align-items: center;
		min-width: 0;
	}
	.tool-check-name {
		font-weight: 500;
		font-size: var(--nebu-text-secondary);
		overflow-wrap: anywhere;
	}
	.tool-check-desc {
		display: block;
		font-size: var(--nebu-text-caption);
		color: var(--nebu-text-muted);
		max-width: 100%;
	}
	.empty-filter {
		padding: var(--nebu-space-4);
		text-align: center;
	}
	.unmatched {
		display: flex;
		flex-direction: column;
		gap: 6px;
		padding: 8px 10px;
		border: 1px dashed var(--nebu-border-strong);
		border-radius: var(--neo-border-radius);
	}
	.unmatched-list {
		display: flex;
		flex-wrap: wrap;
		gap: 6px 14px;
	}
	.manual-add {
		display: flex;
		gap: 8px;
		align-items: center;
	}
	.manual-add :global(.neo-input-group) {
		flex: 1 1 0;
		min-width: 0;
	}
</style>
