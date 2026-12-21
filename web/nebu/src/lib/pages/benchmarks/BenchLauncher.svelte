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
		OnlineSweepCandidateSchema,
		type BenchmarkRun,
		type PreviewBenchmarkResponse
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
	import MultiSelect from '#lib/ui/fields/MultiSelect.svelte';
	import NumberField from '#lib/ui/fields/Number.svelte';
	import Picker from '#lib/ui/fields/Picker.svelte';
	import Segmented from '#lib/ui/fields/Segmented.svelte';
	import Select from '#lib/ui/fields/Select.svelte';
	import Switch from '#lib/ui/fields/Switch.svelte';
	import Text from '#lib/ui/fields/Text.svelte';
	import Textarea from '#lib/ui/fields/Textarea.svelte';
	import { fieldTip } from '#lib/ui/fields/tip.js';
	import type { Option } from '#lib/ui/fields/types.js';
	import Row from '#lib/ui/layout/Row.svelte';
	import Stack from '#lib/ui/layout/Stack.svelte';
	import AffinityFields from '#lib/pages/serve/AffinityFields.svelte';
	import { installLabel, modelPhrase, terminal } from '#lib/pages/serve/serve.js';
	import { parseKeyValueMap, parseUintList } from '#lib/pages/benchmarks/benchmarks.js';
	import KeyRows from '#lib/ui/KeyRows.svelte';
	import Screen from '#lib/ui/Screen.svelte';
	import EyeIcon from 'phosphor-svelte/lib/EyeIcon';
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
	type CandidateDraft = {
		id: number;
		name: string;
		installId: string;
		paramsText: string;
		args: string;
	};
	let targetPick = $state<string | undefined>(undefined);
	let customTarget = $state('');
	let direct = $state(false);
	let uncached = $state(false);
	let drainFirst = $state(false);
	let profilePath = $state('');
	let nextCaseId = 1;
	let cases = $state<PromptCaseDraft[]>([]);
	let nextCandId = 1;
	let candidates = $state<CandidateDraft[]>([]);

	// Offline llama-bench sweep state
	let slotId = $state<string | undefined>(undefined);
	let inheritSlot = $state(true);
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
	let warmupRepetitions = $state(0);
	let warmupDurationMs = $state(0);
	let flashAttnMode = $state<string>('');
	let kvOffload = $state<string>('');
	let opOffload = $state<string>('');
	let repack = $state<string>('');
	let cacheTypeK = $state('');
	let cacheTypeV = $state('');
	let loadModes = $state<string[]>([]);
	let extraArgs = $state('');

	const loadModeOptions: Option<string>[] = [
		{ value: 'none', label: 'none' },
		{ value: 'dio', label: 'dio' },
		{ value: 'mmap', label: 'mmap' },
		{ value: 'mlock', label: 'mlock' },
		{ value: 'mmap+mlock', label: 'mmap+mlock' },
		{ value: 'auto', label: 'auto' }
	];
	const tristateOptions: Option<string>[] = [
		{ value: '', label: 'Default' },
		{ value: 'on', label: 'On' },
		{ value: 'off', label: 'Off' }
	];
	let affinity = $state(create(AffinitySchema));

	// Hardware samplers
	let sampleGpu = $state(true);
	let samplePerf = $state(false);
	let sampleIntervalMs = $state(0);
	const telemetryCaps = $derived(live.host?.telemetry);
	const perfBlockedNotice = $derived.by(() => {
		if (!samplePerf || !telemetryCaps || telemetryCaps.perfAvailable) return '';
		return telemetryCaps.perfUnavailableReason || 'Linux perf counters unavailable on this host.';
	});
	const advancedSweepCount = $derived(
		[
			depthTokensCsv.trim(),
			threadsCsv.trim(),
			moeCacheMibCsv.trim(),
			cacheTypeK.trim(),
			cacheTypeV.trim(),
			repetitions > 0 ? '1' : '',
			warmupRepetitions > 0 ? '1' : '',
			warmupDurationMs > 0 ? '1' : '',
			loadModes.length > 0 ? '1' : '',
			flashAttnMode,
			kvOffload,
			opOffload,
			repack,
			extraArgs.trim()
		].filter(Boolean).length
	);
	const advancedSweepNote = $derived(advancedSweepCount > 0 ? `${advancedSweepCount} set` : undefined);

	let submitting = $state(false);
	let submitError = $state('');
	let previewing = $state(false);
	let previewError = $state('');
	let previewResult = $state<PreviewBenchmarkResponse | undefined>(undefined);
	let previewSignature = $state('');

	$effect(() => {
		if (open) {
			submitError = '';
			previewError = '';
			previewResult = undefined;
			previewSignature = '';
		}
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

	function addCandidate() {
		const n = nextCandId++;
		candidates = [...candidates, { id: n, name: `cand-${n}`, installId: '', paramsText: '', args: '' }];
	}

	function removeCandidate(id: number) {
		candidates = candidates.filter((c) => c.id !== id);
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

	function buildPayload() {
		const hardware =
			sampleGpu || samplePerf
				? create(BenchmarkHardwareOptionsSchema, {
						sampleGpu,
						samplePerf,
						sampleIntervalMs: sampleIntervalMs > 0 ? sampleIntervalMs : 0
					})
				: undefined;

		if (mode === 'online') {
			return {
				name: name.trim(),
				tags,
				hardware,
				online: create(OnlineBenchmarkSpecSchema, {
					target: effectiveTarget,
					direct,
					uncached: uncached || candidates.length > 0,
					drainFirst,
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
					),
					candidates: candidates.map((cand) =>
						create(OnlineSweepCandidateSchema, {
							name: cand.name.trim(),
							installId: cand.installId.trim(),
							params: parseKeyValueMap(cand.paramsText),
							args: cand.args.trim()
						})
					)
				})
			};
		}
		return {
			name: name.trim(),
			tags,
			hardware,
			offline: create(OfflineSweepSpecSchema, {
				slotId: pickedSlot?.id ?? '',
				inheritSlot: pickedSlot ? inheritSlot : undefined,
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
				warmupRepetitions: warmupDurationMs > 0 ? 0 : Math.max(0, Math.round(warmupRepetitions)),
				warmupDurationMs: Math.max(0, Math.round(warmupDurationMs)),
				flashAttn: flashAttnMode === 'on',
				flashAttnMode,
				kvOffload,
				opOffload,
				repack,
				cacheTypeK: cacheTypeK.trim(),
				cacheTypeV: cacheTypeV.trim(),
				loadModes,
				extraArgs: extraArgs.trim()
			})
		};
	}

	const currentPayloadSignature = $derived.by(() => {
		try {
			return JSON.stringify(buildPayload(), (_, v) => (typeof v === 'bigint' ? v.toString() : v));
		} catch {
			return '';
		}
	});
	const previewStale = $derived(
		previewResult !== undefined && previewSignature !== '' && previewSignature !== currentPayloadSignature
	);

	async function runPreview() {
		if (needs || previewing) return;
		previewing = true;
		previewError = '';
		const sig = currentPayloadSignature;
		try {
			previewResult = await rpc.benchmarks.previewBenchmark(buildPayload());
			previewSignature = sig;
		} catch (err) {
			previewError = reason(err);
			previewResult = undefined;
			previewSignature = '';
		} finally {
			previewing = false;
		}
	}

	async function submit() {
		if (needs || submitting) return;
		submitting = true;
		submitError = '';
		try {
			const res = await rpc.benchmarks.runBenchmark(buildPayload());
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
	<Row>
		<NeoButton text disabled={Boolean(needs) || previewing} onclick={runPreview}>
			{#snippet icon()}<EyeIcon size={16} />{/snippet}
			{previewing ? 'Previewing…' : 'Preview'}
		</NeoButton>
		{#if submitError}<span class="error-text">{submitError}</span>{/if}
	</Row>
{/snippet}

<Dialog bind:open title="New benchmark" width="broad" persistent confirm="Run benchmark" busy={submitting} {needs} footer={failure} onconfirm={submit}>
	<div class="bench-form">
		<FormSection>
			<Segmented
				bind:value={mode}
				label="Mode"
				info={fieldTip('kind', 'Benchmark live serving endpoint or offline llama-bench')}
				options={[
					{ value: 'online', label: 'Online suite' },
					{ value: 'offline', label: 'Offline sweep' }
				]}
			/>
			<FieldRow>
				<Text bind:value={name} label="Run name" info={fieldTip('name', 'Label for this run; auto-generated when empty')} placeholder="Auto" max={128} />
				<Chips bind:value={tags} label="Tags" info={fieldTip('tags', 'Labels for filtering and grouping benchmark runs')} placeholder="Add tag" max={16} />
			</FieldRow>
		</FormSection>

		{#if mode === 'online'}
			<FormSection title="Target">
				<FieldRow>
					{#if onlineTargets.length}
						<Select
							bind:value={targetPick}
							options={onlineTargets}
							label="Target"
							info={fieldTip('online.target', 'Active slot, instance, or route to benchmark')}
							placeholder="Choose target"
							clearable
						/>
					{/if}
					{#if !targetPick}
						<Text bind:value={customTarget} label={onlineTargets.length ? 'Custom target' : 'Target'} info={fieldTip('online.target', 'Slot, instance, or route name')} placeholder="slot or route name" max={256} required={onlineTargets.length === 0} />
					{/if}
				</FieldRow>
				<FieldRow>
					<Text bind:value={profilePath} label="Profile endpoint" info={fieldTip('online.profile_path', 'Relative runtime HTTP path returning JSON profiler counters')} placeholder="/profile" max={256} mono />
					<Switch bind:checked={direct} label="Direct endpoint" info={fieldTip('online.direct', 'Send requests directly to runtime, bypassing gateway')} />
					<Switch bind:checked={uncached} label="Uncached prompts" info={fieldTip('online.uncached', 'Disable prompt caching with unique per-request nonces')} />
				</FieldRow>
			</FormSection>

			<FormSection title="Prompt cases" info={fieldTip('online.cases', 'Custom prompts; empty runs default decode and prefill suite')}>
				{#if cases.length}
					<Stack gap={12}>
						{#each cases as c (c.id)}
							<div class="case-card">
								<div class="case-head">
									<div class="case-name"><Text bind:value={c.name} label="Case name" info={fieldTip('case.name', 'Identifier shown in trial results')} max={128} /></div>
									<span class="trail">
										<NeoButton text aria-label="Remove case" onclick={() => removeCase(c.id)}>
											{#snippet icon()}<XIcon size={18} />{/snippet}
										</NeoButton>
									</span>
								</div>
								<Textarea bind:value={c.prompt} label="Prompt" info={fieldTip('case.prompt', 'User prompt sent for this benchmark case')} rows={2} maxRows={6} max={65536} />
								<Text bind:value={c.system} label="System prompt" info={fieldTip('case.system', 'Optional system message prepended to prompt')} max={16384} />
								<FieldRow>
									<NumberField bind:value={c.padTokens} label="Pad tokens" info={fieldTip('case.pad_tokens', 'Synthetic prompt prefix tokens to test prefill')} min={0} step={256} emptyZero unset="0" />
									<NumberField bind:value={c.maxTokens} label="Max tokens" info={fieldTip('case.max_tokens', 'Maximum output tokens generated per request')} min={0} step={32} emptyZero unset="Default (128)" />
								</FieldRow>
								<FieldRow>
									<NumberField bind:value={c.repeats} label="Repeats" info={fieldTip('case.repeats', 'Measured request repetitions per case')} min={0} max={100} emptyZero unset="Default (3)" />
									<NumberField bind:value={c.warmup} label="Warmup" info={fieldTip('case.warmup', 'Unmeasured warmup requests before timing')} min={0} max={20} emptyZero unset="0" />
								</FieldRow>
								<FieldRow>
									<NumberField bind:value={c.concurrency} label="Concurrency" info={fieldTip('case.concurrency', 'Parallel in-flight requests per case')} min={0} max={256} emptyZero unset="1" />
									<NumberField bind:value={c.temperature} label="Temperature" info={fieldTip('case.temperature', 'Sampling temperature for generated tokens')} min={0} max={2} step={0.1} fraction />
									<NumberField bind:value={c.seed} label="Seed" info={fieldTip('case.seed', 'Random seed for reproducible sampling')} min={-1} names={[{ value: -1, label: 'random' }]} />
								</FieldRow>
							</div>
						{/each}
					</Stack>
				{/if}
				<Row>
					<NeoButton text onclick={() => addCase()}>
						{#snippet icon()}<PlusIcon size={16} />{/snippet}
						Add prompt case
					</NeoButton>
					{#if cases.length === 0}
						<NeoButton text onclick={loadDefaultCases}>Load defaults</NeoButton>
					{/if}
				</Row>
			</FormSection>

			<div class="areas">
				<Collapse
					label="Sweep candidates"
					info={fieldTip('online.candidates', 'Candidate configs swapped sequentially onto slot and restored')}
					note={candidates.length ? String(candidates.length) : undefined}
					heading
					indent={false}
				>
					<div class="area-body">
						{#if candidates.length}
							<Switch bind:checked={drainFirst} label="Drain before candidate" info={fieldTip('online.drain_first', 'Stop current instance before launching each candidate')} />
							<Stack gap={12}>
								{#each candidates as cand (cand.id)}
									<div class="case-card">
										<div class="case-head">
											<div class="case-name"><Text bind:value={cand.name} label="Candidate name" info={fieldTip('candidate.name', 'Label for this sweep candidate')} max={128} /></div>
											<span class="trail">
												<NeoButton text aria-label="Remove candidate" onclick={() => removeCandidate(cand.id)}>
													{#snippet icon()}<XIcon size={18} />{/snippet}
												</NeoButton>
											</span>
										</div>
										<FieldRow>
											<Text bind:value={cand.paramsText} label="Param overrides" info={fieldTip('candidate.params', 'Comma-separated key=value runtime parameter overrides')} placeholder="n_ubatch=1024, n_cpu_moe=12" mono />
											<Text bind:value={cand.installId} label="Install" info={fieldTip('candidate.install_id', 'Override runtime install ID for candidate')} placeholder="Keep slot install" mono />
										</FieldRow>
										<Text bind:value={cand.args} label="Extra arguments" info={fieldTip('candidate.args', 'Additional CLI arguments for candidate')} placeholder="--flash-attn on" mono />
									</div>
								{/each}
							</Stack>
						{/if}
						<Row>
							<NeoButton text onclick={addCandidate}>
								{#snippet icon()}<PlusIcon size={16} />{/snippet}
								Add candidate
							</NeoButton>
						</Row>
					</div>
				</Collapse>
			</div>
		{:else}
			<FormSection title="Model & runtime" info={fieldTip('offline.target', 'Inherit from slot or pick model and runtime directly')}>
				<FieldRow>
					{#if slotOptions.length}
						<Select bind:value={slotId} options={slotOptions} label="Slot" info={fieldTip('offline.slot_id', 'Slot to inherit model, install, and settings from')} unset="None" clearable />
					{/if}
					<Picker
						bind:value={modelPick}
						fetch={fetchModels}
						label={pickedSlot ? 'Model override' : 'Model'}
						info={fieldTip('offline.model', 'Stored model weights to benchmark')}
						current={pickedModel ? modelPhrase(pickedModel) : undefined}
						unset={pickedSlot?.request?.repo ? `Inherited: ${modelPhrase(pickedSlot.request)}` : undefined}
						clearable={pickedSlot !== undefined}
						required={!pickedSlot}
					/>
				</FieldRow>
				{#if pickedSlot}
					<FieldRow>
						<Switch bind:checked={inheritSlot} label="Inherit slot settings" info={fieldTip('offline.inherit_slot', 'Translate slot params, env, and placement to llama-bench')} />
						<Switch bind:checked={borrowSlot} label="Borrow running slot" info={fieldTip('offline.borrow_slot', 'Stop slot before sweep and relaunch afterward')} />
					</FieldRow>
					{#if pickedSlotBusy && !borrowSlot}
						<div class="notice secondary" role="status">
							<span class="notice-icon" aria-hidden="true"><WarningIcon size={16} /></span>
							<span>Slot {pickedSlot.name} is active — enable Borrow running slot or Allow busy GPUs.</span>
						</div>
					{/if}
				{/if}
				<FieldRow>
					{#if offlineRuntimes.length}
						<Select bind:value={runtimeId} options={offlineRuntimes} label="Runtime" info={fieldTip('offline.runtime_id', 'Local runtime providing the benchmark binary')} />
					{/if}
					<Select
						bind:value={installId}
						options={offlineInstalls}
						label="Install"
						info={fieldTip('offline.install_id', 'Specific install binary; defaults to newest or slot install')}
						unset={pickedSlot?.installId ? 'Inherited from slot' : 'Newest install'}
						clearable
					/>
				</FieldRow>
				<Switch bind:checked={allowBusy} label="Allow busy GPUs" info={fieldTip('offline.allow_busy', 'Run even when target GPUs hold active processes')} />
			</FormSection>

			<FormSection title="Sweep grid" info={fieldTip('offline.sweep', 'Comma-separated values sweep every combination')}>
				<FieldRow>
					<Text bind:value={promptTokensCsv} label="Prompt tokens" info={fieldTip('-p', 'Prompt token counts to sweep, comma-separated')} placeholder="512" mono error={parsedPrompt.error} />
					<Text bind:value={genTokensCsv} label="Gen tokens" info={fieldTip('-n', 'Generated token counts to sweep, comma-separated')} placeholder="128" mono error={parsedGen.error} />
				</FieldRow>
				<FieldRow>
					<Text bind:value={batchesCsv} label="Batch" info={fieldTip('-b', 'Logical batch sizes to sweep, comma-separated')} placeholder="2048" mono error={parsedBatch.error} />
					<Text bind:value={ubatchesCsv} label="Micro-batch" info={fieldTip('-ub', 'Physical micro-batch sizes to sweep, comma-separated')} placeholder="256, 512" mono error={parsedUbatch.error} />
				</FieldRow>
				<FieldRow>
					<Text bind:value={gpuLayersCsv} label="GPU layers" info={fieldTip('-ngl', 'Layers offloaded to GPU, comma-separated')} placeholder="99" mono error={parsedGpuLayers.error} />
					<Text bind:value={cpuMoeLayersCsv} label="CPU MoE layers" info={fieldTip('-ncmoe', 'Expert layers kept on CPU, comma-separated')} placeholder="0, 12, 24" mono error={parsedCpuMoe.error} />
				</FieldRow>
				<Collapse label="Advanced sweep" note={advancedSweepNote} quiet indent={false}>
					<div class="sub-fields">
						<FieldRow>
							<Text bind:value={depthTokensCsv} label="Depths" info={fieldTip('-d', 'KV cache context depths before prompt, comma-separated')} placeholder="0" mono error={parsedDepth.error} />
							<Text bind:value={threadsCsv} label="Threads" info={fieldTip('-t', 'CPU thread counts to sweep, comma-separated')} placeholder="8, 16" mono error={parsedThreads.error} />
						</FieldRow>
						<FieldRow>
							<Text bind:value={moeCacheMibCsv} label="MoE cache" info={fieldTip('--moe-cache-mib', 'Device MoE cache sizes in MiB, comma-separated')} placeholder="0, 1024" mono error={parsedMoeCache.error} />
							<MultiSelect
								bind:value={loadModes}
								options={loadModeOptions}
								label="Weight loading"
								info={fieldTip('load_modes', 'Weight loading strategies to sweep')}
								placeholder={pickedSlot && inheritSlot ? 'Inherit from slot' : 'Default'}
							/>
						</FieldRow>
						<FieldRow>
							<Text bind:value={cacheTypeK} label="Cache type K" info={fieldTip('-ctk', 'Key cache quantization types, comma-separated')} placeholder="f16, q8_0" max={32} mono />
							<Text bind:value={cacheTypeV} label="Cache type V" info={fieldTip('-ctv', 'Value cache quantization types, comma-separated')} placeholder="f16, q8_0" max={32} mono />
						</FieldRow>
						<FieldRow>
							<NumberField bind:value={repetitions} label="Repetitions" info={fieldTip('-r', 'Measured repetitions per sweep point')} min={0} max={100} emptyZero unset="Default (5)" />
							<NumberField
								bind:value={warmupRepetitions}
								label="Warmup repetitions"
								info={fieldTip('warmup_repetitions', warmupDurationMs > 0 ? 'Ignored while warmup duration is set' : 'Unmeasured warmup runs discarded before timing')}
								min={0}
								max={20}
								emptyZero
								unset="None"
								disabled={warmupDurationMs > 0}
							/>
						</FieldRow>
						<FieldRow>
							<NumberField bind:value={warmupDurationMs} label="Warmup duration" info={fieldTip('warmup_duration_ms', 'Pre-run warmup duration, overrides warmup reps')} min={0} max={600000} step={1000} unit="ms" emptyZero unset="None" />
							<Segmented bind:value={flashAttnMode} label="Flash attention" info={fieldTip('-fa', 'Flash attention mode for benchmark points')} options={tristateOptions} />
						</FieldRow>
						<FieldRow>
							<Select bind:value={kvOffload} options={tristateOptions} label="KV offload" info={fieldTip('kv_offload', 'Keep KV cache on device')} />
							<Select bind:value={opOffload} options={tristateOptions} label="Op offload" info={fieldTip('op_offload', 'Run host tensor operations on device')} />
							<Select bind:value={repack} options={tristateOptions} label="Repack" info={fieldTip('repack', 'Repack weights for CPU backend kernels')} />
						</FieldRow>
						<Text bind:value={extraArgs} label="Extra arguments" info={fieldTip('extra_args', 'Additional CLI flags passed to llama-bench')} placeholder="-ot blk.0.ffn=CPU" max={2048} mono />
					</div>
				</Collapse>
			</FormSection>

			<div class="areas">
				<Collapse label="Process affinity" info={fieldTip('offline.affinity', 'CPU and NUMA pinning; inherits slot when unset')} heading indent={false}>
					<div class="area-body">
						<AffinityFields bind:affinity deviceIds={pickedSlot?.deviceIds ?? []} />
					</div>
				</Collapse>
			</div>
		{/if}

		<FormSection title="Hardware telemetry" info={fieldTip('hardware', 'Opt-in hardware samplers recorded during benchmark')}>
			<FieldRow>
				<Switch bind:checked={sampleGpu} label="Sample GPU" info={fieldTip('hardware.sample_gpu', 'Poll GPU utilization, VRAM, power, clocks, and PCIe')} />
				<Switch bind:checked={samplePerf} label="Sample CPU perf" info={fieldTip('hardware.sample_perf', 'Collect CPU cycles, IPC, and LLC misses via perf')} />
			</FieldRow>
			{#if perfBlockedNotice}
				<div class="notice secondary" role="status">
					<span class="notice-icon" aria-hidden="true"><WarningIcon size={16} /></span>
					<span>CPU perf unavailable: {perfBlockedNotice}</span>
				</div>
			{/if}
			{#if sampleGpu || samplePerf}
				<FieldRow>
					<NumberField bind:value={sampleIntervalMs} label="Polling interval" info={fieldTip('hardware.sample_interval_ms', 'Interval between hardware telemetry samples')} min={50} max={60000} step={50} unit="ms" emptyZero unset="500 ms" />
				</FieldRow>
			{/if}
		</FormSection>

		{#if previewError}
			<p class="error-text">{previewError}</p>
		{/if}
		{#if previewResult}
			<FormSection title="Execution preview" info={fieldTip('preview', 'Resolved command and plan without starting a run')}>
				{#if previewStale}
					<div class="notice secondary" role="status">
						<span class="notice-icon" aria-hidden="true"><WarningIcon size={16} /></span>
						<span>Preview outdated — click Preview to refresh.</span>
					</div>
				{/if}
				<KeyRows
					dense
					rows={[
						{ label: 'binary', value: previewResult.binary, mono: true },
						{ label: 'runtime / install', value: [previewResult.runtimeId, previewResult.installId].filter(Boolean).join(' · '), mono: true },
						{
							label: 'sweep points',
							value:
								previewResult.repetitionsPerPoint > 0 &&
								previewResult.totalPoints * previewResult.repetitionsPerPoint === previewResult.totalRepetitions
									? `${previewResult.totalPoints} points × ${previewResult.repetitionsPerPoint} reps (${previewResult.totalRepetitions} total)`
									: `${previewResult.totalPoints} points (${previewResult.totalRepetitions} total runs, varying reps/point)`
						},
						{ label: 'devices', value: previewResult.deviceIds.join(', '), mono: true },
						{ label: 'GPUs busy', value: previewResult.gpusBusy ? 'yes' : 'no', color: previewResult.gpusBusy ? 'warning' : undefined },
						{ label: 'warmup', value: previewResult.effectiveWarmupStrategy, mono: true },
						{ label: 'parity', value: previewResult.parity ? `${previewResult.parity.inherited.length} inherited · ${previewResult.parity.overridden.length} overridden · ${previewResult.parity.omitted.length} omitted` : '' },
						{ label: 'affinity preview', value: [previewResult.affinityPreview?.targetNodesRange ? `nodes ${previewResult.affinityPreview.targetNodesRange}` : '', previewResult.affinityPreview?.targetCpusRange ? `CPUs ${previewResult.affinityPreview.targetCpusRange}` : ''].filter(Boolean).join(' · '), mono: true }
					]}
				/>
				{#if previewResult.commands.length}
					<Screen><pre class="preview-cmd">{previewResult.commands.join('\n')}</pre></Screen>
				{:else if previewResult.command.length}
					<Screen><pre class="preview-cmd">{previewResult.command.join(' ')}</pre></Screen>
				{/if}
				{#if previewResult.warnings.length}
					<Stack gap={8}>
						{#each previewResult.warnings as w, i (`${i}:${w}`)}
							<div class="notice secondary" role="status">
								<span class="notice-icon" aria-hidden="true"><WarningIcon size={16} /></span>
								<span>{w}</span>
							</div>
						{/each}
					</Stack>
				{/if}
			</FormSection>
		{/if}
	</div>
</Dialog>

<style>
	.bench-form {
		display: flex;
		flex-direction: column;
		gap: var(--nebu-space-4);
		min-width: 0;
	}
	.areas {
		display: flex;
		flex-direction: column;
		min-width: 0;
		border-top: 1px solid var(--nebu-border);
	}
	.areas + :global(.form-section) {
		padding-top: var(--nebu-space-4);
		border-top: 1px solid var(--nebu-border);
	}
	.area-body {
		display: flex;
		flex-direction: column;
		gap: var(--nebu-space-3);
		padding-top: var(--nebu-space-2);
		min-width: 0;
	}
	.sub-fields {
		display: flex;
		flex-direction: column;
		gap: var(--nebu-space-3);
		padding-top: var(--nebu-space-2);
		min-width: 0;
	}
	.sub-fields > :global(* + *) {
		padding-top: var(--nebu-space-3);
		border-top: 1px solid color-mix(in srgb, var(--nebu-border) 42%, transparent);
	}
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
	.preview-cmd {
		margin: 0;
		white-space: pre-wrap;
		overflow-wrap: anywhere;
		font-size: var(--nebu-text-caption);
	}
</style>
