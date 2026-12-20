<script lang="ts">
	import { reason, rpc } from '#lib/api/transport.js';
	import { clock, date, enumLabel, ms, num, pct, tokensPerSecond, when } from '#lib/format.js';
	import { live } from '#lib/live/events.svelte.js';
	import { ApiFlavorSchema } from '#lib/proto/nebu/v1/runtime_pb.js';
	import type { Trace, TraceConversation } from '#lib/proto/nebu/v1/gateway_pb.js';
	import Facts, { type FactItem } from '#lib/ui/Facts.svelte';
	import Empty from '#lib/ui/Empty.svelte';
	import KeyRows from '#lib/ui/KeyRows.svelte';
	import List from '#lib/ui/List.svelte';
	import ListRow from '#lib/ui/ListRow.svelte';
	import PageTabs from '#lib/ui/PageTabs.svelte';
	import Skeleton from '#lib/ui/Skeleton.svelte';
	import StateWord from '#lib/ui/StateWord.svelte';
	import Body from '#lib/ui/Body.svelte';
	import PanelHeader from '#lib/ui/layout/PanelHeader.svelte';
	import Section from '#lib/ui/layout/Section.svelte';
	import Stack from '#lib/ui/layout/Stack.svelte';
	import { statusClassLamp } from '#lib/ui/status.js';
	import Bodies from '#lib/pages/traffic/Bodies.svelte';
	import { decodeTps, draftAcceptancePct, finished, firstToken, hasRuntimeTimings, kindWord, promptTps, started } from '#lib/pages/traffic/traffic.js';

	let { id, onclose }: { id: string; onclose: () => void } = $props();

	let trace = $state<Trace | undefined>(undefined);
	let conversation = $state<TraceConversation | undefined>(undefined);
	let error = $state('');
	let tab = $state('summary');

	function load(want: string) {
		void rpc.gateway
			.getTrace({ id: want })
			.then((r) => {
				if (want !== id) return;
				trace = r.trace;
				conversation = r.conversation;
			})
			.catch((err) => (error = reason(err)));
	}

	$effect(() => {
		const want = id;
		trace = undefined;
		conversation = undefined;
		error = '';
		load(want);
	});

	const fresh = $derived(live.traces.find((x) => x.id === id));
	const running = $derived(trace !== undefined && !trace.finishedAt);

	// Fetches the bodies the stream leaves out once the stream reports a running request finished
	$effect(() => {
		if (running && fresh?.finishedAt) load(id);
	});

	// A running request shows the stream's copy over the fetched one, which keeps the bodies only the fetch carries
	const t = $derived(trace && running && fresh && !fresh.finishedAt ? { ...trace, ...fresh, request: trace.request, upstreamRequest: trace.upstreamRequest, response: trace.response, reasoning: trace.reasoning, toolCalls: trace.toolCalls } : trace);

	// The tabs a trace has something for, routing and tools only when it went through either
	function tabsOf(tr: Trace) {
		const routed = tr.profile !== '' || tr.score !== 0 || tr.filters.length + tr.candidates.length + tr.fallbacks.length > 0;
		return [{ id: 'summary', label: 'Summary' }, ...(routed ? [{ id: 'routing', label: 'Routing' }] : []), ...(tr.toolCalls.length ? [{ id: 'tools', label: 'Tools' }] : []), { id: 'bodies', label: 'Bodies' }];
	}
	// Each milestone with the time it took after the one before
	const strip = $derived.by((): FactItem[] => {
		if (!t) return [];
		const s = started(t);
		const fb = date(t.firstByteAt)?.getTime();
		const ft = firstToken(t);
		const end = finished(t);
		const out: FactItem[] = [{ id: 'started', label: 'started', value: clock(t.startedAt) }];
		if (fb) out.push({ id: 'firstbyte', label: 'first byte', value: ms(fb - s), tip: clock(t.firstByteAt) });
		if (ft) out.push({ id: 'firsttoken', label: 'first token', value: ms(ft - (fb ?? s)), tip: clock(t.firstTokenAt) });
		if (end) out.push({ id: 'finished', label: 'finished', value: ms(end - (ft ?? fb ?? s)), tip: clock(t.finishedAt) });
		return out;
	});

	const runtimeStrip = $derived.by((): FactItem[] => {
		if (!t || !hasRuntimeTimings(t)) return [];
		const out: FactItem[] = [];
		const dTps = decodeTps(t);
		const pTps = promptTps(t);
		const acc = draftAcceptancePct(t);
		if (pTps !== undefined) {
			out.push({
				id: 'prompt-tps',
				label: 'prompt speed',
				value: tokensPerSecond(pTps),
				note: [t.promptEvalTokens ? `${num(t.promptEvalTokens)} tok` : '', t.promptEvalMs > 0 ? ms(t.promptEvalMs) : ''].filter(Boolean).join(' · ') || undefined
			});
		} else if (t.promptEvalMs > 0) {
			out.push({
				id: 'prompt-ms',
				label: 'prompt eval',
				value: ms(t.promptEvalMs),
				note: t.promptEvalTokens ? `${num(t.promptEvalTokens)} tok` : undefined
			});
		}
		if (dTps !== undefined) {
			out.push({
				id: 'predict-tps',
				label: 'decode speed',
				value: tokensPerSecond(dTps),
				note: [t.predictTokens ? `${num(t.predictTokens)} tok` : '', t.predictMs > 0 ? ms(t.predictMs) : ''].filter(Boolean).join(' · ') || undefined
			});
		} else if (t.predictMs > 0) {
			out.push({
				id: 'predict-ms',
				label: 'predict time',
				value: ms(t.predictMs),
				note: t.predictTokens ? `${num(t.predictTokens)} tok` : undefined
			});
		}
		if (acc !== undefined) {
			out.push({
				id: 'draft-acc',
				label: 'draft acceptance',
				value: pct(acc, 1),
				note: `${num(t.draftAccepted)} / ${num(t.draftOffered)} accepted`
			});
		}
		return out;
	});
</script>

{#if t}
	<PanelHeader title={t.route || kindWord(t.kind)} lamp={t.status ? statusClassLamp(t.status) : 'warning'} shape={t.status ? 'filled' : 'half'} state={t.status ? String(t.status) : 'running'} subtitle={when(t.startedAt)} {onclose} />
	<PageTabs tabs={tabsOf(t)} active={tabsOf(t).some((x) => x.id === tab) ? tab : 'summary'} onchange={(x) => (tab = x)} />
	<div class="body">
		{#if !tabsOf(t).some((x) => x.id === tab) || tab === 'summary'}
			{@const pTps = promptTps(t)}
			{@const dTps = decodeTps(t)}
			{@const acc = draftAcceptancePct(t)}
			<Stack gap={16}>
				<Facts items={strip} size="section" />
				{#if runtimeStrip.length}
					<Section title="Runtime timings" level={3}>
						<Facts items={runtimeStrip} size="section" />
					</Section>
				{/if}
				{#if t.error}<p class="error-text failure">{t.error}</p>{/if}
				<KeyRows
					rows={[
						{ label: 'request id', value: t.requestId || t.id, mono: true, copy: true },
						{ label: 'pool', value: t.poolId },
						{ label: 'endpoint', value: t.endpoint, mono: true },
						{ label: 'credential', value: t.credential },
						{ label: 'kind', value: kindWord(t.kind) },
						{ label: 'client api', value: enumLabel(ApiFlavorSchema, t.clientApi) },
						{ label: 'upstream api', value: enumLabel(ApiFlavorSchema, t.upstreamApi) },
						{ label: 'stream', value: t.stream ? 'yes' : 'no' },
						{ label: 'finish reason', value: t.stop },
						{ label: 'tokens', value: `${num(t.promptTokens)} in, ${num(t.completionTokens)} out` },
						{ label: 'cached', value: t.cachedTokens ? num(t.cachedTokens) : '' },
						{ label: 'prompt eval', value: [t.promptEvalMs > 0 ? ms(t.promptEvalMs) : '', t.promptEvalTokens ? `${num(t.promptEvalTokens)} tok` : '', pTps ? tokensPerSecond(pTps) : ''].filter(Boolean).join(' · ') },
						{ label: 'predict', value: [t.predictMs > 0 ? ms(t.predictMs) : '', t.predictTokens ? `${num(t.predictTokens)} tok` : '', dTps ? tokensPerSecond(dTps) : ''].filter(Boolean).join(' · ') },
						{ label: 'draft', value: acc !== undefined ? `${num(t.draftAccepted)} of ${num(t.draftOffered)} accepted (${pct(acc, 1)})` : '' },
						{ label: 'queued behind', value: t.queuedBehind ? num(t.queuedBehind) : '' },
						{ label: 'queue wait', value: t.queueWaitMs ? ms(t.queueWaitMs) : '' },
						{ label: 'objective', value: t.objective ? `${t.objective}, ${t.objectiveAttained ? 'met' : 'missed'}` : '' },
						{ label: 'priority', value: t.objective ? String(t.priority) : '' },
						{ label: 'owner', value: t.owner },
						{ label: 'remote', value: t.remote, mono: true },
						{ label: 'node', value: live.nodes.get(t.nodeId)?.name ?? t.nodeId },
						{ label: 'entry node', value: live.nodes.get(t.entryNode)?.name ?? t.entryNode },
						{ label: 'instances', value: t.seats.map((s) => live.instances.get(s)?.name ?? s).join(', ') },
						{ label: 'relay', value: t.relay }
					]}
				/>
			</Stack>
		{:else if tab === 'routing'}
			<Stack gap={24}>
				{#if t.profile || t.score}
					<KeyRows rows={[{ label: 'profile', value: t.profile }, { label: 'score', value: t.score ? t.score.toFixed(3) : '' }]} />
				{/if}
				{#if t.filters.length}
					<Section title="Filters" level={3}>
						<List head={{ primary: 'Filter', facts: ['Dropped'] }}>
							{#each t.filters as f (f.name)}
								<ListRow primary={f.name} primaryTip={f.dropped.join('\n') || undefined} facts={[{ value: num(f.dropped.length) }]} />
							{/each}
						</List>
					</Section>
				{/if}
				{#if t.candidates.length}
					<Section title="Candidates" level={3}>
						<List head={{ primary: 'Endpoint', facts: ['Score'] }}>
							{#each t.candidates as c (c.endpoint)}
								<ListRow primary={c.endpoint} primaryKind="address" primaryTip={Object.entries(c.byScorer).map(([k, v]) => `${k} ${v.toFixed(3)}`).join('\n')} facts={[{ value: c.score.toFixed(3) }]} />
							{/each}
						</List>
					</Section>
				{/if}
				{#if t.fallbacks.length}
					<Section title="Fallbacks" level={3}>
						<List head={{ primary: 'Address', secondary: 'Reason', facts: ['Credential'] }}>
							{#each t.fallbacks as f, i (i)}
								<ListRow primary={f.address || f.poolId} primaryKind={f.address ? 'address' : 'name'} primaryTip={f.poolId || undefined} secondary={f.reason} secondaryKind="message" facts={[{ value: f.credential }]}>
									{#snippet badges()}{#if f.poolId}<StateWord label="decided again" lamp="muted" />{/if}{#if f.requestWritten}<StateWord label="sent" lamp="warning" />{/if}{/snippet}
								</ListRow>
							{/each}
						</List>
					</Section>
				{/if}
			</Stack>
		{:else if tab === 'tools'}
			<List head={{ primary: 'Tool', secondary: 'Server', facts: ['Duration'] }}>
				{#each t.toolCalls as c (c.id)}
					<ListRow lamp={c.failed ? 'error' : 'success'} primary={c.name} secondary={c.server} secondaryWidth="24ch" facts={[{ value: ms(c.tookMs) }]}>
						{#snippet expand()}
							<span class="label">Arguments</span>
							<Body text={c.arguments} maxHeight="16rem" />
							{#if c.result}
								<span class="label">Result</span>
								<Body text={c.result} maxHeight="24rem" />
							{/if}
						{/snippet}
					</ListRow>
				{/each}
			</List>
		{:else}
			<Bodies trace={t} {conversation} />
		{/if}
	</div>
{:else if error}
	<PanelHeader title="Trace" {onclose} />
	<Empty text="Trace failed to load" hint={error} action="Back" onclick={onclose} />
{:else}
	<PanelHeader title="Trace" {onclose} />
	<Skeleton rows={6} kind="facts" />
{/if}

<style>
	.body {
		margin-top: var(--nebu-space-4);
	}
	.failure {
		overflow-wrap: anywhere;
		white-space: pre-wrap;
	}
</style>
