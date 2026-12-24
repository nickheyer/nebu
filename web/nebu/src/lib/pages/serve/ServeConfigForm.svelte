<script lang="ts">
	import { create } from '@bufbuild/protobuf';
	import { onDestroy, onMount, untrack } from 'svelte';
	import { SvelteMap } from 'svelte/reactivity';
	import { Code } from '@connectrpc/connect';
	import { NeoButton } from '#lib/neo/buttons/index.js';
	import { isCancel, isCode, reason, rpc } from '#lib/api/transport.js';
	import { bytes, enumLabel, tokensPerSecond } from '#lib/format.js';
	import { live, modelKey } from '#lib/live/events.svelte.js';
	import { AffinitySchema, CpuPolicy, MemoryPolicy, type Affinity } from '#lib/proto/nebu/v1/affinity_pb.js';
	import { PlanProfile, Shape, ShapeSchema, type MemoryPlan, type ParamState, type Part } from '#lib/proto/nebu/v1/estimate_pb.js';
	import { EventKind } from '#lib/proto/nebu/v1/event_pb.js';
	import { PolicySchema, ProfileSchema, type Policy, type Profile } from '#lib/proto/nebu/v1/gateway_pb.js';
	import { RunRequestSchema, type RunRequest } from '#lib/proto/nebu/v1/instance_pb.js';
	import type { FormationPlan } from '#lib/proto/nebu/v1/mesh_pb.js';
	import { ModelKind } from '#lib/proto/nebu/v1/model_pb.js';
	import type { RuntimeStatus } from '#lib/proto/nebu/v1/runtime_pb.js';
	import { SlotAliasSchema, type Slot, type SlotAlias } from '#lib/proto/nebu/v1/slot_pb.js';
	import { ModelSort, type StoredModel } from '#lib/proto/nebu/v1/store_pb.js';
	import { toast } from '#lib/shell/notify.svelte.js';
	import { catalog } from '#lib/state/catalog.svelte.js';

	import Collapse from '#lib/ui/Collapse.svelte';
	import Dot from '#lib/ui/Dot.svelte';
	import Empty from '#lib/ui/Empty.svelte';
	import ListRow from '#lib/ui/ListRow.svelte';
	import MemoryBars from '#lib/ui/MemoryBars.svelte';
	import RowAction from '#lib/ui/RowAction.svelte';
	import Screen from '#lib/ui/Screen.svelte';
	import Skeleton from '#lib/ui/Skeleton.svelte';
	import StateWord from '#lib/ui/StateWord.svelte';
	import Tip from '#lib/ui/Tip.svelte';
	import Checklist from '#lib/ui/fields/Checklist.svelte';
	import Duration from '#lib/ui/fields/Duration.svelte';
	import FieldLabel from '#lib/ui/fields/FieldLabel.svelte';
	import FieldRow from '#lib/ui/fields/FieldRow.svelte';
	import FormSection from '#lib/ui/fields/FormSection.svelte';
	import KeyValues from '#lib/ui/fields/KeyValues.svelte';
	import Percent from '#lib/ui/fields/Percent.svelte';
	import Picker from '#lib/ui/fields/Picker.svelte';
	import PoolMemory from '#lib/ui/fields/PoolMemory.svelte';
	import Segmented from '#lib/ui/fields/Segmented.svelte';
	import Select from '#lib/ui/fields/Select.svelte';
	import Switch from '#lib/ui/fields/Switch.svelte';
	import Text from '#lib/ui/fields/Text.svelte';
	import { fieldTip } from '#lib/ui/fields/tip.js';
	import type { Option } from '#lib/ui/fields/types.js';
	import Row from '#lib/ui/layout/Row.svelte';
	import Stack from '#lib/ui/layout/Stack.svelte';
	import { deviceLabel, planBreakdown } from '#lib/ui/memory.js';
	import { contextLabel, verdictLabel, verdictLamp } from '#lib/pages/models/models.js';
	import AffinityFields from '#lib/pages/serve/AffinityFields.svelte';
	import ParamsForm from '#lib/pages/serve/ParamsForm.svelte';
	import PolicyFields from '#lib/pages/serve/PolicyFields.svelte';
	import RuntimeFields from '#lib/pages/serve/RuntimeFields.svelte';
	import { isEnvParam, keySplits, modelPhrase, paramsEnv, withEnv } from '#lib/pages/serve/serve.js';
	import EngineIcon from 'phosphor-svelte/lib/EngineIcon';
	import PlusIcon from 'phosphor-svelte/lib/PlusIcon';
	import WarningIcon from 'phosphor-svelte/lib/WarningIcon';
	import XIcon from 'phosphor-svelte/lib/XIcon';

	export type ServeConfigMode = 'launch' | 'swap' | 'plan' | 'slot';

	let {
		mode,
		// Slot being edited (slot mode) or targeted (launch/swap mode)
		slot = undefined,
		slotId = $bindable<string | undefined>(undefined),
		// Identity
		name = $bindable(''),
		description = $bindable(''),
		// Selected model in launch/swap/plan modes
		model = $bindable<StoredModel | undefined>(undefined),
		// Runtime & install
		runtimeId = $bindable(''),
		installId = $bindable(''),
		// Parameters & overrides
		params = $bindable<Record<string, string>>({}),
		args = $bindable(''),
		// Memory & mesh planning
		free = $bindable(true),
		span = $bindable<string[]>([]),
		shape = $bindable<Shape>(Shape.UNSPECIFIED),
		planProfile = $bindable<PlanProfile>(PlanProfile.AUTO),
		// Route, policy & rollout
		policy = $bindable(create(PolicySchema)),
		routeProfile = $bindable(create(ProfileSchema)),
		idleUnload = $bindable(0),
		snapshot = $bindable(false),
		drainFirst = $bindable(false),
		canaryPercent = $bindable(0),
		canarySeconds = $bindable(60),
		canaryStep = $bindable(0),
		maxRegression = $bindable(10),
		// Slot-only state
		limits = $bindable<Record<string, number> | undefined>(undefined),
		limitsClosed = false,
		activeDeviceIds = [] as string[],
		affinity = $bindable(create(AffinitySchema)),
		aliases = $bindable<SlotAlias[]>([]),
		// Initial launch query hints
		initModel = undefined,
		initRuntimeId = undefined,
		initParams = undefined,
		// Derived status read back by Launch.svelte
		remote = $bindable(false),
		customRuntime = $bindable(false),
		runtimesLoaded = $bindable(false),
		runtimeSelected = $bindable(false)
	}: {
		mode: ServeConfigMode;
		slot?: Slot;
		slotId?: string;
		name?: string;
		description?: string;
		model?: StoredModel;
		runtimeId?: string;
		installId?: string;
		params?: Record<string, string>;
		args?: string;
		free?: boolean;
		span?: string[];
		shape?: Shape;
		planProfile?: PlanProfile;
		policy?: Policy;
		routeProfile?: Profile;
		idleUnload?: number;
		snapshot?: boolean;
		drainFirst?: boolean;
		canaryPercent?: number;
		canarySeconds?: number;
		canaryStep?: number;
		maxRegression?: number;
		limits?: Record<string, number>;
		limitsClosed?: boolean;
		activeDeviceIds?: string[];
		affinity?: Affinity;
		aliases?: SlotAlias[];
		initModel?: string;
		initRuntimeId?: string;
		initParams?: Record<string, string>;
		remote?: boolean;
		customRuntime?: boolean;
		runtimesLoaded?: boolean;
		runtimeSelected?: boolean;
	} = $props();

	const isSlot = $derived(mode === 'slot');
	const isSwap = $derived(mode === 'swap');
	const isPlan = $derived(mode === 'plan');
	const inMesh = $derived(live.inMesh);

	const profiles: Option<PlanProfile>[] = [
		{ value: PlanProfile.CHAT, label: 'Chat' },
		{ value: PlanProfile.AGENT, label: 'Agent' },
		{ value: PlanProfile.BATCH, label: 'Batch' }
	];
	const shapes: Option<Shape>[] = [Shape.SOLO, Shape.CHAIN, Shape.LOCKSTEP, Shape.RELAY, Shape.REPLICAS, Shape.DRAFT, Shape.STAGES].map((s) => ({
		value: s,
		label: enumLabel(ShapeSchema, s),
		description: shapeLine(s)
	}));

	const activeSlot = $derived(isSlot ? slot : slotId ? live.slots.get(slotId) : undefined);

	// Launch/swap/plan picker state; slot mode resolves the slot's saved model into slotModel without mutating parent bindings
	let modelPick = $state<string | undefined>(undefined);
	const seen = new SvelteMap<string, StoredModel>();
	const pickedModel = $derived(modelPick ? (seen.get(modelPick) ?? live.models.get(modelPick)) : undefined);
	let slotModel = $state<StoredModel | undefined>(undefined);
	const activeModel = $derived(isSlot ? slotModel : pickedModel);
	const activeModelId = $derived(activeModel ? modelKey(activeModel) : '');

	$effect(() => {
		if (!isSlot) model = pickedModel;
	});

	let runtimes = $state<RuntimeStatus[] | undefined>(undefined);
	let parts = $state<Part[]>([]);
	let optionalDrafts = $state<Part[]>([]);
	let plan = $state<MemoryPlan | undefined>(undefined);
	let paramStates = $state<ParamState[]>([]);
	let planWarning = $state('');
	let formationPlan = $state<FormationPlan | undefined>(undefined);
	let planError = $state('');
	let commandOpen = $state(false);
	let preview = $state('');
	let previewError = $state('');
	let planAbort: AbortController | undefined;
	let defaultName = '';
	let seeded = '';
	let paramsTaken = $state(0);

	const diffusion = $derived(activeModel?.descriptor?.kind === ModelKind.DIFFUSION);
	const parted = $derived(
		!isSlot && (diffusion || activeModel?.descriptor?.kind === ModelKind.SPEECH || activeModel?.descriptor?.kind === ModelKind.LANGUAGE || activeModel?.formatId === 'gguf')
	);

	// Every kind the model is: speech, transcription, both, or any other one
	const kinds = $derived<ModelKind[]>(
		(activeModel?.descriptor?.kinds.length ? activeModel.descriptor.kinds : [activeModel?.descriptor?.kind ?? ModelKind.UNSPECIFIED]).filter(
			(k) => k !== ModelKind.UNSPECIFIED
		)
	);

	function offered(r: RuntimeStatus): boolean {
		const rt = r.runtime;
		if (!rt) return false;
		if (rt.custom) return true;
		if (!activeModel) return false;
		if (activeModel.formatId && !rt.formats.includes(activeModel.formatId)) return false;
		return kinds.length === 0 || (activeModel.runtimes & rt.bit) !== 0 || rt.kinds.some((k) => kinds.includes(k));
	}

	function serves(r: RuntimeStatus): boolean {
		const rt = r.runtime;
		if (!rt) return false;
		if (rt.custom) return true;
		if (!activeModel) return false;
		if (activeModel.formatId && !rt.formats.includes(activeModel.formatId)) return false;
		if (activeModel.runtimes !== 0) return (activeModel.runtimes & rt.bit) !== 0;
		return offered(r);
	}

	const compatible = $derived(
		(runtimes ?? [])
			.filter((r) => r.runtime && r.compatible && offered(r) && (!r.runtime.remote || serves(r)))
			.sort((a, b) => Number(!b.runtime?.custom && serves(b)) - Number(!a.runtime?.custom && serves(a)) || Number(serves(b)) - Number(serves(a)))
	);
	const installs = $derived(compatible.flatMap((r) => [...live.installs.values()].filter((i) => i.runtimeId === r.runtime?.id)));
	const usable = $derived(compatible.filter((r) => r.runtime?.custom || installs.some((i) => i.runtimeId === r.runtime?.id)));

	// In slot mode, an empty runtimeId still estimates against the slot's last launched runtime when available
	const effectiveRuntimeId = $derived(isSlot ? runtimeId || slot?.request?.runtimeId || '' : runtimeId);
	const effectiveInstallId = $derived(isSlot ? (runtimeId ? installId : slot?.request?.installId || '') : installId);
	const activeRuntime = $derived(
		isSlot
			? runtimes?.find((r) => r.runtime?.id === effectiveRuntimeId)
			: usable.find((r) => r.runtime?.id === runtimeId)
	);
	const selectedRuntime = $derived(
		isSlot
			? runtimes?.find((r) => r.runtime?.id === runtimeId)
			: usable.find((r) => r.runtime?.id === runtimeId)
	);
	const runtimeParams = $derived(selectedRuntime?.runtime?.params ?? []);
	const isRemote = $derived(activeRuntime?.runtime?.remote === true);
	const isCustom = $derived(activeRuntime?.runtime?.custom === true);

	$effect(() => {
		remote = isRemote;
		customRuntime = isCustom;
		runtimesLoaded = runtimes !== undefined;
		runtimeSelected = activeRuntime !== undefined;
	});

	const provider = $derived(activeModel ? catalog.sources.find((s) => s.source?.id === activeModel.sourceId) : undefined);
	const providerName = $derived(provider?.source?.name || activeModel?.sourceId || '');
	const credentialed = $derived(provider?.capabilities ? provider.capabilities.tokenPresent : undefined);
	const servedContext = $derived(Number(activeModel?.descriptor?.params['n_ctx_train'] ?? 0));

	const nodeDevices = $derived.by((): Option<string>[] => {
		const out: Option<string>[] = [];
		for (const n of live.nodes.values()) {
			out.push({ value: n.id, label: n.name, description: `${n.profile?.devices.length ?? 0} devices` });
			for (const d of n.profile?.devices ?? []) out.push({ value: `${n.id}/${d.id}`, label: `${n.name} ${deviceLabel(n.profile, d)}`, description: d.name });
		}
		return out;
	});

	const slotOptions = $derived(
		[...live.slots.values()]
			.filter((s) => s.instanceId === '' || s.id === slotId)
			.sort((a, b) => a.position - b.position || a.name.localeCompare(b.name))
			.map((s) => ({ value: s.id, label: s.name }))
	);

	const otherSlots = $derived(
		[...live.slots.values()]
			.filter((s) => s.id !== slot?.id)
			.sort((a, b) => a.position - b.position || a.name.localeCompare(b.name))
			.map((s) => ({ value: s.id, label: s.name }))
	);

	const chosenDevices = $derived(
		isSlot
			? activeDeviceIds.length
				? activeDeviceIds
				: undefined
			: activeSlot?.deviceIds.length
				? activeSlot.deviceIds
				: undefined
	);
	const verdict = $derived(formationPlan?.verdict ?? plan?.verdict);
	const context = $derived(Number(plan?.params['n_ctx'] ?? 0));

	// Compact override indicators for collapsed top-level sections
	const envCount = $derived(Object.keys(paramsEnv(params)).length);
	const overridesCount = $derived((args.trim() ? 1 : 0) + envCount);
	const setParamCount = $derived(
		Object.entries(params).filter(([k, v]) => !isEnvParam(k) && v !== '').length + overridesCount
	);
	const paramsNote = $derived(setParamCount > 0 ? `${setParamCount} set` : undefined);
	const overridesNote = $derived(overridesCount > 0 ? `${overridesCount} set` : undefined);
	const memoryLimited = $derived.by(() => {
		if (!limits || !live.host) return false;
		return live.host.pools.some((p) => (limits![p.id] ?? Number(p.totalBytes)) < Number(p.totalBytes));
	});
	const affinityConfigured = $derived(
		affinity.cpuPolicy !== CpuPolicy.UNSPECIFIED ||
			affinity.memoryPolicy !== MemoryPolicy.UNSPECIFIED ||
			affinity.physicalCoresOnly ||
			affinity.strict ||
			(affinity.numaNode.trim() !== '' && affinity.numaNode.trim().toLowerCase() !== 'auto') ||
			affinity.cacheDomains.trim() !== ''
	);
	const routeNote = $derived.by(() => {
		if (isSwap) {
			if (drainFirst) return 'drain';
			if (canaryPercent > 0) return `${canaryPercent}% canary`;
			return undefined;
		}
		const hasPolicy =
			policy.maxInFlight > 0 ||
			policy.requestsPerSecond > 0 ||
			policy.burst > 0 ||
			policy.requestTimeoutMs > 0 ||
			policy.upstreamTimeoutMs > 0 ||
			routeProfile.toolServers.length > 0 ||
			idleUnload > 0 ||
			snapshot;
		if (aliases.length > 0 && !hasPolicy) return `${aliases.length} ${aliases.length === 1 ? 'alias' : 'aliases'}`;
		return hasPolicy || aliases.length > 0 ? 'configured' : undefined;
	});
	const meshNote = $derived(span.length > 0 ? `${span.length} selected` : undefined);

	function shapeLine(s: Shape): string {
		switch (s) {
			case Shape.SOLO:
				return 'One node';
			case Shape.CHAIN:
				return 'Layer ranges per stage';
			case Shape.LOCKSTEP:
				return 'Every layer on every seat';
			case Shape.RELAY:
				return 'Separate prefill and decode';
			case Shape.REPLICAS:
				return 'Full copy per seat';
			case Shape.DRAFT:
				return 'Draft model on another node';
			default:
				return 'Separate denoiser and encoders';
		}
	}

	function cleanParams(): Record<string, string> {
		return Object.fromEntries(Object.entries(params).filter(([, v]) => v !== ''));
	}

	function previewRequest(): RunRequest {
		return create(RunRequestSchema, {
			sourceId: activeModel?.sourceId ?? '',
			repo: activeModel?.repo ?? '',
			group: activeModel?.group ?? '',
			runtimeId: effectiveRuntimeId,
			installId: effectiveInstallId,
			name: name.trim() || activeSlot?.name || 'preview',
			params: cleanParams(),
			slotId: activeSlot?.id ?? '',
			exact: activeSlot !== undefined,
			span: isRemote || isSlot ? [] : span,
			shape: isSlot ? Shape.UNSPECIFIED : shape,
			profile: isSlot ? PlanProfile.AUTO : planProfile,
			free,
			args,
			policy,
			routeProfile,
			idleUnloadSeconds: isSlot ? 0 : idleUnload,
			snapshot: isSlot ? false : snapshot
		});
	}

	async function fetchModels(query: string, cursor: string, limit: number, signal: AbortSignal) {
		const res = await rpc.store.listModels({ query, cursor, limit, sort: ModelSort.LAST_USED }, { signal });
		for (const m of res.models) seen.set(modelKey(m), m);
		return {
			items: res.models.map((m) => ({ value: modelKey(m), label: modelPhrase(m), description: bytes(m.bytes) })),
			next: res.nextCursor
		};
	}

	async function loadModel(want: { sourceId: string; repo: string; group: string }, forSlot = false) {
		const key = modelKey(want);
		const cached = live.models.get(key);
		if (cached) {
			if (forSlot) slotModel = cached;
			else if (!modelPick) modelPick = key;
			return;
		}
		try {
			const res = await rpc.store.getModel({ sourceId: want.sourceId, repo: want.repo, group: want.group });
			if (!res.model) {
				if (!forSlot) toast.error('Model failed to load', `${modelPhrase(want)} is not stored`);
				return;
			}
			seen.set(modelKey(res.model), res.model);
			if (forSlot) {
				slotModel = res.model;
			} else if (!modelPick) {
				modelPick = modelKey(res.model);
			}
		} catch (err) {
			if (!forSlot || !isCode(err, Code.NotFound)) {
				if (!forSlot) toast.error('Model failed to load', reason(err));
			}
		}
	}

	async function loadKey(key: string) {
		const known = live.models.get(key);
		if (known) {
			if (!modelPick) modelPick = key;
			return;
		}
		try {
			for (const want of keySplits(key)) {
				const res = await rpc.store.getModel(want).catch((err) => {
					if (isCode(err, Code.NotFound)) return undefined;
					throw err;
				});
				if (!res?.model) continue;
				if (modelPick) return;
				seen.set(modelKey(res.model), res.model);
				modelPick = modelKey(res.model);
				return;
			}
			toast.error('Model failed to load', `${key} is not stored`);
		} catch (err) {
			toast.error('Model failed to load', reason(err));
		}
	}

	onMount(async () => {
		if (!isSlot && initModel) void loadKey(initModel);
		if (isSlot && slot?.request?.repo) void loadModel(slot.request, true);
		void catalog.load();
		try {
			runtimes = (await rpc.runtimes.listRuntimes({})).runtimes;
		} catch (err) {
			runtimes = [];
			toast.error('Could not load runtimes', reason(err));
		}
	});

	onDestroy(() => planAbort?.abort());

	// A formation plan spans every node until narrowed
	let spanned = false;
	$effect(() => {
		if (!isPlan || spanned || live.nodes.size === 0) return;
		spanned = true;
		span = [...live.nodes.keys()];
	});

	// In launch/swap modes, picking a slot seeds its runtime, install, params, args, and saved model
	$effect(() => {
		if (isSlot) return;
		const s = activeSlot;
		if (!s) {
			seeded = '';
			return;
		}
		if (seeded === s.id) return;
		seeded = s.id;
		untrack(() => {
			params = { ...s.params, ...(initParams ?? {}) };
			paramsTaken++;
			args = s.args;
			if (s.runtimeId && !initRuntimeId) {
				runtimeId = s.runtimeId;
				installId = s.installId;
			}
			if (!initModel && !modelPick && s.request?.repo) void loadModel(s.request);
		});
	});

	// In launch/swap/plan modes, default to the requested/slot runtime or first compatible installed runtime
	$effect(() => {
		if (isSlot || runtimes === undefined) return;
		if (!usable.some((r) => r.runtime?.id === runtimeId)) {
			const wanted = initRuntimeId || activeSlot?.runtimeId || '';
			runtimeId = (usable.find((r) => r.runtime?.id === wanted) ?? usable[0])?.runtime?.id ?? '';
			installId = '';
		} else if (installId !== '' && !installs.some((i) => i.id === installId && i.runtimeId === runtimeId)) {
			installId = '';
		}
	});

	// Prune stale runtime-specific params on runtime switch while preserving env.* variables (and keeping mount clean in slot mode)
	let paramsOf = untrack(() => (mode === 'slot' ? runtimeId : ''));
	$effect(() => {
		if (!runtimes?.length) return;
		if (isSlot) {
			if (runtimeId === paramsOf) return;
			paramsOf = runtimeId;
			const known = new Set(runtimeParams.map((p) => p.name));
			untrack(() => {
				const kept = Object.fromEntries(Object.entries(params).filter(([k]) => known.has(k) || isEnvParam(k)));
				if (Object.keys(kept).length !== Object.keys(params).length) params = kept;
			});
			return;
		}
		const rt = selectedRuntime?.runtime;
		if (!rt || rt.id === paramsOf) return;
		paramsOf = rt.id;
		const known = new Set(rt.params.map((p) => p.name));
		untrack(() => {
			const kept = Object.fromEntries(Object.entries(params).filter(([k]) => known.has(k) || isEnvParam(k)));
			if (Object.keys(kept).length !== Object.keys(params).length) params = kept;
		});
	});

	function setEnv(env: Record<string, string>) {
		untrack(() => {
			if (JSON.stringify(env) !== JSON.stringify(paramsEnv(params))) params = withEnv(params, env);
		});
	}

	// Required companion files and optional MTP/draft sidecars (launch/swap/plan)
	$effect(() => {
		const key = activeModelId;
		parts = [];
		optionalDrafts = [];
		if (isSlot || !key || !parted || isRemote) return;
		const m = untrack(() => activeModel);
		if (!m) return;
		const abort = new AbortController();
		const load = () =>
			rpc.estimate
				.parts({ sourceId: m.sourceId, repo: m.repo, group: m.group }, { signal: abort.signal })
				.then((r) => {
					parts = r.parts.filter((p) => p.required && !p.stored && !p.bundled);
					optionalDrafts = r.parts.filter((p) => p.slot === 'draft' && !p.required && !p.stored && !p.bundled && !p.error);
				})
				.catch((err) => {
					if (!isCancel(err)) toast.error('Needed files failed to resolve', reason(err));
				});
		void load();
		const off = live.on(EventKind.MODEL, () => void load());
		return () => {
			off();
			abort.abort();
		};
	});

	async function pullPart(p: Part) {
		try {
			if (p.paths.length > 0) {
				await rpc.store.pull({ sourceId: p.sourceId, repo: p.repo, revision: p.revision, group: p.group, alone: true, paths: p.paths, slot: p.slot || 'draft' });
			} else {
				await rpc.store.pull({ sourceId: p.sourceId, repo: p.repo, revision: p.revision, group: p.group, alone: true });
			}
			toast.success(`Pulling ${p.name || p.label || p.slot}`);
		} catch (err) {
			toast.error('Pull failed', reason(err));
		}
	}

	// In launch/swap/plan modes, name defaults to slot name, repository leaf, or custom runtime id until overwritten
	$effect(() => {
		if (isSlot) return;
		const key = activeModelId;
		const s = activeSlot;
		const customId = isCustom ? (activeRuntime?.runtime?.id ?? '') : '';
		if (!key && !customId) return;
		untrack(() => {
			const next = s?.name ?? (activeModel ? activeModel.repo.split('/').pop() : customId) ?? '';
			if (s || name === '' || name === defaultName) name = next;
			defaultName = next;
		});
	});

	// Debounced live memory estimation (for launch/swap/plan AND occupied/saved slots; skipped for black-box custom runtimes)
	$effect(() => {
		if (!activeModelId || !effectiveRuntimeId || activeRuntime === undefined || isCustom) {
			planAbort?.abort();
			untrack(() => {
				plan = undefined;
				formationPlan = undefined;
				paramStates = [];
				planError = '';
				planWarning = '';
			});
			return;
		}
		if (isRemote && !(isPlan && inMesh)) {
			planAbort?.abort();
			untrack(() => {
				plan = undefined;
				formationPlan = undefined;
				paramStates = [];
				planError = '';
				planWarning = '';
			});
			return;
		}
		void [free, span, shape, planProfile, activeSlot?.id, effectiveRuntimeId, effectiveInstallId, JSON.stringify(params)];
		const timer = setTimeout(() => void estimate(), 250);
		return () => clearTimeout(timer);
	});

	// Lazy debounced command preview while Command section is open
	$effect(() => {
		if (!commandOpen || (!activeModelId && !isCustom) || !effectiveRuntimeId || activeRuntime === undefined) return;
		const run = previewRequest();
		const abort = new AbortController();
		const timer = setTimeout(() => {
			previewError = '';
			void rpc.instances
				.previewRun({ run }, { signal: abort.signal })
				.then((r) => {
					if (!abort.signal.aborted) preview = r.command.join(' ');
				})
				.catch((err) => {
					if (!isCancel(err) && !abort.signal.aborted) {
						preview = '';
						previewError = reason(err);
					}
				});
		}, 250);
		return () => {
			clearTimeout(timer);
			abort.abort();
		};
	});

	async function estimate() {
		const m = activeModel;
		if (!m || !activeRuntime || !effectiveRuntimeId) return;
		planAbort?.abort();
		const abort = new AbortController();
		planAbort = abort;
		planError = '';
		try {
			if (!isSlot && inMesh && span.length) {
				const res = await rpc.mesh.planFormation({ run: previewRequest() }, { signal: abort.signal });
				formationPlan = res.plan;
				plan = res.plan?.memory;
				paramStates = [];
				planWarning = res.plan?.detail ?? '';
			} else {
				const res = await rpc.estimate.estimate(
					{
						sourceId: m.sourceId,
						repo: m.repo,
						group: m.group,
						runtimeId: effectiveRuntimeId,
						installId: effectiveInstallId,
						params: cleanParams(),
						slotId: activeSlot?.id ?? '',
						exact: activeSlot !== undefined,
						free
					},
					{ signal: abort.signal }
				);
				plan = res.plan;
				paramStates = res.params;
				planWarning = res.warning;
				formationPlan = undefined;
			}
		} catch (err) {
			if (!isCancel(err)) planError = reason(err);
		}
	}

	function addAlias() {
		aliases = [...aliases, create(SlotAliasSchema)];
	}
</script>

{#snippet memory()}
	<div class="memory">
		{#if planError}
			<p class="error-text secondary">{planError}</p>
		{:else if !plan}
			<Skeleton rows={2} kind="bars" />
		{:else}
			{@const bd = planBreakdown(plan)}
			<MemoryBars profile={live.host} instances={live.instances.values()} slots={live.slots.values()} {plan} only={chosenDevices} legend={bd.compute > 0n} />
			<div class="verdict">
				<Tip
					facts={[
						{ label: 'weights', value: bytes(bd.weights) },
						{ label: 'cache', value: bytes(bd.cache) },
						...(bd.compute > 0n ? [{ label: 'compute', value: bytes(bd.compute) }] : []),
						{ label: 'overhead', value: bytes(bd.overhead) },
						...(bd.reserve > 0n ? [{ label: 'host reserve', value: bytes(bd.reserve) }] : []),
						{ label: 'cache and overhead by', value: plan.projected ? `${activeRuntime?.runtime?.name ?? 'the runtime'}'s own sizing` : "the planner's formulas" }
					]}
					tag="span"
				>
					<span class="reading">
						<Dot lamp={verdictLamp(verdict)} label={verdictLabel(verdict)} />
						{#if isSlot && activeModel}<span class="muted">{modelPhrase(activeModel)}</span>{/if}
						{#if context > 0}<span class="muted">{contextLabel(context)} context</span>{/if}
						{#if bd.compute > 0n}<span class="muted">{bytes(bd.compute)} compute</span>{/if}
					</span>
				</Tip>
				<span class="fill"></span>
				<Switch bind:checked={free} label="Count only free memory" info={fieldTip('free', 'Plan memory fit against currently free device memory')} compact />
			</div>
			{#if planWarning}
				<div class="plan-warning secondary" role="status">
					<span class="warn-icon" aria-hidden="true"><WarningIcon size={16} /></span>
					<span>{planWarning}</span>
				</div>
			{/if}
		{/if}
	</div>
{/snippet}

{#snippet served()}
	<div class="memory">
		<div class="verdict">
			<span class="reading"><Dot lamp="success" /><span>Served by {providerName}</span>{#if servedContext > 0}<span class="muted">{contextLabel(servedContext)} context</span>{/if}</span>
			<span class="fill"></span>
			<span class="secondary">Remote provider</span>
		</div>
		{#if credentialed === false}
			<p class="warning-text secondary">No credential for {providerName}. Add one in <a href="/profile">Profile</a>.</p>
		{/if}
	</div>
{/snippet}

{#snippet mesh()}
	<Stack gap={12}>
		<Checklist bind:value={span} options={nodeDevices} label="Nodes and devices" info={fieldTip('span', 'Mesh nodes and devices included in formation')} />
		<FieldRow>
			<Select
				bind:value={() => (shape === Shape.UNSPECIFIED ? undefined : shape), (v) => (shape = v ?? Shape.UNSPECIFIED)}
				options={shapes}
				label="Shape"
				info={fieldTip('shape', 'Distribution topology across selected mesh seats')}
				unset={formationPlan?.shape ? `${enumLabel(ShapeSchema, formationPlan.shape)}, as planned` : undefined}
				clearable
			/>
			<Segmented
				bind:value={() => (planProfile === PlanProfile.AUTO ? undefined : planProfile), (v) => (planProfile = v ?? PlanProfile.AUTO)}
				options={profiles}
				label="Tuned for"
				info={fieldTip('profile', 'Workload profile weighted when scoring candidates')}
				clearable
			/>
		</FieldRow>
		{#if formationPlan?.candidates.length}
			<div class="rows">
				{#each formationPlan.candidates as c, i (i)}
					<ListRow
						lamp={verdictLamp(c.verdict)}
						primary={enumLabel(ShapeSchema, c.shape)}
						primaryTip={`score ${c.score.toFixed(2)}\nprefill ${c.prefillSeconds.toFixed(2)} s\ndecode ${(c.decodeSecondsPerToken * 1000).toFixed(1)} ms/token\n${c.reason}`}
						secondary={c.nodeIds.map((id) => live.nodes.get(id)?.name ?? id).join(', ')}
						facts={[{ value: tokensPerSecond(c.tokensPerSecond) }, { value: c.speedup ? `${c.speedup.toFixed(1)}x` : '' }]}
					/>
				{/each}
			</div>
		{/if}
	</Stack>
{/snippet}

{#snippet areas()}
	<div class="areas">
		{#if !isRemote}
			<Collapse label="Parameters" note={paramsNote} heading indent={false}>
				<div class="area-body">
					{#if runtimeParams.length}
						<ParamsForm params={runtimeParams} bind:values={params} supplied={plan?.params} states={paramStates} />
					{/if}
					<div class="overrides" class:separated={runtimeParams.length > 0}>
						<Collapse label="Runtime overrides" note={overridesNote} quiet indent={false}>
							<div class="override-fields">
								<Text bind:value={args} label="Extra arguments" info={fieldTip('args', 'Additional CLI flags appended to runtime command')} max={512} mono />
								{#key paramsTaken}
									<KeyValues bind:value={() => paramsEnv(params), (env) => setEnv(env)} label="Environment" info={fieldTip('env', 'Environment variables passed to server process')} keyLabel="Name" addLabel="Variable" />
								{/key}
							</div>
						</Collapse>
					</div>
				</div>
			</Collapse>
		{/if}
		{#if isSlot && limits}
			<Collapse label="Memory & devices" info={fieldTip('pool_bytes', 'Maximum memory per device for models in this slot')} note={memoryLimited ? 'limited' : undefined} heading indent={false}>
				<div class="area-body">
					<PoolMemory bind:value={limits} profile={live.host} />
					{#if limitsClosed}<p class="error-text secondary">A slot needs memory on at least one device</p>{/if}
				</div>
			</Collapse>
		{/if}
		{#if isSlot}
			<Collapse label="Process affinity" info={fieldTip('affinity', 'CPU, L3 cache domain, and NUMA memory pinning')} note={affinityConfigured ? 'configured' : undefined} heading indent={false}>
				<div class="area-body">
					<AffinityFields bind:affinity deviceIds={activeDeviceIds} />
				</div>
			</Collapse>
		{/if}
		{#if isSwap}
			<Collapse label="Rollout" note={routeNote} heading indent={false}>
				<div class="area-body">
					<FormSection>
						<FieldRow>
							<Switch bind:checked={drainFirst} label="Drain requests first" info={fieldTip('drain_first', 'Stop current model before starting replacement')} disabled={canaryPercent > 0} />
							<Percent bind:value={canaryPercent} max={99} label="Canary share" info={fieldTip('canary_percent', 'Initial traffic percentage routed to replacement')} disabled={drainFirst} />
						</FieldRow>
						{#if canaryPercent > 0}
							<FieldRow wide>
								<Duration bind:value={canarySeconds} base="s" max={86_400} label="Step duration" info={fieldTip('canary_seconds', 'Wait time between canary traffic shifts')} />
								<Percent bind:value={canaryStep} max={99} label="Step increment" info={fieldTip('canary_step_percent', 'Traffic percentage shifted per canary step')} />
							</FieldRow>
							<FieldRow>
								<Percent bind:value={maxRegression} max={100} label="Rollback threshold" info={fieldTip('canary_max_regression_percent', 'Roll back when latency worsens by percentage')} />
							</FieldRow>
						{/if}
					</FormSection>
				</div>
			</Collapse>
		{:else if !isPlan}
			<Collapse label="Route" note={routeNote} heading indent={false}>
				<div class="area-body">
					{#if !isSlot}
						<FormSection>
							<FieldRow wide>
								<Duration bind:value={idleUnload} base="s" max={86_400} label="Idle unload" info={fieldTip('idle_unload_seconds', 'Stop instance after this idle period')} emptyZero />
							</FieldRow>
							{#if live.host?.facts['criu'] && !isRemote}
								<Switch bind:checked={snapshot} label="Snapshot after load" info={fieldTip('snapshot', 'Checkpoint loaded state for faster restarts')} />
							{/if}
						</FormSection>
					{/if}
					<PolicyFields bind:policy bind:profile={routeProfile} />
					{#if isSlot}
						<FormSection title="Aliases" info={fieldTip('aliases', 'Extra route names served by this slot')}>
							{#if aliases.length}
								<div class="alias-grid" class:with-inherit={otherSlots.length > 0}>
									<FieldLabel label="Alias" info={fieldTip('alias.name', 'Alternate model name accepted by gateway')} />
									{#if otherSlots.length}
										<FieldLabel label="Inherits from" info={fieldTip('alias.inherit_slot_id', 'Inherit tools and policies from selected slot')} />
									{/if}
									<span aria-hidden="true"></span>
									{#each aliases as alias, i (alias)}
										<Text bind:value={alias.name} aria="Alias" max={64} />
										{#if otherSlots.length}
											<Select
												bind:value={() => alias.inheritSlotId || undefined, (v) => (alias.inheritSlotId = v ?? '')}
												options={otherSlots}
												unset={name.trim() ? `${name.trim()}, this slot` : 'this slot'}
												clearable
											/>
										{/if}
										<span class="alias-remove">
											<NeoButton text aria-label="Remove alias" onclick={() => (aliases = aliases.filter((_, j) => j !== i))}>
												{#snippet icon()}<XIcon size={20} />{/snippet}
											</NeoButton>
										</span>
									{/each}
								</div>
							{/if}
							<Row>
								<NeoButton text onclick={addAlias}>
									{#snippet icon()}<PlusIcon size={16} />{/snippet}
									Alias
								</NeoButton>
							</Row>
						</FormSection>
					{/if}
				</div>
			</Collapse>
		{/if}
		{#if !isSlot && inMesh && !isPlan && !isRemote}
			<Collapse label="Mesh" note={meshNote} heading indent={false}>
				<div class="area-body">{@render mesh()}</div>
			</Collapse>
		{/if}
		{#if !isPlan && (activeModel || isCustom) && activeRuntime}
			<Collapse label="Command" heading indent={false} bind:open={commandOpen}>
				<div class="area-body">
					{#if previewError}
						<p class="error-text secondary">{previewError}</p>
					{:else if preview}
						<Screen><code class="cmd">{preview}</code></Screen>
					{:else}
						<Skeleton rows={1} kind="bars" />
					{/if}
				</div>
			</Collapse>
		{/if}
	</div>
{/snippet}

{#if isSlot}
	<div class="serve-form">
		<div class="identity">
			<FieldRow>
				<Text bind:value={name} label="Name" info={fieldTip('name', 'Route and slot identifier')} max={64} required />
				<Text bind:value={description} label="Description" info={fieldTip('description', 'Short label shown in the slot list')} max={140} />
			</FieldRow>
			<RuntimeFields {runtimes} bind:runtimeId bind:installId optional />
			{#if activeModel && activeRuntime}
				{#if isRemote}{@render served()}{:else}{@render memory()}{/if}
			{/if}
		</div>
		{@render areas()}
	</div>
{:else}
	<div class="serve-form">
		<div class="identity">
			<Picker
				bind:value={modelPick}
				fetch={fetchModels}
				label="Model"
				info={fieldTip('model', 'Stored model weights to launch (optional for custom runtimes)')}
				current={pickedModel ? modelPhrase(pickedModel) : undefined}
				clearable
				required={!isCustom}
				unset={isCustom ? 'Optional for custom runtime' : undefined}
			/>
			{#if parts.length || optionalDrafts.length}
				<div class="rows">
					{#each parts as p (p.slot)}
						<ListRow lamp="error" primary={p.name || p.label || p.slot} secondary={p.error || [p.repo, p.group].filter(Boolean).join(' ')} secondaryKind={p.error ? 'message' : 'repo'} secondaryColor={p.error ? 'error' : 'muted'} facts={[{ value: p.sizeBytes ? bytes(p.sizeBytes) : '' }]}>
							{#snippet action()}
								{#if !p.error}<RowAction label="Pull" onclick={() => pullPart(p)} />{/if}
							{/snippet}
						</ListRow>
					{/each}
					{#each optionalDrafts as p (`${p.slot}:${p.group}:${p.paths.join(',')}`)}
						<ListRow lamp="muted" shape="hollow" primary={p.name || p.label || 'MTP / draft companion'} secondary={p.paths.length ? p.paths.join(', ') : [p.repo, p.group].filter(Boolean).join(' ')} secondaryKind={p.paths.length ? 'path' : 'repo'} facts={[{ value: p.sizeBytes ? bytes(p.sizeBytes) : '' }]}>
							{#snippet badges()}<StateWord label="optional" lamp="muted" />{/snippet}
							{#snippet action()}
								<RowAction label="Pull" onclick={() => pullPart(p)} />
							{/snippet}
						</ListRow>
					{/each}
				</div>
			{/if}
			{#if pickedModel && runtimes !== undefined && usable.length === 0}
				<Empty
					icon={EngineIcon}
					text="No runtime installed"
					hint={compatible.length
						? `Install ${compatible.map((r) => r.runtime?.name || r.runtime?.id).join(' or ')} to run ${pickedModel.formatId || 'this'} models.`
						: pickedModel.formatId
							? `No runtime on this host reads ${pickedModel.formatId} models.`
							: undefined}
					action="Install a runtime"
					href="/runtimes"
				/>
			{:else if (pickedModel || isCustom || usable.length > 0) && activeRuntime}
				<FieldRow>
					{#if !isSwap && !isPlan}
						<FieldRow>
							{#if slotOptions.length}
								<Select bind:value={slotId} options={slotOptions} label="Slot" info={fieldTip('slot_id', 'Assign launch and save settings to slot')} clearable />
							{/if}
							{#if !activeSlot}
								<Text bind:value={name} label="Name" info={fieldTip('name', 'Route name for this instance')} max={64} required />
							{/if}
						</FieldRow>
					{/if}
					<RuntimeFields runtimes={usable} bind:runtimeId bind:installId />
				</FieldRow>
				{#if pickedModel && !isCustom}
					{#if isRemote && !(isPlan && inMesh)}{@render served()}{:else}{@render memory()}{/if}
				{/if}
				{#if inMesh && isPlan}{@render mesh()}{/if}
			{/if}
		</div>
		{#if (pickedModel || isCustom) && activeRuntime}
			{@render areas()}
		{/if}
	</div>
{/if}

<style>
	.serve-form {
		display: flex;
		flex-direction: column;
		gap: var(--nebu-space-3);
		min-width: 0;
	}
	.identity {
		display: flex;
		flex-direction: column;
		gap: var(--nebu-space-3);
		min-width: 0;
	}
	.memory {
		display: flex;
		flex-direction: column;
		gap: var(--nebu-space-2);
		min-width: 0;
		padding-top: var(--nebu-space-2);
	}
	.verdict {
		display: flex;
		flex-wrap: wrap;
		gap: var(--nebu-space-2) var(--nebu-space-3);
		align-items: center;
		min-width: 0;
	}
	.reading {
		display: inline-flex;
		flex-wrap: wrap;
		gap: var(--nebu-space-2);
		align-items: center;
	}
	.plan-warning {
		display: flex;
		gap: var(--nebu-space-2);
		align-items: flex-start;
		padding: var(--nebu-space-2) var(--nebu-space-3);
		color: var(--neo-color-warning);
		background: color-mix(in srgb, var(--neo-color-warning) 10%, transparent);
		border: 1px solid color-mix(in srgb, var(--neo-color-warning) 30%, transparent);
		border-radius: var(--neo-border-radius);
	}
	.warn-icon {
		display: inline-flex;
		flex: 0 0 auto;
		margin-top: 2px;
	}
	/* Top-level collapsible areas sit under distinct horizontal rules */
	.areas {
		display: flex;
		flex-direction: column;
		min-width: 0;
		padding-top: var(--nebu-space-1);
	}
	.areas > :global(*) {
		border: 0;
		border-top: 1px solid var(--nebu-border);
	}
	.area-body {
		display: flex;
		flex-direction: column;
		gap: var(--nebu-space-4);
		padding-top: var(--nebu-space-2);
		min-width: 0;
	}
	.overrides.separated {
		padding-top: var(--nebu-space-3);
		border-top: 1px solid var(--nebu-border);
	}
	.override-fields {
		display: flex;
		flex-direction: column;
		gap: var(--nebu-space-3);
		padding-top: var(--nebu-space-2);
		min-width: 0;
	}
	.override-fields > :global(* + *) {
		padding-top: var(--nebu-space-3);
		border-top: 1px solid color-mix(in srgb, var(--nebu-border) 42%, transparent);
	}
	.rows {
		display: flex;
		flex-direction: column;
		min-width: 0;
	}
	.cmd {
		white-space: pre-wrap;
		overflow-wrap: anywhere;
	}
	.alias-grid {
		display: grid;
		grid-template-columns: minmax(0, 1fr) auto;
		gap: 8px;
		align-items: start;
		min-width: 0;
	}
	.alias-grid.with-inherit {
		grid-template-columns: minmax(0, 1fr) minmax(0, 1fr) auto;
	}
	.alias-remove {
		display: inline-flex;
		align-items: center;
		justify-content: center;
		min-height: var(--nebu-input-height);
	}
</style>
