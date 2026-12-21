<script lang="ts">
	import { create } from '@bufbuild/protobuf';
	import { untrack } from 'svelte';
	import { goto } from '$app/navigation';
	import { page } from '$app/state';
	import { reason, rpc } from '#lib/api/transport.js';
	import { live, modelKey } from '#lib/live/events.svelte.js';
	import { PlanProfile, Shape } from '#lib/proto/nebu/v1/estimate_pb.js';
	import { PolicySchema, ProfileSchema } from '#lib/proto/nebu/v1/gateway_pb.js';
	import { RunRequestSchema, type RunRequest } from '#lib/proto/nebu/v1/instance_pb.js';
	import type { StoredModel } from '#lib/proto/nebu/v1/store_pb.js';
	import { toast } from '#lib/shell/notify.svelte.js';
	import Dialog from '#lib/ui/Dialog.svelte';
	import Empty from '#lib/ui/Empty.svelte';
	import ServeConfigForm from '#lib/pages/serve/ServeConfigForm.svelte';
	import CubeIcon from 'phosphor-svelte/lib/CubeIcon';

	export type LaunchStart = {
		slotId?: string;
		swap?: boolean;
		// The key of a stored model, source, repository and group
		model?: string;
		runtimeId?: string;
		params?: Record<string, string>;
		plan?: boolean;
	};

	// Thin dialog wrapper around ServeConfigForm for launching a model, swapping a slot, or planning a formation
	let { start = {} }: { start?: LaunchStart } = $props();

	const init = untrack(() => start);
	const swap = init.swap === true;
	const planOnly = init.plan === true && !swap;
	const mode = swap ? 'swap' : planOnly ? 'plan' : 'launch';

	let open = $state(true);
	let left = false;

	let slotId = $state(init.slotId);
	const slot = $derived(slotId ? live.slots.get(slotId) : undefined);
	let model = $state<StoredModel | undefined>(undefined);
	const modelId = $derived(model ? modelKey(model) : '');
	let runtimeId = $state('');
	let installId = $state('');
	let params = $state<Record<string, string>>({ ...(init.params ?? {}) });
	let args = $state('');
	let free = $state(true);
	let span = $state<string[]>([]);
	let shape = $state<Shape>(Shape.UNSPECIFIED);
	let planProfile = $state<PlanProfile>(PlanProfile.AUTO);
	let name = $state('');
	let policy = $state(create(PolicySchema));
	let routeProfile = $state(create(ProfileSchema));
	let idleUnload = $state(0);
	let snapshot = $state(false);
	let drainFirst = $state(false);
	let canaryPercent = $state(0);
	let canarySeconds = $state(60);
	let canaryStep = $state(0);
	let maxRegression = $state(10);
	let remote = $state(false);
	let runtimesLoaded = $state(false);
	let runtimeSelected = $state(false);
	let running = $state(false);
	let runError = $state('');

	const title = $derived(swap ? `Swap ${slot?.name ?? ''}`.trim() : planOnly ? 'Plan a formation' : 'Launch');
	const ready = $derived(model !== undefined && runtimeSelected && (swap || planOnly || name.trim() !== '') && (!swap || canaryPercent === 0 || canarySeconds > 0));
	const none = $derived(live.ready && live.models.size === 0 && !model);
	const missing = $derived.by(() => {
		if (ready || none) return '';
		if (!model) return 'Pick a model';
		if (!runtimesLoaded) return 'Listing runtimes';
		if (!runtimeSelected) return 'No installed runtime runs this model';
		if (!swap && !planOnly && name.trim() === '') return 'Name the launch';
		return 'Set the canary step duration';
	});

	// Keep the chosen model and runtime reflected in the URL
	$effect(() => {
		const want: [string, string][] = [
			['model', modelId],
			['runtime', runtimeId]
		];
		untrack(() => {
			if (left) return;
			const url = new URL(page.url.href);
			const stale = want.filter(([k, v]) => v !== '' && url.searchParams.get(k) !== v);
			if (stale.length === 0) return;
			for (const [k, v] of stale) url.searchParams.set(k, v);
			void goto(`${url.pathname}${url.search}`, { replace: true, reset: false });
		});
	});

	function request(): RunRequest {
		const clean = Object.fromEntries(Object.entries(params).filter(([, v]) => v !== ''));
		return create(RunRequestSchema, {
			sourceId: model?.sourceId ?? '',
			repo: model?.repo ?? '',
			group: model?.group ?? '',
			runtimeId,
			installId,
			name: name.trim(),
			params: clean,
			slotId: slot?.id ?? '',
			exact: slot !== undefined,
			span: remote ? [] : span,
			shape,
			profile: planProfile,
			free,
			args,
			policy,
			routeProfile,
			idleUnloadSeconds: idleUnload,
			snapshot
		});
	}

	async function run() {
		if (!ready || running) return;
		running = true;
		runError = '';
		try {
			const req = request();
			if (swap && slot) {
				const canary = canaryPercent > 0;
				const res = await rpc.slots.swap({
					slotId: slot.id,
					run: req,
					drainFirst: !canary && drainFirst,
					canaryPercent: canary ? canaryPercent : 0,
					canarySeconds: canary ? canarySeconds : 0,
					canaryStepPercent: canary ? canaryStep : 0,
					canaryMaxRegressionPercent: canary ? maxRegression : undefined
				});
				toast.success(`Swapping ${slot.name}`);
				leave(res.instance ? `/serve/${encodeURIComponent(res.instance.id)}` : '/serve');
			} else if (live.inMesh && span.length && !remote) {
				const res = await rpc.mesh.runFormation({ run: req });
				toast.success(`Launching ${req.name}`);
				leave(res.formation ? `/mesh/formations/${encodeURIComponent(res.formation.id)}` : '/mesh/formations');
			} else {
				const res = await rpc.instances.run(req);
				toast.success(`Launching ${req.name}`);
				leave(res.instance ? `/serve/${encodeURIComponent(res.instance.id)}` : '/serve');
			}
		} catch (err) {
			runError = reason(err);
		} finally {
			running = false;
		}
	}

	function leave(href = planOnly ? '/mesh/formations' : '/serve') {
		if (left) return;
		left = true;
		open = false;
		void goto(href, { replace: true });
	}
</script>

{#snippet failure()}
	{#if runError}<span class="error-text">{runError}</span>{/if}
{/snippet}

<Dialog bind:open {title} width={none ? 'narrow' : 'broad'} persistent={!none} confirm={none ? 'Find a model' : planOnly ? undefined : swap ? 'Swap' : 'Launch'} busy={running} needs={none ? '' : missing} footer={failure} onconfirm={none ? () => leave('/discover') : run} onclose={() => leave()}>
	{#if none}
		<Empty icon={CubeIcon} text="No models stored" hint="Download a model from Discover before launching it." />
	{:else}
		<ServeConfigForm
			{mode}
			bind:slotId
			bind:name
			bind:model
			bind:runtimeId
			bind:installId
			bind:params
			bind:args
			bind:free
			bind:span
			bind:shape
			bind:planProfile
			bind:policy
			bind:routeProfile
			bind:idleUnload
			bind:snapshot
			bind:drainFirst
			bind:canaryPercent
			bind:canarySeconds
			bind:canaryStep
			bind:maxRegression
			bind:remote
			bind:runtimesLoaded
			bind:runtimeSelected
			initModel={init.model}
			initRuntimeId={init.runtimeId}
			initParams={init.params}
		/>
	{/if}
</Dialog>
