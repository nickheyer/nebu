<script lang="ts">
	import { NeoButton } from '#lib/neo/buttons/index.js';
	import { NeoPill } from '#lib/neo/pill/index.js';
	import { reason, rpc } from '#lib/api/transport.js';
	import { bytes } from '#lib/format.js';
	import type { InvokeRouteResponse } from '#lib/proto/nebu/v1/custom_pb.js';
	import type { CustomOperationInfo, CustomPortBinding } from '#lib/proto/nebu/v1/runtime_pb.js';
	import type { CallToolResponse, ToolPart } from '#lib/proto/nebu/v1/tools_pb.js';
	import { toast } from '#lib/shell/notify.svelte.js';
	import Empty from '#lib/ui/Empty.svelte';
	import Screen from '#lib/ui/Screen.svelte';
	import FieldRow from '#lib/ui/fields/FieldRow.svelte';
	import Segmented from '#lib/ui/fields/Segmented.svelte';
	import Select from '#lib/ui/fields/Select.svelte';
	import Text from '#lib/ui/fields/Text.svelte';
	import Section from '#lib/ui/layout/Section.svelte';
	import Stack from '#lib/ui/layout/Stack.svelte';

	type SchemaProp = {
		type?: string;
		description?: string;
		enum?: unknown[];
		default?: unknown;
	};

	type ParsedSchema = {
		properties: Record<string, SchemaProp>;
		required: Set<string>;
	};

	let {
		routeName,
		operations = [],
		ports = [],
		toolServer = ''
	}: {
		routeName: string;
		operations?: CustomOperationInfo[];
		ports?: CustomPortBinding[];
		toolServer?: string;
	} = $props();

	const httpPorts = $derived(
		ports.filter((p) => {
			const proto = p.protocol.toLowerCase();
			return proto !== 'tcp' && proto !== 'udp';
		})
	);

	let mode = $state<'operations' | 'http'>('operations');
	$effect(() => {
		if (operations.length === 0) mode = 'http';
	});

	// Operations state
	let selectedOpName = $state('');
	let toolNamesByInner = $state<Record<string, string>>({});
	let rawJsonMode = $state(false);
	let rawJsonText = $state('{}');
	let formValues = $state<Record<string, string>>({});
	let formBools = $state<Record<string, boolean>>({});
	let runningOp = $state(false);
	let opError = $state('');
	let opResult = $state<CallToolResponse | undefined>(undefined);

	// Resolve exact registered tool names from the daemon's dynamic route tool server
	$effect(() => {
		const srv = toolServer;
		if (!srv) {
			toolNamesByInner = {};
			return;
		}
		void rpc.tools
			.listToolServers({ query: srv })
			.then((res) => {
				const found = res.servers.find((s) => s.server?.name === srv || s.ref === srv);
				const map: Record<string, string> = {};
				for (const t of found?.tools ?? []) {
					if (t.innerName) map[t.innerName] = t.name;
					map[t.name] = t.name;
				}
				toolNamesByInner = map;
			})
			.catch(() => {
				toolNamesByInner = {};
			});
	});

	$effect(() => {
		if (operations.length > 0 && !operations.some((o) => o.name === selectedOpName)) {
			selectedOpName = operations[0]?.name ?? '';
		}
	});

	const selectedOp = $derived(operations.find((o) => o.name === selectedOpName));

	function parseSchema(raw: string): ParsedSchema {
		try {
			const obj = JSON.parse(raw) as { properties?: Record<string, SchemaProp>; required?: string[] };
			return {
				properties: obj && typeof obj === 'object' && obj.properties && typeof obj.properties === 'object' ? obj.properties : {},
				required: new Set(Array.isArray(obj?.required) ? obj.required : [])
			};
		} catch {
			return { properties: {}, required: new Set() };
		}
	}

	const schema = $derived(selectedOp ? parseSchema(selectedOp.inputSchema) : { properties: {}, required: new Set<string>() });
	const schemaKeys = $derived(Object.keys(schema.properties));

	// Reset form inputs when selected operation changes
	$effect(() => {
		const op = selectedOp;
		opError = '';
		opResult = undefined;
		if (!op) return;
		const parsed = parseSchema(op.inputSchema);
		const nextVals: Record<string, string> = {};
		const nextBools: Record<string, boolean> = {};
		const initialObj: Record<string, unknown> = {};
		for (const [k, prop] of Object.entries(parsed.properties)) {
			if (prop.type === 'boolean') {
				const b = typeof prop.default === 'boolean' ? prop.default : false;
				nextBools[k] = b;
				if (prop.default !== undefined) initialObj[k] = b;
			} else if (prop.default !== undefined) {
				const s = typeof prop.default === 'string' ? prop.default : JSON.stringify(prop.default);
				nextVals[k] = s;
				initialObj[k] = prop.default;
			} else {
				nextVals[k] = '';
			}
		}
		formValues = nextVals;
		formBools = nextBools;
		rawJsonText = JSON.stringify(initialObj, null, 2);
	});

	function sanitizeIdent(s: string): string {
		return s.replace(/[^A-Za-z0-9_-]+/g, '_').replace(/^_+|_+$/g, '');
	}

	function resolveToolName(op: CustomOperationInfo): string {
		const clean = sanitizeIdent(op.name);
		return toolNamesByInner[op.name] ?? toolNamesByInner[clean] ?? `route_${sanitizeIdent(routeName)}__${clean}`;
	}

	function buildOperationArgs(): string {
		if (rawJsonMode || schemaKeys.length === 0) {
			const trimmed = rawJsonText.trim();
			return trimmed || '{}';
		}
		const payload: Record<string, unknown> = {};
		for (const [k, prop] of Object.entries(schema.properties)) {
			if (prop.type === 'boolean') {
				payload[k] = Boolean(formBools[k]);
				continue;
			}
			const raw = formValues[k] ?? '';
			if (raw === '' && !schema.required.has(k)) continue;
			if (prop.type === 'integer') {
				const n = Number.parseInt(raw, 10);
				payload[k] = Number.isNaN(n) ? raw : n;
			} else if (prop.type === 'number') {
				const n = Number(raw);
				payload[k] = Number.isNaN(n) ? raw : n;
			} else if (prop.type === 'object' || prop.type === 'array') {
				try {
					payload[k] = JSON.parse(raw);
				} catch {
					payload[k] = raw;
				}
			} else {
				payload[k] = raw;
			}
		}
		return JSON.stringify(payload);
	}

	async function runOperation() {
		if (!selectedOp || runningOp) return;
		runningOp = true;
		opError = '';
		try {
			const args = buildOperationArgs();
			opResult = await rpc.tools.callTool({
				name: resolveToolName(selectedOp),
				arguments: args
			});
		} catch (err) {
			opError = reason(err);
			toast.error('Operation failed', opError);
		} finally {
			runningOp = false;
		}
	}

	// Raw HTTP state
	let httpPort = $state('');
	let httpMethod = $state('GET');
	let httpPath = $state('/');
	let httpQuery = $state('');
	let httpHeadersText = $state('Content-Type: application/json');
	let httpBodyText = $state('');
	let runningHttp = $state(false);
	let httpError = $state('');
	let httpResult = $state<InvokeRouteResponse | undefined>(undefined);
	let httpObjectUrl = $state('');

	$effect(() => {
		const res = httpResult;
		if (!res || res.body.length === 0) {
			httpObjectUrl = '';
			return;
		}
		const mime = (res.contentType || 'application/octet-stream').split(';')[0]?.trim().toLowerCase() ?? '';
		if (mime.startsWith('image/') || mime.startsWith('audio/') || mime.startsWith('video/')) {
			const copy = new Uint8Array(res.body);
			const url = URL.createObjectURL(new Blob([copy], { type: mime }));
			httpObjectUrl = url;
			return () => URL.revokeObjectURL(url);
		}
		httpObjectUrl = '';
	});

	function parseHeaders(text: string): Record<string, string> {
		const out: Record<string, string> = {};
		for (const line of text.split('\n')) {
			const idx = line.indexOf(':');
			if (idx <= 0) continue;
			const k = line.slice(0, idx).trim();
			const v = line.slice(idx + 1).trim();
			if (k) out[k] = v;
		}
		return out;
	}

	async function sendHttp() {
		if (!routeName || runningHttp) return;
		runningHttp = true;
		httpError = '';
		try {
			const hasBody = httpMethod !== 'GET' && httpMethod !== 'HEAD' && httpBodyText.length > 0;
			const body = hasBody ? new TextEncoder().encode(httpBodyText) : new Uint8Array();
			httpResult = await rpc.custom.invokeRoute({
				route: routeName,
				port: httpPort,
				method: httpMethod,
				path: httpPath.trim() || '/',
				query: httpQuery.trim(),
				headers: parseHeaders(httpHeadersText),
				body
			});
		} catch (err) {
			httpError = reason(err);
			toast.error('Request failed', httpError);
		} finally {
			runningHttp = false;
		}
	}

	function prettyText(text: string): string {
		const trimmed = text.trim();
		if ((trimmed.startsWith('{') && trimmed.endsWith('}')) || (trimmed.startsWith('[') && trimmed.endsWith(']'))) {
			try {
				return JSON.stringify(JSON.parse(trimmed), null, 2);
			} catch {
				return text;
			}
		}
		return text;
	}

	function isTextMime(contentType: string): boolean {
		const mime = contentType.split(';')[0]?.trim().toLowerCase() ?? '';
		return (
			mime === '' ||
			mime.startsWith('text/') ||
			mime.includes('json') ||
			mime.includes('xml') ||
			mime.includes('yaml') ||
			mime.includes('javascript') ||
			mime.includes('svg')
		);
	}

	function decodeUtf8(buf: Uint8Array): string {
		return new TextDecoder('utf-8', { fatal: false }).decode(buf);
	}

	function downloadBytes(data: Uint8Array, mediaType: string, filename: string) {
		const copy = new Uint8Array(data);
		const url = URL.createObjectURL(new Blob([copy], { type: mediaType || 'application/octet-stream' }));
		const a = document.createElement('a');
		a.href = url;
		a.download = filename;
		a.click();
		URL.revokeObjectURL(url);
	}

	function downloadBase64(b64: string, mediaType: string, filename: string) {
		const bin = atob(b64);
		const out = new Uint8Array(bin.length);
		for (let i = 0; i < bin.length; i++) out[i] = bin.charCodeAt(i);
		downloadBytes(out, mediaType, filename);
	}

	function partFilename(p: ToolPart, idx: number): string {
		if (p.name) return p.name;
		const ext = (p.mediaType.split('/')[1] ?? 'bin').split(';')[0]?.replace(/[^a-z0-9]/gi, '') || 'bin';
		return `${routeName || 'output'}-${idx + 1}.${ext}`;
	}

	const httpMime = $derived((httpResult?.contentType ?? '').split(';')[0]?.trim().toLowerCase() ?? '');
	const httpStatusColor = $derived(
		!httpResult ? undefined : httpResult.status >= 200 && httpResult.status < 300 ? 'success' : httpResult.status >= 500 ? 'error' : 'warning'
	);
</script>

<Stack gap={16}>
	{#if operations.length > 0}
		<Segmented
			bind:value={mode}
			options={[
				{ value: 'operations', label: `Operations (${operations.length})` },
				{ value: 'http', label: 'Raw HTTP' }
			]}
		/>
	{/if}

	{#if mode === 'operations' && operations.length > 0}
		<Stack gap={12}>
			<Select
				bind:value={selectedOpName}
				label="Operation"
				options={operations.map((o) => ({
					value: o.name,
					label: o.name,
					description: o.description || [o.transport, o.method, o.path].filter(Boolean).join(' ')
				}))}
			/>

			{#if selectedOp}
				<div class="op-meta">
					{#if selectedOp.transport}<NeoPill size="small" tinted label={selectedOp.transport} />{/if}
					{#if selectedOp.method}<NeoPill size="small" tinted color="primary" label={`${selectedOp.method} ${selectedOp.path}`} />{/if}
					{#if selectedOp.readOnly}<NeoPill size="small" tinted color="success" label="read-only" />{/if}
					{#if selectedOp.description}<span class="secondary">{selectedOp.description}</span>{/if}
				</div>

				<div class="op-inputs">
					<div class="inputs-head">
						<span class="label">Arguments</span>
						{#if schemaKeys.length > 0}
							<NeoButton text onclick={() => (rawJsonMode = !rawJsonMode)}>
								{rawJsonMode ? 'Form fields' : 'Raw JSON'}
							</NeoButton>
						{/if}
					</div>

					{#if rawJsonMode || schemaKeys.length === 0}
						<textarea class="code-box" rows={6} bind:value={rawJsonText} spellcheck="false" placeholder={'{"key": "value"}'}></textarea>
					{:else}
						<Stack gap={12}>
							{#each schemaKeys as key (key)}
								{@const prop = schema.properties[key]!}
								{@const req = schema.required.has(key)}
								{#if prop.type === 'boolean'}
									<label class="bool-row">
										<input type="checkbox" bind:checked={formBools[key]} />
										<span>{key}{#if req} *{/if}</span>
										{#if prop.description}<span class="secondary">— {prop.description}</span>{/if}
									</label>
								{:else if Array.isArray(prop.enum) && prop.enum.length > 0}
									<Select
										label={key}
										info={prop.description}
										required={req}
										clearable={!req}
										value={formValues[key] || undefined}
										options={prop.enum.map((v) => ({ value: String(v), label: String(v) }))}
										onchange={(v) => (formValues[key] = v ?? '')}
									/>
								{:else if prop.type === 'object' || prop.type === 'array'}
									<div class="field-col">
										<span class="field-lbl">{key}{#if req} *{/if} {#if prop.description}<span class="secondary">({prop.description})</span>{/if}</span>
										<textarea class="code-box" rows={3} bind:value={formValues[key]} spellcheck="false" placeholder={prop.type === 'array' ? '[]' : '{}'}></textarea>
									</div>
								{:else}
									<Text
										label={key}
										info={prop.description}
										required={req}
										value={formValues[key] ?? ''}
										placeholder={prop.type === 'integer' || prop.type === 'number' ? '0' : ''}
										onchange={(v) => (formValues[key] = v)}
									/>
								{/if}
							{/each}
						</Stack>
					{/if}
				</div>

				<div class="run-row">
					<NeoButton color="primary" loading={runningOp} onclick={() => void runOperation()}>Run {selectedOp.name}</NeoButton>
					{#if toolServer}<span class="secondary mono">{resolveToolName(selectedOp)}</span>{/if}
				</div>
			{/if}

			{#if opError}
				<p class="error-text">{opError}</p>
			{/if}

			{#if opResult}
				<Section title="Output" level={3}>
					<Stack gap={12}>
						<div class="op-meta">
							<NeoPill size="small" tinted color={opResult.failed ? 'error' : 'success'} label={opResult.failed ? 'failed' : 'ok'} />
							<span class="secondary mono">{opResult.tookMs} ms</span>
						</div>
						{#if opResult.parts.length === 0}
							<Empty text="Empty response" />
						{:else}
							{#each opResult.parts as part, idx (idx)}
								{#if part.type === 'text'}
									<Screen><code class="out-text">{prettyText(part.text)}</code></Screen>
								{:else if part.type === 'image' && part.data}
									<div class="media-card">
										<img class="media-preview" src={`data:${part.mediaType || 'image/png'};base64,${part.data}`} alt={part.name || 'Output image'} />
										<div class="media-bar">
											<span class="secondary mono">{part.mediaType || 'image/png'}</span>
											<NeoButton onclick={() => downloadBase64(part.data, part.mediaType || 'image/png', partFilename(part, idx))}>Download</NeoButton>
										</div>
									</div>
								{:else if part.type === 'audio' && part.data}
									<div class="media-card">
										<audio controls src={`data:${part.mediaType || 'audio/wav'};base64,${part.data}`}></audio>
										<div class="media-bar">
											<span class="secondary mono">{part.mediaType || 'audio/wav'}</span>
											<NeoButton onclick={() => downloadBase64(part.data, part.mediaType || 'audio/wav', partFilename(part, idx))}>Download</NeoButton>
										</div>
									</div>
								{:else}
									<div class="media-card">
										{#if part.mediaType.startsWith('video/') && part.data}
											<video class="media-preview" controls src={`data:${part.mediaType};base64,${part.data}`}><track kind="captions" /></video>
										{/if}
										<div class="media-bar">
											<div class="artifact-info">
												<code class="mono">{part.name || part.uri || 'binary artifact'}</code>
												<span class="secondary mono">
													{[part.mediaType || 'application/octet-stream', part.sizeBytes > 0n ? bytes(part.sizeBytes) : ''].filter(Boolean).join(' · ')}
												</span>
											</div>
											{#if part.data}
												<NeoButton onclick={() => downloadBase64(part.data, part.mediaType || 'application/octet-stream', partFilename(part, idx))}>Download</NeoButton>
											{/if}
										</div>
									</div>
								{/if}
							{/each}
						{/if}
					</Stack>
				</Section>
			{/if}
		</Stack>
	{:else}
		<Stack gap={12}>
			<FieldRow>
				<Select
					bind:value={httpMethod}
					label="Method"
					options={['GET', 'POST', 'PUT', 'PATCH', 'DELETE', 'HEAD'].map((m) => ({ value: m, label: m }))}
				/>
				<Text bind:value={httpPath} label="Path" placeholder="/predict" mono />
			</FieldRow>

			<FieldRow>
				<Text bind:value={httpQuery} label="Query" placeholder="a=1&b=2" mono />
				{#if httpPorts.length > 1}
					<Select
						bind:value={() => httpPort || undefined, (v) => (httpPort = v ?? '')}
						label="Port"
						clearable
						unset={`Default (${httpPorts[0]?.name})`}
						options={httpPorts.map((p) => ({ value: p.name, label: `${p.name} (:${p.port})` }))}
					/>
				{/if}
			</FieldRow>

			<div class="field-col">
				<span class="field-lbl">Headers <span class="secondary">(one Key: Value per line)</span></span>
				<textarea class="code-box" rows={2} bind:value={httpHeadersText} spellcheck="false"></textarea>
			</div>

			{#if httpMethod !== 'GET' && httpMethod !== 'HEAD'}
				<div class="field-col">
					<span class="field-lbl">Body</span>
					<textarea class="code-box" rows={6} bind:value={httpBodyText} spellcheck="false" placeholder={'{"prompt": "hello"}'}></textarea>
				</div>
			{/if}

			<div class="run-row">
				<NeoButton color="primary" loading={runningHttp} onclick={() => void sendHttp()}>Send {httpMethod}</NeoButton>
				<span class="secondary mono">route: {routeName}</span>
			</div>

			{#if httpError}
				<p class="error-text">{httpError}</p>
			{/if}

			{#if httpResult}
				<Section title="Response" level={3}>
					<Stack gap={12}>
						<div class="op-meta">
							<NeoPill size="small" tinted color={httpStatusColor} label={`HTTP ${httpResult.status}`} />
							{#if httpResult.contentType}<span class="secondary mono">{httpResult.contentType}</span>{/if}
							<span class="secondary mono">{bytes(httpResult.totalBytes)} · {httpResult.durationMs} ms</span>
							{#if httpResult.truncated}<NeoPill size="small" tinted color="warning" label="truncated" />{/if}
						</div>

						{#if httpMime.startsWith('image/') && httpObjectUrl}
							<div class="media-card">
								<img class="media-preview" src={httpObjectUrl} alt="HTTP response" />
								<div class="media-bar">
									<span class="secondary mono">{httpMime}</span>
									<NeoButton onclick={() => downloadBytes(httpResult!.body, httpMime, `${routeName}.${httpMime.split('/')[1] || 'img'}`)}>Download</NeoButton>
								</div>
							</div>
						{:else if httpMime.startsWith('audio/') && httpObjectUrl}
							<div class="media-card">
								<audio controls src={httpObjectUrl}></audio>
								<div class="media-bar">
									<span class="secondary mono">{httpMime}</span>
									<NeoButton onclick={() => downloadBytes(httpResult!.body, httpMime, `${routeName}.${httpMime.split('/')[1] || 'audio'}`)}>Download</NeoButton>
								</div>
							</div>
						{:else if httpMime.startsWith('video/') && httpObjectUrl}
							<div class="media-card">
								<video class="media-preview" controls src={httpObjectUrl}><track kind="captions" /></video>
								<div class="media-bar">
									<span class="secondary mono">{httpMime}</span>
									<NeoButton onclick={() => downloadBytes(httpResult!.body, httpMime, `${routeName}.${httpMime.split('/')[1] || 'mp4'}`)}>Download</NeoButton>
								</div>
							</div>
						{:else if isTextMime(httpResult.contentType)}
							<Screen><code class="out-text">{prettyText(decodeUtf8(httpResult.body))}</code></Screen>
						{:else}
							<div class="media-card">
								<div class="media-bar">
									<div class="artifact-info">
										<code class="mono">{httpMime || 'application/octet-stream'}</code>
										<span class="secondary mono">{bytes(httpResult.totalBytes)}</span>
									</div>
									<NeoButton onclick={() => downloadBytes(httpResult!.body, httpMime || 'application/octet-stream', `${routeName}.bin`)}>Download</NeoButton>
								</div>
							</div>
						{/if}
					</Stack>
				</Section>
			{/if}
		</Stack>
	{/if}
</Stack>

<style>
	.op-meta {
		display: flex;
		flex-wrap: wrap;
		gap: var(--nebu-space-2);
		align-items: center;
	}
	.op-inputs {
		display: flex;
		flex-direction: column;
		gap: var(--nebu-space-2);
	}
	.inputs-head {
		display: flex;
		justify-content: space-between;
		align-items: center;
	}
	.field-col {
		display: flex;
		flex-direction: column;
		gap: 4px;
	}
	.field-lbl {
		font-size: var(--nebu-text-xs);
		color: var(--nebu-fg);
	}
	.bool-row {
		display: flex;
		align-items: center;
		gap: var(--nebu-space-2);
		font-size: var(--nebu-text-sm);
	}
	.code-box {
		width: 100%;
		font-family: var(--nebu-font-mono);
		font-size: var(--nebu-text-xs);
		padding: var(--nebu-space-2);
		border-radius: var(--nebu-radius-sm);
		border: 1px solid var(--nebu-border);
		background: var(--nebu-surface-2);
		color: var(--nebu-fg);
		resize: vertical;
	}
	.run-row {
		display: flex;
		align-items: center;
		gap: var(--nebu-space-3);
		flex-wrap: wrap;
	}
	.mono {
		font-family: var(--nebu-font-mono);
		font-size: var(--nebu-text-xs);
	}
	.out-text {
		white-space: pre-wrap;
		overflow-wrap: anywhere;
	}
	.media-card {
		display: flex;
		flex-direction: column;
		gap: var(--nebu-space-2);
		padding: var(--nebu-space-3);
		border: 1px solid var(--nebu-border);
		border-radius: var(--nebu-radius-md);
		background: var(--nebu-surface-2);
	}
	.media-preview {
		max-width: 100%;
		max-height: 28rem;
		object-fit: contain;
		border-radius: var(--nebu-radius-sm);
	}
	.media-bar {
		display: flex;
		justify-content: space-between;
		align-items: center;
		gap: var(--nebu-space-2);
		flex-wrap: wrap;
	}
	.artifact-info {
		display: flex;
		flex-direction: column;
		gap: 2px;
	}
</style>
