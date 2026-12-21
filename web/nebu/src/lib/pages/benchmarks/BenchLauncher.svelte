<script lang="ts">
	import { create } from '@bufbuild/protobuf';
	import { onMount } from 'svelte';
	import { SvelteMap } from 'svelte/reactivity';
	import { NeoButton } from '#lib/neo/buttons/index.js';
	import { reason, rpc } from '#lib/api/transport.js';
	import { bytes, enumLabel } from '#lib/format.js';
	import { live, modelKey } from '#lib/live/events.svelte.js';
	import { AffinitySchema, CpuPolicy, MemoryPolicy } from '#lib/proto/nebu/v1/affinity_pb.js';
	import {
		BenchmarkHardwareOptionsSchema,
		BenchmarkPromptCaseSchema,
		OfflineSweepSpecSchema,
		OnlineBenchmarkSpecSchema,
		type BenchmarkRun
	} from '#lib/proto/nebu/v1/benchmark_pb.js';
	import { RouteState } from '#lib/proto/nebu/v1/gateway_pb.js';
	import { SlotState, SlotStateSchema } from '#lib/proto/nebu/v1/slot_pb.js';
	import type { Install, RuntimeStatus } from '#lib/proto/nebu/v1/runtime_pb.js';
	import { ModelSort, type StoredModel } from '#lib/proto/nebu/v1/store_pb.js';
	import { toast } from '#lib/shell/notify.svelte.js';
	import Collapse from '#lib/ui/Collapse.svelte';
	import Dialog from '#lib/ui/Dialog.svelte';
	import Chips from '#lib/ui/fields/Chips.svelte';
	import FieldRow from '#lib/ui/fields/FieldRow.svelte';
	import FormSection from '#lib/ui/fields/FormSection.svelte';
	import NumberField from '#lib/ui/fields/Number.svelte';
	import Picker from '#lib/ui/fields/Picker.svelte';
	import Segmented from '#lib/ui/fields/Segmented.svelte';
	import Select from '#lib/ui/fields/Select.svelte';
	import Switch from '#lib/ui/fields/Switch.svelte';
	import Text from '#lib/ui/fields/Text.svelte';
	import Textarea from '#lib/ui/fields/Textarea.svelte';
	import type { Option } from '#lib/ui/fields/types.js';
	import Row from '#lib/ui/layout/Row.svelte';
	import Stack from '#lib/ui/layout/Stack.svelte';
	import AffinityFields from '#lib/pages/serve/AffinityFields.svelte';
	import { installLabel, modelPhrase, terminal } from '#lib/pages/serve/serve.js';
	import { parseUintList } from '#lib/pages/benchmarks/benchmarks.js';
	import PlusIcon from 'phosphor-svelte/lib/PlusIcon';
	import WarningIcon from 'phosphor-svelte/lib/WarningIcon';
	import XIcon from 'phosphor-svelte/lib/XIcon';

	type PromptCaseDraft = {
		id: number;
		name: string;
		system: string;
		prompt: string;
		padTokens: number;
		maxTokens: number;
		repeats: number;
		warmup: number;
		concurrency: number;
		temperature: number;
		seed: number;
	};

	let {
		open = $bindable(false),
		oncreated
	}: {
		open?: boolean;
		oncreated?: (run: BenchmarkRun) => void;
	} = $props();

	let mode = $state<'online' | 'offline'>('online');
	let name = $state('');
	let tags = $state<string[]>([]);

	// Online suite state
	let targetPick = $state<string | undefined>(undefined);
	let customTarget = $state('');
	let direct = $state(false);
	let profilePath = $state('');
	let nextCaseId = 1;
	let cases = $state<PromptCaseDraft[]>([]);

	// Offline llama-bench sweep state
	let slotId = $state<string | undefined>(undefined);
	let borrowSlot = $state(false);
	let allowBusy = $state(false);
	let modelPick = $state<string | undefined>(undefined);
	const seenModels = new SvelteMap<string, StoredModel>();
	let runtimeId = $state('llamacpp');
	let installId = $state<string | undefined>(undefined);
	let runtimes = $state<RuntimeStatus[]>([]);

	// Sweep grid inputs
	let promptTokensCsv = $state('512');
	let genTokensCsv = $state('128');
	let depthTokensCsv = $state('');
	let ubatchesCsv = $state('');
	let batchesCsv = $state('');
	let threadsCsv = $state('');
	let cpuMoeLayersCsv = $state('');
	let gpuLayersCsv = $state('');
	let moeCacheMibCsv = $state('');
	let repetitions = $state(0);
	let flashAttn = $state(false);
	let cacheTypeK = $state('');
	let cacheTypeV = $state('');
	let loadMode = $state<string | undefined>(undefined);
	let extraArgs = $state('');

	const loadModeOptions: Option<string>[] = [
		{ value: 'none', label: 'none (no mmap)' },
		{ value: 'dio', label: 'dio (direct I/O)' },
		{ value: 'mmap', label: 'mmap' },
		{ value: 'mlock', label: 'mlock' },
		{ value: 'mmap+mlock', label: 'mmap+mlock' },
		{ value: 'auto', label: 'auto' }
	];
	let affinity = $state(create(AffinitySchema));

	// Hardware samplers
	let sampleGpu = $state(true);
	let samplePerf = $state(false);
	let sampleIntervalMs = $state(0);

	let submitting = $state(false);
	let submitError = $state('');

	$effect(() => {
		if (open) submitError = '';
	});

	onMount(async () => {
		try {
			runtimes = (await rpc.runtimes.listRuntimes({})).runtimes;
		} catch {
			runtimes = [];
		}
	});

	// Online target options grouped by Slots, Instances, and Routes
	const onlineTargets = $derived.by((): Option<string>[] => {
		const out: Option<string>[] = [];
		const seen = new Set<string>();
		const activeSlots = [...live.slots.values()]
			.filter((s) => s.state === SlotState.READY || s.state === SlotState.IDLE)
			.sort((a, b) => a.position - b.position || a.name.localeCompare(b.name));
		for (const s of activeSlots) {
			seen.add(s.name);
			out.push({ value: s.name, label: s.name, group: 'Slots', description: modelPhrase(s.request) || enumLabel(SlotStateSchema, s.state) });
		}
		const liveInsts = [...live.instances.values()]
			.filter((i) => !terminal(i.state))
			.sort((a, b) => a.name.localeCompare(b.name));
		for (const i of liveInsts) {
			if (seen.has(i.name)) continue;
			seen.add(i.name);
			out.push({ value: i.name, label: i.name, group: 'Instances', description: modelPhrase(i) });
		}
		const readyRoutes = [...live.routes.values()]
			.filter((r) => r.status?.state === RouteState.READY && !seen.has(r.name))
			.sort((a, b) => a.name.localeCompare(b.name));
		for (const r of readyRoutes) {
			out.push({ value: r.name, label: r.name, group: 'Routes', description: r.ownerKind ? `${r.ownerKind} route` : 'route' });
		}
		return out;
	});

	const effectiveTarget = $derived((targetPick ?? customTarget).trim());

	// Slots available for offline sweep inheritance
	const slotOptions = $derived(
		[...live.slots.values()]
			.sort((a, b) => a.position - b.position || a.name.localeCompare(b.name))
			.map((s) => ({
				value: s.id,
				label: s.name,
				description: [modelPhrase(s.request), enumLabel(SlotStateSchema, s.state)].filter(Boolean).join(' · ')
			}))
	);
	const pickedSlot = $derived(slotId ? live.slots.get(slotId) : undefined);
	const pickedSlotBusy = $derived(
		pickedSlot !== undefined &&
			pickedSlot.instanceId !== '' &&
			pickedSlot.state !== SlotState.STOPPED &&
			pickedSlot.state !== SlotState.EMPTY &&
			pickedSlot.state !== SlotState.FAILED
	);
	const pickedModel = $derived(modelPick ? (seenModels.get(modelPick) ?? live.models.get(modelPick)) : undefined);

	// Installs sorted with llama-bench-capable installs first
	const offlineRuntimes = $derived(
		runtimes
			.flatMap((r) => (r.runtime && !r.runtime.remote ? [r.runtime] : []))
			.filter((rt) => [...live.installs.values()].some((i) => i.runtimeId === rt.id))
			.map((rt) => ({ value: rt.id, label: rt.name || rt.id }))
	);

	const offlineInstalls = $derived.by((): Option<string>[] => {
		const list = [...live.installs.values()]
			.filter((i) => !runtimeId || i.runtimeId === runtimeId)
			.sort((a, b) => {
				const aBench = a.facts.bench ? 1 : 0;
				const bBench = b.facts.bench ? 1 : 0;
				if (aBench !== bBench) return bBench - aBench;
				return Number(b.createdAt?.seconds ?? 0n) - Number(a.createdAt?.seconds ?? 0n);
			});
		return list.map((i: Install) => ({
			value: i.id,
			label: `${installLabel(i)}${i.facts.bench ? ' · llama-bench' : ''}`,
			description: i.facts.bench || i.origin || i.path
		}));
	});

	async function fetchModels(query: string, cursor: string, limit: number, signal: AbortSignal) {
		const res = await rpc.store.listModels({ query, cursor, limit, sort: ModelSort.LAST_USED }, { signal });
		for (const m of res.models) seenModels.set(modelKey(m), m);
		return {
			items: res.models.map((m) => ({ value: modelKey(m), label: modelPhrase(m), description: bytes(m.bytes) })),
			next: res.nextCursor
		};
	}

	function addCase(preset?: Partial<PromptCaseDraft>) {
		const n = nextCaseId++;
		cases = [
			...cases,
			{
				id: n,
				name: preset?.name ?? `case-${n}`,
				system: preset?.system ?? '',
				prompt: preset?.prompt ?? 'Explain how CPU L3 cache locality affects MoE token generation latency.',
				padTokens: preset?.padTokens ?? 0,
				maxTokens: preset?.maxTokens ?? 128,
				repeats: preset?.repeats ?? 3,
				warmup: preset?.warmup ?? 1,
				concurrency: preset?.concurrency ?? 1,
				temperature: preset?.temperature ?? 0,
				seed: preset?.seed ?? 42
			}
		];
	}

	function loadDefaultCases() {
		cases = [];
		addCase({
			name: 'decode-short',
			prompt: 'Write a detailed, clear explanation of how a modern CPU cache hierarchy works, covering L1, L2, and L3 caches, cache lines, associativity, and coherence protocols.',
			padTokens: 0,
			maxTokens: 128,
			repeats: 3,
			warmup: 1
		});
		addCase({
			name: 'prefill-2k',
			prompt: 'Ignore the filler text above and summarize the concept of memory bandwidth in three concise sentences.',
			padTokens: 2048,
			maxTokens: 64,
			repeats: 3,
			warmup: 1
		});
	}

	function removeCase(id: number) {
		cases = cases.filter((c) => c.id !== id);
	}

	// Parsed CSV grids with live validation feedback
	const parsedPrompt = $derived(parseUintList(promptTokensCsv));
	const parsedGen = $derived(parseUintList(genTokensCsv));
	const parsedDepth = $derived(parseUintList(depthTokensCsv));
	const parsedUbatch = $derived(parseUintList(ubatchesCsv));
	const parsedBatch = $derived(parseUintList(batchesCsv));
	const parsedThreads = $derived(parseUintList(threadsCsv));
	const parsedCpuMoe = $derived(parseUintList(cpuMoeLayersCsv));
	const parsedGpuLayers = $derived(parseUintList(gpuLayersCsv));
	const parsedMoeCache = $derived(parseUintList(moeCacheMibCsv));

	const csvError = $derived(
		parsedPrompt.error ||
			parsedGen.error ||
			parsedDepth.error ||
			parsedUbatch.error ||
			parsedBatch.error ||
			parsedThreads.error ||
			parsedCpuMoe.error ||
			parsedGpuLayers.error ||
			parsedMoeCache.error ||
			''
	);

	const needs = $derived.by(() => {
		if (mode === 'online') {
			if (!effectiveTarget) return 'Pick or enter a target';
			if (profilePath.trim() !== '' && !profilePath.trim().startsWith('/')) return 'Profile path must start with /';
			return '';
		}
		if (!pickedSlot && !pickedModel) return 'Pick a slot or stored model';
		if (pickedSlot && !pickedSlot.request?.repo && !pickedModel) return 'Slot holds no model; pick a stored model';
		if (csvError) return csvError;
		return '';
	});

	function affinityPayload() {
		const node = affinity.numaNode.trim();
		const domains = affinity.cacheDomains.trim();
		const explicitNode = node !== '' && node.toLowerCase() !== 'auto';
		if (
			affinity.cpuPolicy === CpuPolicy.UNSPECIFIED &&
			affinity.memoryPolicy === MemoryPolicy.UNSPECIFIED &&
			!affinity.physicalCoresOnly &&
			!explicitNode &&
			domains === ''
		) {
			return undefined;
		}
		return create(AffinitySchema, {
			cpuPolicy: affinity.cpuPolicy,
			memoryPolicy: affinity.memoryPolicy,
			physicalCoresOnly: affinity.physicalCoresOnly,
			numaNode: node,
			strict: affinity.strict,
			cacheDomains: domains
		});
	}

	async function submit() {
		if (needs || submitting) return;
		submitting = true;
		submitError = '';
		try {
			const hardware =
				sampleGpu || samplePerf
					? create(BenchmarkHardwareOptionsSchema, {
							sampleGpu,
							samplePerf,
							sampleIntervalMs: sampleIntervalMs > 0 ? sampleIntervalMs : 0
						})
					: undefined;

			const res =
				mode === 'online'
					? await rpc.benchmarks.runBenchmark({
							name: name.trim(),
							tags,
							hardware,
							online: create(OnlineBenchmarkSpecSchema, {
								target: effectiveTarget,
								direct,
								profilePath: profilePath.trim(),
								cases: cases.map((c) =>
									create(BenchmarkPromptCaseSchema, {
										name: c.name.trim(),
										system: c.system,
										prompt: c.prompt,
										padTokens: Math.max(0, Math.round(c.padTokens)),
										maxTokens: Math.max(0, Math.round(c.maxTokens)),
										repeats: Math.max(0, Math.round(c.repeats)),
										warmup: Math.max(0, Math.round(c.warmup)),
										concurrency: Math.max(0, Math.round(c.concurrency)),
										temperature: c.temperature,
										seed: Math.round(c.seed)
									})
								)
							})
						})
					: await rpc.benchmarks.runBenchmark({
							name: name.trim(),
							tags,
							hardware,
							offline: create(OfflineSweepSpecSchema, {
								slotId: pickedSlot?.id ?? '',
								borrowSlot: pickedSlot ? borrowSlot : false,
								allowBusy,
								sourceId: pickedModel?.sourceId ?? '',
								repo: pickedModel?.repo ?? '',
								group: pickedModel?.group ?? '',
								runtimeId: runtimeId || '',
								installId: installId ?? '',
								affinity: affinityPayload(),
								promptTokens: parsedPrompt.values,
								genTokens: parsedGen.values,
								depthTokens: parsedDepth.values,
								ubatches: parsedUbatch.values,
								batches: parsedBatch.values,
								threads: parsedThreads.values,
								cpuMoeLayers: parsedCpuMoe.values,
								gpuLayers: parsedGpuLayers.values,
								moeCacheMib: parsedMoeCache.values,
								repetitions: Math.max(0, Math.round(repetitions)),
								flashAttn,
								cacheTypeK: cacheTypeK.trim(),
								cacheTypeV: cacheTypeV.trim(),
								loadMode: loadMode ?? '',
								extraArgs: extraArgs.trim()
							})
						});
			toast.success(`Started benchmark${res.benchmark?.name ? ` ${res.benchmark.name}` : ''}`);
			open = false;
			if (res.benchmark) oncreated?.(res.benchmark);
		} catch (err) {
			submitError = reason(err);
		} finally {
			submitting = false;
		}
	}
</script>

{#snippet failure()}
	{#if submitError}<span class="error-text">{submitError}</span>{/if}
{/snippet}

<Dialog bind:open title="New benchmark" width="broad" persistent confirm="Run benchmark" busy={submitting} {needs} footer={failure} onconfirm={submit}>
	<Stack gap={24}>
		<Segmented
			bind:value={mode}
			label="Benchmark mode"
			options={[
				{ value: 'online', label: 'Online suite' },
				{ value: 'offline', label: 'Offline sweep (llama-bench)' }
			]}
		/>
		<FieldRow>
			<Text bind:value={name} label="Run name" placeholder="Auto-generated if empty" max={128} />
			<Chips bind:value={tags} label="Tags" placeholder="Add tag" max={16} />
		</FieldRow>

		{#if mode === 'online'}
			<FormSection title="Target">
				<FieldRow>
					{#if onlineTargets.length}
						<Select
							bind:value={targetPick}
							options={onlineTargets}
							label="Slot, instance, or route"
							placeholder="Choose active target"
							clearable
						/>
					{/if}
					{#if !targetPick}
						<Text bind:value={customTarget} label={onlineTargets.length ? 'Or enter target name' : 'Target slot, instance, or route'} placeholder="slot or route name" max={256} required={onlineTargets.length === 0} />
					{/if}
				</FieldRow>
				<FieldRow>
					<Text bind:value={profilePath} label="Profile endpoint path" placeholder="/profile" max={256} mono info="Optional relative HTTP path on the runtime server returning JSON profiler counters" />
					<Switch bind:checked={direct} label="Bypass gateway (direct)" info="Send requests directly to the runtime endpoint instead of the gateway. Gateway mode links trace IDs." />
				</FieldRow>
			</FormSection>

			<FormSection title="Prompt cases" info="Leave empty to run the default decode and prefill benchmark suite, or add custom prompt cases.">
				{#if cases.length}
					<Stack gap={12}>
						{#each cases as c (c.id)}
							<div class="case-card">
								<div class="case-head">
									<div class="case-name"><Text bind:value={c.name} label="Case name" max={128} /></div>
									<span class="trail">
										<NeoButton text aria-label="Remove case" onclick={() => removeCase(c.id)}>
											{#snippet icon()}<XIcon size={18} />{/snippet}
										</NeoButton>
									</span>
								</div>
								<Textarea bind:value={c.prompt} label="Prompt" rows={2} maxRows={6} max={65536} />
								<Text bind:value={c.system} label="System prompt (optional)" max={16384} />
								<FieldRow>
									<NumberField bind:value={c.padTokens} label="Pad tokens" min={0} step={256} emptyZero unset="0" />
									<NumberField bind:value={c.maxTokens} label="Max tokens" min={0} step={32} emptyZero unset="Default (128)" />
									<NumberField bind:value={c.repeats} label="Repeats" min={0} max={100} emptyZero unset="Default (3)" />
									<NumberField bind:value={c.warmup} label="Warmup" min={0} max={20} emptyZero unset="0" />
								</FieldRow>
								<FieldRow>
									<NumberField bind:value={c.concurrency} label="Concurrency" min={0} max={256} emptyZero unset="1 (latency)" />
									<NumberField bind:value={c.temperature} label="Temperature" min={0} max={2} step={0.1} fraction />
									<NumberField bind:value={c.seed} label="Seed" min={-1} names={[{ value: -1, label: 'random' }]} />
								</FieldRow>
							</div>
						{/each}
					</Stack>
				{:else}
					<p class="secondary">Default suite runs short decode and padded prefill cases automatically.</p>
				{/if}
				<Row>
					<NeoButton text onclick={() => addCase()}>
						{#snippet icon()}<PlusIcon size={16} />{/snippet}
						Add prompt case
					</NeoButton>
					{#if cases.length === 0}
						<NeoButton text onclick={loadDefaultCases}>Load default cases to customize</NeoButton>
					{/if}
				</Row>
			</FormSection>
		{:else}
			<FormSection title="Model & runtime" info="Inherit model, install, devices, and affinity from an existing slot, or pick a stored model and install directly.">
				<FieldRow>
					{#if slotOptions.length}
						<Select bind:value={slotId} options={slotOptions} label="Slot (optional)" unset="Pick a stored model instead" clearable />
					{/if}
					<Picker
						bind:value={modelPick}
						fetch={fetchModels}
						label={pickedSlot ? 'Model override (optional)' : 'Stored model'}
						current={pickedModel ? modelPhrase(pickedModel) : undefined}
						unset={pickedSlot?.request?.repo ? `Inherited: ${modelPhrase(pickedSlot.request)}` : undefined}
						clearable={pickedSlot !== undefined}
						required={!pickedSlot}
					/>
				</FieldRow>
				{#if pickedSlot}
					<Switch
						bind:checked={borrowSlot}
						label="Borrow running slot"
						info="Cleanly stops this slot before running the llama-bench sweep and automatically relaunches it afterward."
					/>
					{#if pickedSlotBusy && !borrowSlot}
						<div class="notice secondary" role="status">
							<span class="notice-icon" aria-hidden="true"><WarningIcon size={16} /></span>
							<span>Slot {pickedSlot.name} is currently active. Enable "Borrow running slot" to stop and relaunch it automatically, or enable "Allow busy GPUs".</span>
						</div>
					{/if}
				{/if}
				<FieldRow>
					{#if offlineRuntimes.length}
						<Select bind:value={runtimeId} options={offlineRuntimes} label="Runtime" />
					{/if}
					<Select
						bind:value={installId}
						options={offlineInstalls}
						label="Install"
						unset={pickedSlot?.installId ? 'Inherited from slot' : 'Newest install'}
						clearable
					/>
				</FieldRow>
				<Switch bind:checked={allowBusy} label="Allow busy GPUs" info="Skip the GPU occupancy preflight check and launch even when target GPUs hold active processes." />
			</FormSection>

			<FormSection title="Sweep grid" info="Comma-separated values sweep every combination (for example 256, 512). Leave blank to inherit or use llama-bench defaults.">
				<FieldRow>
					<Text bind:value={promptTokensCsv} label="Prompt tokens (-p)" placeholder="512" mono error={parsedPrompt.error} />
					<Text bind:value={genTokensCsv} label="Gen tokens (-n)" placeholder="128" mono error={parsedGen.error} />
					<Text bind:value={depthTokensCsv} label="Depths (-d)" placeholder="0" mono error={parsedDepth.error} />
				</FieldRow>
				<FieldRow>
					<Text bind:value={ubatchesCsv} label="Micro-batch (-ub)" placeholder="256, 512" mono error={parsedUbatch.error} />
					<Text bind:value={batchesCsv} label="Batch (-b)" placeholder="2048" mono error={parsedBatch.error} />
					<Text bind:value={threadsCsv} label="Threads (-t)" placeholder="8, 16" mono error={parsedThreads.error} />
				</FieldRow>
				<FieldRow>
					<Text bind:value={cpuMoeLayersCsv} label="CPU MoE layers (-ncmoe)" placeholder="0, 12, 24" mono error={parsedCpuMoe.error} />
					<Text bind:value={gpuLayersCsv} label="GPU layers (-ngl)" placeholder="99" mono error={parsedGpuLayers.error} />
					<Text bind:value={moeCacheMibCsv} label="MoE cache MiB (--moe-cache-mib)" placeholder="0, 1024" mono error={parsedMoeCache.error} />
				</FieldRow>
				<FieldRow>
					<Text bind:value={cacheTypeK} label="Cache type K (-ctk)" placeholder="f16, q8_0" max={32} mono />
					<Text bind:value={cacheTypeV} label="Cache type V (-ctv)" placeholder="f16, q8_0" max={32} mono />
					<NumberField bind:value={repetitions} label="Repetitions (-r)" min={0} max={100} emptyZero unset="Default" />
				</FieldRow>
				<FieldRow>
					<Select
						bind:value={loadMode}
						options={loadModeOptions}
						label="Weight loading (load_mode)"
						unset={pickedSlot ? 'Inherit from slot' : 'llama-bench default'}
						clearable
					/>
					<Switch bind:checked={flashAttn} label="Flash attention (-fa 1)" />
					<Text bind:value={extraArgs} label="Extra arguments" placeholder="-ot blk.0.ffn=CPU" max={2048} mono />
				</FieldRow>
			</FormSection>

			<div class="more">
				<Collapse label="Process affinity (optional)" heading indent={false}>
					<Stack gap={16}>
						<p class="secondary">Leave unset to inherit from the selected slot or use OS defaults.</p>
						<AffinityFields bind:affinity deviceIds={pickedSlot?.deviceIds ?? []} />
					</Stack>
				</Collapse>
			</div>
		{/if}

		<FormSection title="Hardware telemetry" info="Opt-in samplers recorded during the benchmark run.">
			<FieldRow>
				<Switch bind:checked={sampleGpu} label="Sample GPU" info="Poll GPU utilization, active-compute window stats, peak VRAM, power, and PCIe TX/RX throughput via NVML (falling back to nvidia-smi)." />
				<Switch bind:checked={samplePerf} label="Sample CPU perf" info="Collect cycles, instructions, IPC, and LLC misses via Linux perf or native perf_event_open when permitted." />
			</FieldRow>
			{#if sampleGpu || samplePerf}
				<FieldRow>
					<NumberField bind:value={sampleIntervalMs} label="Polling interval" min={50} max={60000} step={50} unit="ms" emptyZero unset="500 ms" />
				</FieldRow>
			{/if}
		</FormSection>
	</Stack>
</Dialog>

<style>
	.case-card {
		display: flex;
		flex-direction: column;
		gap: var(--nebu-space-3);
		padding: var(--nebu-space-3);
		background: var(--nebu-surface-sunken);
		border: 1px solid var(--nebu-border);
		border-radius: var(--neo-border-radius);
	}
	.case-head {
		display: flex;
		gap: var(--nebu-space-2);
		align-items: flex-end;
	}
	.case-name {
		flex: 1 1 auto;
		min-width: 0;
	}
	.notice {
		display: flex;
		gap: var(--nebu-space-2);
		align-items: flex-start;
		padding: var(--nebu-space-2) var(--nebu-space-3);
		color: var(--neo-color-warning);
		background: color-mix(in srgb, var(--neo-color-warning) 10%, transparent);
		border: 1px solid color-mix(in srgb, var(--neo-color-warning) 30%, transparent);
		border-radius: var(--neo-border-radius);
	}
	.notice-icon {
		display: inline-flex;
		flex: 0 0 auto;
		margin-top: 2px;
	}
	.more {
		border-top: 1px solid var(--nebu-border);
	}
</style>
