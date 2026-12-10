<script lang="ts">
	import { onDestroy } from 'svelte';
	import { NeoButton } from '#lib/neo/buttons/index.js';
	import { audioFormat, transcribe } from '#lib/api/gateway.js';
	import { isCancel, reason } from '#lib/api/transport.js';
	import { decode, wavOf } from '#lib/audio/pcm.js';
	import { canRecord, clock, Recorder, toWav } from '#lib/pages/chat/voice.svelte.js';
	import { languageOptions, transcriberNote } from '#lib/pages/voices/voices.js';
	import type { TranscriptionRoute } from '#lib/proto/nebu/v1/voice_pb.js';
	import { toast } from '#lib/shell/notify.svelte.js';
	import CopyButton from '#lib/ui/CopyButton.svelte';
	import Select from '#lib/ui/fields/Select.svelte';
	import Text from '#lib/ui/fields/Text.svelte';
	import Row from '#lib/ui/layout/Row.svelte';
	import Stack from '#lib/ui/layout/Stack.svelte';
	import MicrophoneIcon from 'phosphor-svelte/lib/MicrophoneIcon';
	import StopIcon from 'phosphor-svelte/lib/StopIcon';
	import UploadSimpleIcon from 'phosphor-svelte/lib/UploadSimpleIcon';
	import XIcon from 'phosphor-svelte/lib/XIcon';

	// Transcribes a recording through a route, with how long that took beside the recording length.
	let { route }: { route: TranscriptionRoute } = $props();

	// The rate a recording is measured at
	const rate = 16_000;

	const recorder = new Recorder();
	let language = $state('');
	let heard = $state<string>();
	let measured = $state('');
	let busy = $state(false);
	let picker = $state<HTMLInputElement>();
	let abort: AbortController | undefined;

	const languages = $derived(route.languages);

	// The recording length, none for one this browser cannot decode
	async function length(clip: Blob): Promise<number | undefined> {
		try {
			return (await decode(clip, rate)).length / rate;
		} catch {
			return undefined;
		}
	}

	async function write(clip: File, seconds: number | undefined) {
		abort?.abort();
		const mine = new AbortController();
		abort = mine;
		busy = true;
		heard = undefined;
		measured = '';
		const started = performance.now();
		try {
			const text = await transcribe(route.name, clip, clip.name, mine.signal, language.trim());
			const took = (performance.now() - started) / 1000;
			heard = text;
			const time = took < 0.1 ? 'under 0.1 seconds' : `${took.toFixed(1)}s`;
			// A speed is worth showing only for a wait long enough to measure
			const pace = seconds && took >= 0.1 ? `, ${(seconds / took).toFixed(1)} times real-time speed` : '';
			measured = seconds ? `${clock(Math.round(seconds))} of audio transcribed in ${time}${pace}` : `Transcribed in ${time}`;
		} catch (err) {
			if (!isCancel(err)) toast.error(`${route.name} could not transcribe the recording`, reason(err));
		} finally {
			if (abort === mine) {
				abort = undefined;
				busy = false;
			}
		}
	}

	async function record() {
		if (!canRecord) return void toast.error('Microphone unavailable', 'Microphone access requires HTTPS or localhost');
		if (recorder.on) return recorder.stop();
		try {
			const recording = await recorder.record();
			if (!recording) return;
			const wav = await toWav(recording, rate);
			await write(new File([wav], 'recording.wav', { type: 'audio/wav' }), (wav.size - 44) / 2 / rate);
		} catch (err) {
			toast.error('Recording failed', reason(err));
		}
	}

	async function chose() {
		const file = picker?.files?.[0];
		if (picker) picker.value = '';
		if (!file) return;
		try {
			if (audioFormat(file.type)) {
				await write(file, await length(file));
			} else {
				const pcm = await decode(file, rate);
				const wav = wavOf(pcm, rate);
				const out = new File([wav], `${file.name.replace(/\.[^.]*$/, '') || 'audio'}.wav`, { type: 'audio/wav' });
				await write(out, pcm.length / rate);
			}
		} catch (err) {
			toast.error(`${file.name} could not be read`, reason(err));
		}
	}

	onDestroy(() => {
		recorder.cancel();
		abort?.abort();
	});
</script>

<Stack gap={12}>
	<p class="secondary">{transcriberNote(route)}</p>
	<Row gap={8} align="flex-end">
		<NeoButton elevation={2} color={recorder.on ? 'error' : undefined} loading={busy && !recorder.on} onclick={record}>
			{#snippet icon()}{#if recorder.on}<StopIcon size={16} weight="fill" />{:else}<MicrophoneIcon size={16} />{/if}{/snippet}{recorder.on ? `Stop at ${clock(recorder.seconds)}` : 'Record'}
		</NeoButton>
		{#if recorder.on}
			<NeoButton text onclick={() => recorder.cancel()}>{#snippet icon()}<XIcon size={16} />{/snippet}Cancel</NeoButton>
		{:else}
			<NeoButton elevation={2} disabled={busy} onclick={() => picker?.click()}>{#snippet icon()}<UploadSimpleIcon size={16} />{/snippet}Choose a file</NeoButton>
		{/if}
		<input bind:this={picker} type="file" accept="audio/*,video/webm,video/mp4" hidden onchange={chose} />
		<span class="language">
			{#if languages.length}
				<Select bind:value={() => language || undefined, (v) => (language = v ?? '')} options={languageOptions(languages, language)} label="Language" placeholder="Detected from the recording" search compact clearable />
			{:else}
				<Text bind:value={language} label="Language" placeholder="Detected from the recording" compact />
			{/if}
		</span>
	</Row>
	{#if heard !== undefined}
		<div class="heard">
			<p class="words">{heard || 'No speech detected'}</p>
			{#if heard}<CopyButton text={heard} label="Copy the transcript" />{/if}
		</div>
		<p class="secondary">{measured}</p>
	{/if}
</Stack>

<style>
	p {
		margin: 0;
	}
	.language {
		flex: 1 1 12rem;
		min-width: 0;
	}
	.heard {
		display: flex;
		gap: var(--nebu-space-2);
		align-items: flex-start;
		min-width: 0;
	}
	.words {
		flex: 1 1 auto;
		min-width: 0;
		overflow-wrap: anywhere;
		white-space: pre-wrap;
	}
</style>
