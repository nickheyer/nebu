<script lang="ts">
	import { NeoButton } from '#lib/neo/buttons/index.js';
	import { NeoPill } from '#lib/neo/pill/index.js';
	import { reason, rpc } from '#lib/api/transport.js';
	import type { CustomRuntime, PreviewCustomRuntimeResponse } from '#lib/proto/nebu/v1/custom_pb.js';
	import { toast } from '#lib/shell/notify.svelte.js';
	import Conditions from '#lib/ui/Conditions.svelte';
	import Confirm from '#lib/ui/Confirm.svelte';
	import KeyRows, { type KeyRow } from '#lib/ui/KeyRows.svelte';
	import PageTabs from '#lib/ui/PageTabs.svelte';
	import Screen from '#lib/ui/Screen.svelte';
	import PanelHeader from '#lib/ui/layout/PanelHeader.svelte';
	import Section from '#lib/ui/layout/Section.svelte';
	import Stack from '#lib/ui/layout/Stack.svelte';
	import CustomWorkspace from '#lib/pages/serve/CustomWorkspace.svelte';

	type Preset = { id: string; label: string; yaml: string };

	const presets: Preset[] = [
		{
			id: 'http-api',
			label: 'HTTP API',
			yaml: `id: my-service
name: My Custom Service
description: Black-box HTTP server with arbitrary path and declarative tool operation
launch:
  driver: process
  command: python3
  args:
    - "{{.BundleDir}}/server.py"
    - "--port"
    - "{{.Port}}"
  model: optional
ports:
  - name: http
    protocol: http
    bind: loopback
expose:
  - port: http
    http_path: /my-service
    strip_prefix: true
    model_route: true
    auth: gateway
lifecycle:
  ready:
    port: http
    http_path: /health
  restart_policy: on_failure
interface:
  expose_as_tool_server: true
  operations:
    - name: invoke
      description: Send a JSON payload to the service
      port: http
      method: POST
      path: /predict
      input_schema:
        type: object
        properties:
          input:
            type: string
            description: Input text or payload
        required: [input]
`
		},
		{
			id: 'llama-fork',
			label: 'One-Off Binary (llama.cpp)',
			yaml: `id: llama-custom
name: Custom llama.cpp Build
description: Local one-off llama-server fork with OpenAI wire support
launch:
  driver: process
  command: "{{.BundleDir}}/llama-server"
  args:
    - "-m"
    - "{{.ModelPath}}"
    - "--host"
    - "{{.Host}}"
    - "--port"
    - "{{.Port}}"
    - "-c"
    - "{{.Param \"ctx\"}}"
  model: required
ports:
  - name: http
    protocol: http
    bind: loopback
expose:
  - port: http
    model_route: true
    wire_flavor: openai
    auth: gateway
lifecycle:
  ready:
    port: http
    http_path: /health
  restart_policy: on_failure
params:
  - name: ctx
    label: Context length
    type: int
    default: "8192"
    description: Token context window size
`
		},
		{
			id: 'tcp-console',
			label: 'TCP / Interactive Console',
			yaml: `id: tcp-service
name: TCP Service with Console
description: Model-less TCP server with dedicated listener, live stdin console, and graceful stop
launch:
  driver: process
  command: "{{.BundleDir}}/start.sh"
  args:
    - "--port"
    - "{{.Port}}"
    - "--workers"
    - "{{.Param \"workers\"}}"
  workdir: "{{.StateDir}}"
  model: none
  stdin: true
ports:
  - name: main
    protocol: tcp
    bind: loopback
expose:
  - port: main
    listen: "0.0.0.0:9000"
    auth: none
lifecycle:
  ready:
    log_match: "ready"
    startup_timeout_ms: 60000
  health:
    port: main
    tcp: true
  stop:
    stdin: "quit\\n"
    grace_ms: 15000
  restart_policy: on_failure
interface:
  expose_as_tool_server: true
  operations:
    - name: status
      description: Query live server status over stdin
      read_only: true
      stdin_template: "status\\n"
      until_regex: "ok"
      wait_ms: 2000
    - name: send_command
      description: Send a line to the interactive console
      stdin_template: "{{.command}}\\n"
      wait_ms: 500
      input_schema:
        type: object
        properties:
          command:
            type: string
        required: [command]
params:
  - name: workers
    label: Workers
    type: int
    default: "4"
    description: Worker concurrency passed to process
`
		},
		{
			id: 'worker',
			label: 'Headless Worker',
			yaml: `id: folder-worker
name: Headless Background Worker
description: Zero-port worker calling other nebu routes and tools via NEBU_* env
launch:
  driver: process
  command: python3
  args:
    - "{{.BundleDir}}/worker.py"
  workdir: "{{.StateDir}}"
  model: none
lifecycle:
  ready:
    process_ms: 500
  restart_policy: always
inject:
  gateway: true
  tools: true
  blobs: true
  launch_manifest: true
`
		},
		{
			id: 'bootstrap-api',
			label: 'Prepare + HTTP API',
			yaml: `id: bootstrapped-service
name: Bootstrapped HTTP Service
description: Runs one-time environment setup (Preparing) before launching the HTTP server (Starting -> Ready)
launch:
  driver: process
  command: "{{.StateDir}}/.venv/bin/python"
  args:
    - "{{.BundleDir}}/server.py"
    - "--port"
    - "{{.Port}}"
  workdir: "{{.StateDir}}"
  model: optional
ports:
  - name: api
    protocol: http
    bind: loopback
expose:
  - port: api
    http_path: /bootstrapped
    strip_prefix: true
    model_route: true
    auth: gateway
lifecycle:
  prepare:
    command: "{{.BundleDir}}/bootstrap.sh"
    once: true
    timeout_ms: 5400000
  health:
    port: api
    http_path: /health
    startup_timeout_ms: 120000
  restart_policy: on_failure
`
		},
		{
			id: 'container',
			label: 'OCI Container',
			yaml: `id: custom-container
name: Custom Container Runtime
description: GPU-capable OCI container launched via podman or docker
launch:
  driver: container
  image: ghcr.io/example/my-runtime:latest
  gpu: true
  model: optional
ports:
  - name: http
    protocol: http
    bind: loopback
    port: 8000
expose:
  - port: http
    http_path: /custom-container
    strip_prefix: true
    model_route: true
    auth: gateway
lifecycle:
  ready:
    port: http
    http_path: /health
  restart_policy: on_failure
`
		}
	];

	let {
		runtime = undefined,
		isNew = false,
		tab = 'spec',
		customDir = '',
		ontab,
		onclose,
		onsaved,
		ondeleted
	}: {
		runtime?: CustomRuntime;
		isNew?: boolean;
		tab?: string;
		customDir?: string;
		ontab?: (t: string) => void;
		onclose: () => void;
		onsaved?: (id: string) => void;
		ondeleted?: () => void;
	} = $props();

	let yamlText = $state('');
	let seededKey = '';
	let saving = $state(false);
	let previewing = $state(false);
	let deleting = $state(false);
	let saveError = $state('');
	let preview = $state<PreviewCustomRuntimeResponse | undefined>(undefined);

	$effect(() => {
		const key = isNew ? '__new__' : `${runtime?.id ?? ''}:${runtime?.rawYaml ?? ''}`;
		if (key === seededKey) return;
		seededKey = key;
		yamlText = isNew ? presets[0]!.yaml : (runtime?.rawYaml ?? '');
		preview = undefined;
		saveError = '';
	});

	const readOnly = $derived(!isNew && runtime?.readOnly === true);
	const tabs = $derived(isNew ? [{ id: 'spec', label: 'Spec' }] : [{ id: 'spec', label: 'Spec' }, { id: 'files', label: 'Files' }]);
	const activeTab = $derived(tabs.some((t) => t.id === tab) ? tab : 'spec');

	const metaRows = $derived.by((): KeyRow[] => {
		if (!runtime) return [];
		return [
			{ label: 'id', value: runtime.id, mono: true, copy: true },
			{ label: 'origin', value: runtime.origin },
			{ label: 'spec path', value: runtime.specPath, mono: true, copy: runtime.specPath !== '' },
			{ label: 'bundle dir', value: runtime.bundleDir, mono: true, copy: runtime.bundleDir !== '' }
		];
	});

	function loadPreset(p: Preset) {
		yamlText = p.yaml;
		preview = undefined;
		saveError = '';
	}

	async function runPreview() {
		previewing = true;
		saveError = '';
		try {
			preview = await rpc.custom.previewCustomRuntime({
				rawYaml: yamlText,
				slotName: runtime?.id || 'preview'
			});
		} catch (err) {
			saveError = reason(err);
			preview = undefined;
		} finally {
			previewing = false;
		}
	}

	async function save() {
		if (readOnly || saving) return;
		saving = true;
		saveError = '';
		try {
			const res = await rpc.custom.putCustomRuntime({
				id: isNew ? '' : (runtime?.id ?? ''),
				rawYaml: yamlText
			});
			const saved = res.runtime;
			if (!saved) throw new Error('Daemon returned no custom runtime');
			toast.success(`Saved ${saved.spec?.name || saved.id}`);
			onsaved?.(saved.id);
		} catch (err) {
			saveError = reason(err);
			toast.error('Save failed', saveError);
		} finally {
			saving = false;
		}
	}

	async function remove(force = false) {
		if (!runtime || readOnly || deleting) return;
		deleting = true;
		saveError = '';
		try {
			await rpc.custom.deleteCustomRuntime({ id: runtime.id, force });
			toast.success(`Deleted ${runtime.id}`);
			ondeleted?.();
		} catch (err) {
			const msg = reason(err);
			saveError = msg;
			toast.error('Delete failed', msg);
		} finally {
			deleting = false;
		}
	}

	const envEntries = $derived(preview ? Object.entries(preview.env).sort(([a], [b]) => a.localeCompare(b)) : []);
	const portEntries = $derived(preview ? Object.entries(preview.ports).sort(([a], [b]) => a.localeCompare(b)) : []);
</script>

<PanelHeader
	title={isNew ? 'New custom runtime' : (runtime?.spec?.name || runtime?.id || 'Custom runtime')}
	lamp={isNew ? undefined : runtime?.valid ? 'success' : 'error'}
	shape={isNew ? undefined : 'filled'}
	state={isNew ? undefined : runtime?.valid ? 'valid' : 'invalid'}
	subtitle={isNew ? 'Declarative black-box workload specification' : (runtime?.spec?.description || runtime?.specPath)}
	{onclose}
/>

{#if tabs.length > 1}
	<PageTabs {tabs} active={activeTab} onchange={(t) => ontab?.(t)} />
{/if}

<div class="body">
	{#if activeTab === 'files' && runtime && !isNew}
		<CustomWorkspace kind="runtime" targetId={runtime.id} {readOnly} />
	{:else}
		<Stack gap={16}>
			{#if !isNew && runtime}
				<div class="badges">
					<NeoPill size="small" tinted color="primary" label="custom" />
					{#if runtime.readOnly}<NeoPill size="small" tinted label="read-only" />{/if}
					{#if !runtime.valid}<NeoPill size="small" tinted color="error" label="invalid" />{/if}
				</div>
				<KeyRows dense rows={metaRows} />
				{#if runtime.error}
					<p class="error-text failure">{runtime.error}</p>
				{/if}
				{#if runtime.conditions.length}
					<Conditions conditions={runtime.conditions} />
				{/if}
			{:else}
				{#if customDir}
					<p class="secondary">
						Saved to <code class="mono">{customDir}/&lt;id&gt;/runtime.yaml</code>. You can also drop folders directly into that directory on disk — nebu watches and reloads them live.
					</p>
				{/if}
				<div class="presets">
					<span class="secondary">Starter template:</span>
					{#each presets as p (p.id)}
						<NeoButton onclick={() => loadPreset(p)}>{p.label}</NeoButton>
					{/each}
				</div>
			{/if}

			<div class="yaml-wrap">
				<div class="yaml-head">
					<span class="label">runtime.yaml</span>
					{#if !isNew && !readOnly}
						<span class="secondary">Changes write straight to disk</span>
					{/if}
				</div>
				<textarea
					class="yaml-box"
					rows={22}
					bind:value={yamlText}
					readonly={readOnly}
					spellcheck="false"
					placeholder="id: my-runtime&#10;launch:&#10;  command: ..."
				></textarea>
			</div>

			{#if saveError}
				<p class="error-text failure">{saveError}</p>
			{/if}

			<div class="actions">
				<NeoButton loading={previewing} onclick={() => void runPreview()}>Validate & Preview</NeoButton>
				{#if !readOnly}
					<NeoButton color="primary" loading={saving} onclick={() => void save()}>{isNew ? 'Create runtime' : 'Save spec'}</NeoButton>
				{/if}
				{#if !isNew && runtime?.valid}
					<NeoButton href={`/serve/launch?runtime=${encodeURIComponent(runtime.id)}`}>Launch</NeoButton>
				{/if}
				{#if !isNew && runtime && !readOnly}
					<Confirm label="Delete" question="Delete custom runtime {runtime.id} and its bundle files?" danger onconfirm={() => remove(false)} />
					{#if saveError.toLowerCase().includes('in use')}
						<Confirm label="Force delete" question="Force delete {runtime.id} even while referenced?" danger onconfirm={() => remove(true)} />
					{/if}
				{/if}
			</div>

			{#if preview}
				<Section title="Dry-run preview" level={3}>
					<Stack gap={12}>
						<div class="badges">
							<NeoPill size="small" tinted color={preview.valid ? 'success' : 'error'} label={preview.valid ? 'valid' : 'invalid'} />
							{#if preview.warnings.length}<NeoPill size="small" tinted color="warning" label={`${preview.warnings.length} warning(s)`} />{/if}
						</div>
						{#if preview.errors.length}
							<ul class="diag-list error-text">
								{#each preview.errors as e (e)}<li>{e}</li>{/each}
							</ul>
						{/if}
						{#if preview.warnings.length}
							<ul class="diag-list warning-text">
								{#each preview.warnings as w (w)}<li>{w}</li>{/each}
							</ul>
						{/if}
						{#if preview.prepareCommand.length}
							<span class="secondary">Prepare command</span>
							<Screen><code class="cmd">{preview.prepareCommand.join(' ')}</code></Screen>
						{/if}
						{#if preview.command.length}
							{#if preview.prepareCommand.length}<span class="secondary">Launch command</span>{/if}
							<Screen><code class="cmd">{preview.command.join(' ')}</code></Screen>
						{/if}
						{#if portEntries.length}
							<KeyRows dense rows={portEntries.map(([k, v]) => ({ label: `port ${k}`, value: String(v), mono: true }))} />
						{/if}
						{#if envEntries.length}
							<KeyRows dense rows={envEntries.map(([k, v]) => ({ label: k, value: v, mono: true }))} />
						{/if}
					</Stack>
				</Section>
			{/if}
		</Stack>
	{/if}
</div>

<style>
	.body {
		display: flex;
		flex-direction: column;
		gap: var(--nebu-space-4);
		margin-top: var(--nebu-space-3);
	}
	.badges {
		display: flex;
		flex-wrap: wrap;
		gap: var(--nebu-space-2);
		align-items: center;
	}
	.presets {
		display: flex;
		flex-wrap: wrap;
		gap: var(--nebu-space-2);
		align-items: center;
	}
	.yaml-wrap {
		display: flex;
		flex-direction: column;
		gap: 6px;
	}
	.yaml-head {
		display: flex;
		justify-content: space-between;
		align-items: center;
	}
	.yaml-box {
		width: 100%;
		font-family: var(--nebu-font-mono);
		font-size: var(--nebu-text-xs);
		line-height: 1.45;
		padding: var(--nebu-space-3);
		border-radius: var(--nebu-radius-sm);
		border: 1px solid var(--nebu-border);
		background: var(--nebu-surface-2);
		color: var(--nebu-fg);
		resize: vertical;
	}
	.actions {
		display: flex;
		flex-wrap: wrap;
		gap: var(--nebu-space-2);
		align-items: center;
	}
	.diag-list {
		margin: 0;
		padding-left: 1.25rem;
		font-size: var(--nebu-text-sm);
	}
	.mono {
		font-family: var(--nebu-font-mono);
	}
	.cmd,
	.failure {
		white-space: pre-wrap;
		overflow-wrap: anywhere;
	}
</style>
