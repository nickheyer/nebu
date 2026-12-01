<script lang="ts">
	import { create } from '@bufbuild/protobuf';
	import { Code } from '@connectrpc/connect';
	import { untrack } from 'svelte';
	import { NeoButton } from '#lib/neo/buttons/index.js';
	import { isCode, reason, rpc } from '#lib/api/transport.js';
	import { canRecord, clock, Recorder, toWav } from '#lib/pages/chat/voice.svelte.js';
	import { VoiceKind, VoiceSchema, type SpeechRoute } from '#lib/proto/nebu/v1/voice_pb.js';
	import { toast } from '#lib/shell/notify.svelte.js';
	import Dialog from '#lib/ui/Dialog.svelte';
	import FieldRow from '#lib/ui/fields/FieldRow.svelte';
	import Segmented from '#lib/ui/fields/Segmented.svelte';
	import Select from '#lib/ui/fields/Select.svelte';
	import Switch from '#lib/ui/fields/Switch.svelte';
	import Text from '#lib/ui/fields/Text.svelte';
	import Textarea from '#lib/ui/fields/Textarea.svelte';
	import type { Option } from '#lib/ui/fields/types.js';
	import Row from '#lib/ui/layout/Row.svelte';
	import MicrophoneIcon from 'phosphor-svelte/lib/MicrophoneIcon';
	import PlayIcon from 'phosphor-svelte/lib/PlayIcon';
	import StopIcon from 'phosphor-svelte/lib/StopIcon';
	import UploadSimpleIcon from 'phosphor-svelte/lib/UploadSimpleIcon';
	import XIcon from 'phosphor-svelte/lib/XIcon';

	// Makes a voice one of three ways, each heard before it is kept
	let {
		open = $bindable(false),
		routes,
		transcribes,
		canShare,
		onsaved
	}: { open?: boolean; routes: SpeechRoute[]; transcribes: boolean; canShare: boolean; onsaved: () => void } = $props();

	type Way = 'clone' | 'design' | 'preset';

	// The rate a voice's clip is kept at
	const rate = 24_000;
	const firstLine = 'Hello. This is how I sound when I read to you, a sentence or two at a time, for as long as you like.';

	const ways: Option<Way>[] = [
		{ value: 'clone', label: 'From a recording' },
		{ value: 'design', label: 'From a description' },
		{ value: 'preset', label: "One of a model's own" }
	];

	let way = $state<Way>('clone');
	let name = $state('');
	let description = $state('');
	let language = $state('');
	let route = $state<string>();
	let shared = $state(false);
	let consent = $state('');
	let line = $state(firstLine);
	let saving = $state(false);

	// The recording a voice is cloned from, as the daemon will keep it, and what it says
	const recorder = new Recorder();
	let clip = $state<Uint8Array>();
	let clipUrl = $state('');
	let kept = $state(0);
	let transcript = $state('');
	let reading = $state(false);
	let unheard = $state('');
	let picker = $state<HTMLInputElement>();

	// The design of a voice, by the family's own words where it has them, and the take made of it
	let picks = $state<Record<string, string | undefined>>({});
	let words = $state('');
	let take = $state<Uint8Array>();
	let takeUrl = $state('');
	let taking = $state(false);

	let preset = $state<string>();
	let presetName = $state('');

	// What was heard last, the take or the trial of a clone or preset
	let trial = $state('');
	let trying = $state(false);

	const fits = $derived(routes.filter((r) => (way === 'clone' ? r.family?.clones : way === 'design' ? r.family?.designs : r.family?.presets || r.presets.length > 0)));
	const routeOptions = $derived(fits.map((r): Option<string> => ({ value: r.name, label: r.name, description: r.family?.name })));
	const chosen = $derived(fits.find((r) => r.name === route) ?? (way === 'clone' ? undefined : fits[0]));
	const family = $derived(chosen?.family);
	const attributes = $derived(family?.attributes ?? []);
	const design = $derived(attributes.length ? attributes.map((a) => picks[a.id]).filter(Boolean).join(', ') : words.trim());
	const presetOptions = $derived((chosen?.presets ?? []).map((p): Option<string> => ({ value: p, label: p })));
	const picked = $derived(presetOptions.length ? (preset ?? '') : presetName.trim());
	const span = $derived(family?.clipMinSeconds && family.clipMaxSeconds ? `${family.clipMinSeconds} to ${family.clipMaxSeconds} seconds` : 'three to ten seconds');

	const needs = $derived.by(() => {
		if (fits.length === 0) return way === 'clone' ? 'No running model clones a voice' : way === 'design' ? 'No running model takes a description of a voice' : 'No running model has voices of its own';
		if (way === 'clone' && !clip) return 'Record or choose a recording';
		if (way === 'clone' && !transcript.trim()) return 'Write exactly what the recording says';
		if (way === 'design' && !design) return 'Describe the voice';
		if (way === 'design' && !take) return 'Generate a take to hear it first';
		if (way === 'preset' && !picked) return "Name the model's voice";
		if (!name.trim()) return 'Name the voice';
		if (way === 'clone' && shared && !consent.trim()) return 'Say who agreed to their voice being shared';
		return '';
	});

	function free(url: string) {
		if (url) URL.revokeObjectURL(url);
	}

	function reset() {
		recorder.cancel();
		free(clipUrl);
		free(takeUrl);
		free(trial);
		way = 'clone';
		name = description = language = consent = transcript = unheard = words = presetName = '';
		route = preset = undefined;
		shared = false;
		line = firstLine;
		clip = take = undefined;
		clipUrl = takeUrl = trial = '';
		kept = 0;
		picks = {};
	}

	// The form starts over each time it opens, and at no other time: what it reads while clearing itself is not what
	// it waits on
	$effect(() => {
		if (open) untrack(reset);
	});

	// A design changed since its take was made is no longer the voice the take is of
	$effect(() => {
		void design;
		void chosen?.name;
		untrack(() => {
			free(takeUrl);
			take = undefined;
			takeUrl = '';
		});
	});

	function urlOf(wav: Uint8Array): string {
		return URL.createObjectURL(new Blob([new Uint8Array(wav)], { type: 'audio/wav' }));
	}

	// Takes a recording: decoded here, then written out and measured by the daemon as it would keep it
	async function use(recording: Blob) {
		reading = true;
		unheard = '';
		try {
			const wav = new Uint8Array(await (await toWav(recording, rate)).arrayBuffer());
			free(clipUrl);
			clip = wav;
			clipUrl = urlOf(wav);
			kept = 0;
			try {
				const res = await rpc.voices.transcribeSample({ sample: wav, language: language.trim() });
				kept = res.sample?.seconds ?? 0;
				if (!transcript.trim()) transcript = res.text;
			} catch (err) {
				// With nothing running that transcribes, the words are the person's to type. Anything else is the recording's fault
				if (!isCode(err, Code.Unavailable)) throw err;
				unheard = reason(err);
			}
		} catch (err) {
			free(clipUrl);
			clip = undefined;
			clipUrl = '';
			toast.error('That recording cannot be a voice', reason(err));
		} finally {
			reading = false;
		}
	}

	async function record() {
		if (!canRecord) return void toast.error('Microphone unavailable', 'The browser lends the microphone only to a page served over https or from localhost');
		if (recorder.on) return recorder.stop();
		try {
			const recording = await recorder.record(30);
			if (recording) await use(recording);
		} catch (err) {
			toast.error('Recording failed', reason(err));
		}
	}

	function chose() {
		const file = picker?.files?.[0];
		if (picker) picker.value = '';
		if (file) void use(file);
	}

	// The voice as it would be saved
	function voice() {
		const base = { name: name.trim(), description: description.trim(), language: language.trim(), shared, consent: consent.trim() };
		if (way === 'clone') return create(VoiceSchema, { ...base, kind: VoiceKind.CLONED, model: chosen?.name ?? '', transcript: transcript.trim() });
		if (way === 'design') return create(VoiceSchema, { ...base, kind: VoiceKind.DESIGNED, model: chosen?.name ?? '', instructions: design });
		return create(VoiceSchema, { ...base, kind: VoiceKind.PRESET, model: chosen?.name ?? '', preset: picked });
	}

	// Speaks the design once. Every take is another voice that fits it, and the one kept is the one heard
	async function generate() {
		taking = true;
		try {
			const res = await rpc.voices.previewVoice({ voice: voice(), text: line.trim() || firstLine });
			free(takeUrl);
			take = res.audio;
			takeUrl = urlOf(res.audio);
		} catch (err) {
			toast.error('The voice could not be made', reason(err));
		} finally {
			taking = false;
		}
	}

	// Speaks the sentence in the clone or the preset as it stands
	async function hear() {
		trying = true;
		try {
			const res = await rpc.voices.previewVoice({ voice: voice(), sample: way === 'clone' ? clip : undefined, text: line.trim() || firstLine });
			free(trial);
			trial = urlOf(res.audio);
		} catch (err) {
			toast.error('The voice could not be heard', reason(err));
		} finally {
			trying = false;
		}
	}

	async function save() {
		saving = true;
		try {
			await rpc.voices.createVoice({ voice: voice(), sample: way === 'clone' ? clip : way === 'design' ? take : undefined, text: way === 'design' ? line.trim() || firstLine : '' });
			toast.success(`Made ${name.trim()}`);
			open = false;
			onsaved();
		} catch (err) {
			toast.error('The voice was not saved', reason(err));
		} finally {
			saving = false;
		}
	}
</script>

<Dialog bind:open title="New voice" confirm="Save" width="wide" busy={saving} {needs} onconfirm={save} onclose={() => recorder.cancel()}>
	<Segmented bind:value={way} options={ways} aria="How the voice is made" />
	{#if fits.length === 0}
		<p class="secondary">{needs}. Run a speech model, such as OmniVoice, and come back.</p>
	{:else if way === 'clone'}
		<p class="secondary">A voice is copied from {span} of one person speaking, with no music and no one else talking. Clone only a voice whose owner agreed to it.</p>
		<Row gap={8}>
			<NeoButton elevation={2} color={recorder.on ? 'error' : undefined} loading={reading} onclick={record}>
				{#snippet icon()}{#if recorder.on}<StopIcon size={16} weight="fill" />{:else}<MicrophoneIcon size={16} />{/if}{/snippet}{recorder.on ? `Stop at ${clock(recorder.seconds)}` : clip ? 'Record again' : 'Record'}
			</NeoButton>
			{#if recorder.on}
				<NeoButton text onclick={() => recorder.cancel()}>{#snippet icon()}<XIcon size={16} />{/snippet}Cancel</NeoButton>
			{:else}
				<NeoButton elevation={2} disabled={reading} onclick={() => picker?.click()}>{#snippet icon()}<UploadSimpleIcon size={16} />{/snippet}Choose a file</NeoButton>
			{/if}
			<input bind:this={picker} type="file" accept="audio/*,video/webm,video/mp4" hidden onchange={chose} />
		</Row>
		{#if clip}
			<audio controls src={clipUrl}></audio>
			{#if kept > 0}<p class="secondary">Kept as {kept.toFixed(1)} seconds, its quiet ends cut{kept >= 19.9 ? ' and its length held to twenty' : ''}.</p>{/if}
			<Textarea bind:value={transcript} label="What it says" info="A speech model carries on from the clip and its words, so a wrong word here spoils the voice" message={unheard ? `Type exactly what is said: ${unheard}` : transcribes ? 'Written out for you. Correct anything it got wrong' : undefined} rows={2} maxRows={6} max={4000} />
		{/if}
		{#if routeOptions.length > 1}
			<Select bind:value={route} options={routeOptions} label="For" unset="any running model that clones" clearable />
		{/if}
	{:else if way === 'design'}
		<p class="secondary">The model speaks a sentence as the voice you describe, another voice each time you ask. The take you keep becomes the voice, so it sounds the same from then on.</p>
		{#if routeOptions.length > 1}
			<Select value={chosen?.name} options={routeOptions} label="Model" onchange={(v) => (route = v)} />
		{/if}
		{#if attributes.length}
			<div class="grid">
				{#each attributes as a (a.id)}
					<Select bind:value={picks[a.id]} options={a.choices.map((c) => ({ value: c, label: c }))} label={a.label} info={a.note || undefined} unset="any" clearable />
				{/each}
			</div>
		{:else}
			<Textarea bind:value={words} label="Description" placeholder="A warm, low voice, unhurried, with a slight rasp" rows={2} maxRows={5} max={4000} />
		{/if}
		<Text bind:value={line} label="Says" info="The sentence the voice is heard and kept saying" max={1000} />
		<Row gap={8}>
			<NeoButton elevation={2} loading={taking} disabled={!design} onclick={generate}>{#snippet icon()}<PlayIcon size={16} weight="fill" />{/snippet}{take ? 'Another take' : 'Generate'}</NeoButton>
			{#if take}<audio controls autoplay src={takeUrl}></audio>{/if}
		</Row>
	{:else}
		<p class="secondary">A name the model speaks in by itself, kept under a name of your own.</p>
		<FieldRow>
			{#if routeOptions.length > 1}
				<Select value={chosen?.name} options={routeOptions} label="Model" onchange={(v) => ((route = v), (preset = undefined))} />
			{/if}
			{#if presetOptions.length}
				<Select bind:value={preset} options={presetOptions} label="Its voice" search={presetOptions.length > 8} required />
			{:else}
				<Text bind:value={presetName} label="Its voice" info="The model's own name for the voice" max={128} required />
			{/if}
		</FieldRow>
	{/if}
	{#if fits.length > 0}
		{#if way !== 'design' && (way === 'preset' ? picked : clip && transcript.trim())}
			<Row gap={8} align="flex-end" wrap={false}>
				<span class="grow"><Text bind:value={line} label="Hear it say" max={1000} /></span>
				<span class="trail"><NeoButton elevation={2} loading={trying} onclick={hear}>{#snippet icon()}<PlayIcon size={16} weight="fill" />{/snippet}Hear it</NeoButton></span>
			</Row>
			{#if trial}<audio controls autoplay src={trial}></audio>{/if}
		{/if}
		<FieldRow>
			<Text bind:value={name} label="Name" info="What a request's voice field says" max={64} required />
			<Text bind:value={language} label="Language" info="What it speaks unless a request names another" unset="whatever the text is in" max={64} />
		</FieldRow>
		<Text bind:value={description} label="Description" max={1000} />
		{#if canShare}
			<Switch bind:checked={shared} label="Share with every account" />
			{#if shared && way === 'clone'}
				<Text bind:value={consent} label="Consent" info="Who agreed to their voice being copied, and how" max={1000} required />
			{/if}
		{/if}
	{/if}
</Dialog>

<style>
	audio {
		width: 100%;
		height: 36px;
	}
	.grid {
		display: grid;
		grid-template-columns: repeat(auto-fill, minmax(12rem, 1fr));
		gap: var(--nebu-space-3);
	}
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
	p {
		margin: 0;
	}
</style>
