<script lang="ts">
	import { onDestroy } from 'svelte';
	import { NeoButton } from '#lib/neo/buttons/index.js';
	import { speak } from '#lib/api/gateway.js';
	import { isCancel, reason, rpc } from '#lib/api/transport.js';
	import { PcmPlayer } from '#lib/audio/pcm.js';
	import ParamsForm from '#lib/pages/serve/ParamsForm.svelte';
	import { keepSettings, languageOptions, unsetVoice, voiceOptions } from '#lib/pages/voices/voices.js';
	import type { SpeechRoute, Voice } from '#lib/proto/nebu/v1/voice_pb.js';
	import { toast } from '#lib/shell/notify.svelte.js';
	import FieldRow from '#lib/ui/fields/FieldRow.svelte';
	import Select from '#lib/ui/fields/Select.svelte';
	import Text from '#lib/ui/fields/Text.svelte';
	import Row from '#lib/ui/layout/Row.svelte';
	import Stack from '#lib/ui/layout/Stack.svelte';
	import PlayIcon from 'phosphor-svelte/lib/PlayIcon';
	import StopIcon from 'phosphor-svelte/lib/StopIcon';

	// Speaks a sentence through a speech route with a voice and settings picked here, with time to first audio.
	let { route }: { route: SpeechRoute } = $props();

	let line = $state('Hello. This is how I sound when I read to you.');
	let busy = $state(false);
	let measured = $state('');
	let picked = $state<string>();
	let language = $state('');
	let params = $state<Record<string, string>>({});
	let kept = $state.raw<Voice[]>([]);
	let abort: AbortController | undefined;
	let player: PcmPlayer | undefined;

	const settings = $derived(route.params);
	const languages = $derived(route.languages);
	const voices = $derived(voiceOptions(route, kept, picked));

	// The kept voices are listed once, quietly
	$effect(() => {
		void route.name;
		let stale = false;
		rpc.voices
			.listVoices({})
			.then((res) => {
				if (!stale) kept = res.voices;
			})
			.catch(() => undefined);
		return () => {
			stale = true;
		};
	});

	// A route that changed under the box keeps what it still lists
	$effect(() => {
		const list = settings;
		if (Object.keys(params).some((n) => !list.some((p) => p.name === n))) params = keepSettings(params, list);
	});

	function stop() {
		abort?.abort();
		player?.stop();
		abort = player = undefined;
		busy = false;
	}

	async function say() {
		if (busy) return stop();
		busy = true;
		measured = '';
		const mine = new AbortController();
		abort = mine;
		const out = new PcmPlayer();
		player = out;
		const started = performance.now();
		let first = 0;
		let seconds = 0;
		try {
			for await (const { samples, rate } of speak({ model: route.name, input: line.trim(), voice: picked, language, params }, mine.signal)) {
				if (!first) first = performance.now() - started;
				seconds += samples.length / rate;
				out.push(samples, rate);
			}
			measured = `First audio after ${(first / 1000).toFixed(2)}s, ${seconds.toFixed(1)}s spoken in ${((performance.now() - started) / 1000).toFixed(1)}s`;
			out.end();
			await out.done;
		} catch (err) {
			if (!isCancel(err)) toast.error(`${route.name} could not generate speech`, reason(err));
		} finally {
			if (abort === mine) stop();
		}
	}

	onDestroy(stop);
</script>

<Stack gap={12}>
	<FieldRow>
		<Select bind:value={picked} options={voices} label="Voice" unset={unsetVoice(route)} message={voices.length ? undefined : `${route.name} has no built-in or saved voices`} search={voices.length > 8} clearable />
		{#if languages.length}
			<Select bind:value={() => language || undefined, (v) => (language = v ?? '')} options={languageOptions(languages, language)} label="Language" unset="Detect from text" search clearable />
		{:else}
			<Text bind:value={language} label="Language" unset="Detect from text" />
		{/if}
	</FieldRow>
	{#if settings.length}
		<ParamsForm params={settings} bind:values={params} restingWord="Model default" title="Settings" />
	{/if}
	<Row gap={8} align="flex-end" wrap={false}>
		<span class="grow"><Text bind:value={line} label="Say" message={measured || undefined} /></span>
		<span class="trail">
			<NeoButton elevation={2} disabled={!line.trim()} onclick={say}>
				{#snippet icon()}{#if busy}<StopIcon size={16} weight="fill" />{:else}<PlayIcon size={16} weight="fill" />{/if}{/snippet}{busy ? 'Stop' : 'Preview'}
			</NeoButton>
		</span>
	</Row>
</Stack>

<style>
	.grow {
		flex: 1 1 auto;
		min-width: 0;
	}
	.trail {
		display: inline-flex;
		flex: 0 0 auto;
		align-items: center;
		min-height: var(--nebu-input-height);
	}
</style>
