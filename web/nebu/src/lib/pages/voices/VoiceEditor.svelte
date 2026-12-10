<script lang="ts">
	import { create } from '@bufbuild/protobuf';
	import { Code } from '@connectrpc/connect';
	import { onDestroy, untrack } from 'svelte';
	import { NeoButton } from '#lib/neo/buttons/index.js';
	import { isCode, reason, rpc } from '#lib/api/transport.js';
	import { canRecord, clock, Recorder, toWav } from '#lib/pages/chat/voice.svelte.js';
	import ParamsForm from '#lib/pages/serve/ParamsForm.svelte';
	import { keepSettings, languageOptions, ownOptions, routeOptions, speedSetting } from '#lib/pages/voices/voices.js';
	import { VoiceKind, VoiceSchema, type SpeechRoute, type Voice } from '#lib/proto/nebu/v1/voice_pb.js';
	import { toast } from '#lib/shell/notify.svelte.js';
	import Dialog from '#lib/ui/Dialog.svelte';
	import FieldRow from '#lib/ui/fields/FieldRow.svelte';
	import Segmented from '#lib/ui/fields/Segmented.svelte';
	import Select from '#lib/ui/fields/Select.svelte';
	import Slider from '#lib/ui/fields/Slider.svelte';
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

	// Makes a voice one of three ways, or changes one already kept, drawn from what the chosen route takes
	let {
		open = $bindable(false),
		voice,
		routes,
		transcribes,
		canShare,
		onsaved
	}: { open?: boolean; voice?: Voice; routes: SpeechRoute[]; transcribes: boolean; canShare: boolean; onsaved: () => void } = $props();

	type Way = 'clone' | 'design' | 'preset';

	// The rate a recording that is no WAV file is decoded at, the one browsers record at
	const rate = 48_000;
	const firstLine = 'Hello. This is how I sound when I read to you, a sentence or two at a time, for as long as you like.';

	const ways: Option<Way>[] = [
		{ value: 'clone', label: 'From a recording' },
		{ value: 'design', label: 'From a description' },
		{ value: 'preset', label: "Built-in voice" }
	];
	const waysOf: Partial<Record<VoiceKind, Way>> = { [VoiceKind.CLONED]: 'clone', [VoiceKind.DESIGNED]: 'design', [VoiceKind.PRESET]: 'preset' };

	// The voice being changed, as it was when the form opened
	let editing = $state<Voice>();
	let way = $state<Way>('clone');
	let name = $state('');
	let description = $state('');
	let language = $state('');
	let route = $state<string>();
	let shared = $state(false);
	let consent = $state('');
	let line = $state(firstLine);
	let saving = $state(false);
	// What the voice keeps for its model: settings by name, a style, and a speaking rate where the model lists none
	let params = $state<Record<string, string>>({});
	let style = $state('');
	let speed = $state<number>();

	// The recording a voice is cloned from, as the daemon will keep it, and what it says
	const recorder = new Recorder();
	let clip = $state<Uint8Array>();
	let clipUrl = $state('');
	let kept = $state(0);
	let transcript = $state('');
	let reading = $state(false);
	let unheard = $state('');
	let picker = $state<HTMLInputElement>();

	// The design of a voice and the take made of it
	let words = $state('');
	let take = $state<Uint8Array>();
	let takeUrl = $state('');
	let taking = $state(false);

	let preset = $state<string>();
	let presetName = $state('');

	// What was heard last of the voice as it stands
	let trial = $state('');
	let trying = $state(false);

	const kind = $derived(editing ? (waysOf[editing.kind] ?? 'clone') : way);
	// Whether a route says it speaks a voice of this kind
	const says = (r: SpeechRoute) => (kind === 'clone' ? r.reference : kind === 'design' ? r.reference && r.instructions : r.voices.length > 0 || r.anyVoice);
	// Every route, the ones that say they speak a voice of this kind first
	const fits = $derived([...routes].sort((a, b) => Number(says(b)) - Number(says(a))));
	const choices = $derived(routeOptions(fits, editing ? route : undefined));
	// A designed or preset voice is for one route, a clone or a voice being changed for any
	const chosen = $derived(fits.find((r) => r.name === route) ?? (editing || kind === 'clone' ? undefined : fits[0]));
	const gone = $derived(!!route && !routes.some((r) => r.name === route));
	const settings = $derived(chosen?.params ?? []);
	const ownSpeed = $derived(settings.some((p) => p.name === speedSetting));
	// Settings the voice keeps that its route does not list
	const strays = $derived(chosen ? Object.keys(params).filter((n) => !settings.some((p) => p.name === n)) : []);
	const design = $derived(words.trim());
	const presetOptions = $derived.by(() => {
		const own = ownOptions(chosen);
		if (own.length && preset && !own.some((o) => o.value === preset)) own.push({ value: preset, label: preset, description: `not a voice ${chosen?.name} lists` });
		return own;
	});
	const picked = $derived(presetOptions.length ? (preset ?? '') : presetName.trim());
	const unpicked = $derived(presetOptions.length ? "Pick one of the model's voices" : "Name the model's voice");
	const languages = $derived(chosen?.languages ?? []);
	// A style is offered where the route reads instructions, and shown wherever the voice holds one
	const styled = $derived(kind !== 'design' && (!!chosen?.instructions || style !== ''));
	const hearable = $derived(editing ? kind !== 'preset' || !!picked : kind === 'preset' ? !!picked : kind === 'clone' && !!clip);
	// A design is spoken by a model and a preset is one of a model's, so each needs one running
	const modelless = $derived(!editing && kind !== 'clone' && fits.length === 0);

	const needs = $derived.by(() => {
		if (editing) {
			if (!name.trim()) return 'Name the voice';
			if (kind === 'preset' && !picked) return unpicked;
			return '';
		}
		if (modelless) return 'No speech model is running';
		if (kind === 'clone' && !clip) return 'Record or choose a recording';
		if (kind === 'preset' && !picked) return unpicked;
		if (!name.trim()) return 'Name the voice';
		return '';
	});

	function free(url: string) {
		if (url) URL.revokeObjectURL(url);
	}

	onDestroy(() => {
		recorder.cancel();
		free(clipUrl);
		free(takeUrl);
		free(trial);
	});

	function reset() {
		recorder.cancel();
		free(clipUrl);
		free(takeUrl);
		free(trial);
		const v = voice;
		editing = v;
		way = 'clone';
		name = v?.name ?? '';
		description = v?.description ?? '';
		language = v?.language ?? '';
		consent = v?.consent ?? '';
		transcript = v?.transcript ?? '';
		style = v?.instructions ?? '';
		route = v?.model || undefined;
		preset = v?.preset || undefined;
		presetName = v?.preset ?? '';
		shared = v?.shared ?? false;
		params = { ...(v?.params ?? {}) };
		speed = v?.speed || undefined;
		unheard = words = '';
		line = firstLine;
		clip = take = undefined;
		clipUrl = takeUrl = trial = '';
		kept = 0;
	}

	// The form starts over each time it opens
	$effect(() => {
		if (open) untrack(reset);
	});

	// Fits the form to a route: settings it lists stay, and the rate goes among them where it lists one
	function fit(to: SpeechRoute | undefined) {
		const list = to?.params ?? [];
		const rated = params[speedSetting];
		params = keepSettings(params, list);
		if (list.some((p) => p.name === speedSetting)) {
			if (speed && !params[speedSetting]) params[speedSetting] = String(speed);
			speed = undefined;
		} else if (rated && Number(rated) > 0) {
			speed = Number(rated);
		}
		// A voice the new route does not list stays as a typed name
		if (preset && !ownOptions(to).some((o) => o.value === preset)) {
			presetName = preset;
			preset = undefined;
		}
	}

	function pick(next: string | undefined) {
		route = next;
		fit(next ? routes.find((r) => r.name === next) : undefined);
	}

	$effect(() => {
		void way;
		untrack(() => {
			if (!editing) fit(chosen);
		});
	});

	// A changed design drops its take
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

	// Takes a recording: a WAV file as it is and anything else decoded here, then transcribed and measured by the daemon
	async function use(recording: Blob) {
		reading = true;
		unheard = '';
		try {
			const raw = new Uint8Array(await recording.arrayBuffer());
			const riff = String.fromCharCode(...raw.subarray(0, 4)) === 'RIFF' && String.fromCharCode(...raw.subarray(8, 12)) === 'WAVE';
			const wav = riff ? raw : new Uint8Array(await (await toWav(recording, rate)).arrayBuffer());
			free(clipUrl);
			clip = wav;
			clipUrl = urlOf(wav);
			kept = 0;
			try {
				const res = await rpc.voices.transcribeSample({ sample: wav, language: language.trim() });
				kept = res.sample?.seconds ?? 0;
				if (!transcript.trim()) transcript = res.text;
			} catch (err) {
				// With nothing running that transcribes, the words are typed
				if (!isCode(err, Code.Unavailable)) throw err;
				unheard = reason(err);
			}
		} catch (err) {
			free(clipUrl);
			clip = undefined;
			clipUrl = '';
			toast.error('Cannot use this recording as a voice sample', reason(err));
		} finally {
			reading = false;
		}
	}

	async function record() {
		if (!canRecord) return void toast.error('Microphone unavailable', 'Microphone access requires HTTPS or localhost');
		if (recorder.on) return recorder.stop();
		try {
			const recording = await recorder.record();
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
	function draft(): Voice {
		const base = { name: name.trim(), description: description.trim(), language: language.trim(), shared, consent: consent.trim(), params: { ...params }, speed: ownSpeed ? 0 : (speed ?? 0) };
		if (editing) return create(VoiceSchema, { ...editing, ...base, model: route ?? '', transcript: transcript.trim(), instructions: style.trim(), preset: kind === 'preset' ? picked : editing.preset });
		const model = chosen?.name ?? '';
		if (kind === 'clone') return create(VoiceSchema, { ...base, kind: VoiceKind.CLONED, model, transcript: transcript.trim(), instructions: style.trim() });
		if (kind === 'design') return create(VoiceSchema, { ...base, kind: VoiceKind.DESIGNED, model, instructions: design });
		return create(VoiceSchema, { ...base, kind: VoiceKind.PRESET, model, preset: picked, instructions: style.trim() });
	}

	// Speaks the design once. Every take is another voice, and the one kept is the one heard
	async function generate() {
		taking = true;
		try {
			const res = await rpc.voices.previewVoice({ voice: draft(), text: line.trim() || firstLine });
			free(takeUrl);
			take = res.audio;
			takeUrl = urlOf(res.audio);
		} catch (err) {
			toast.error('Could not create voice', reason(err));
		} finally {
			taking = false;
		}
	}

	// Speaks the sentence in the voice as the form holds it
	async function hear() {
		trying = true;
		try {
			const res = await rpc.voices.previewVoice({ voice: draft(), sample: !editing && kind === 'clone' ? clip : undefined, text: line.trim() || firstLine });
			free(trial);
			trial = urlOf(res.audio);
		} catch (err) {
			toast.error('Could not preview voice', reason(err));
		} finally {
			trying = false;
		}
	}

	async function save() {
		saving = true;
		try {
			if (editing) await rpc.voices.updateVoice({ voice: draft() });
			else await rpc.voices.createVoice({ voice: draft(), sample: kind === 'clone' ? clip : kind === 'design' ? take : undefined, text: kind === 'design' ? line.trim() || firstLine : '' });
			toast.success(`Saved ${name.trim()}`);
			open = false;
			onsaved();
		} catch (err) {
			toast.error('The voice was not saved', reason(err));
		} finally {
			saving = false;
		}
	}

	function dropStrays() {
		params = keepSettings(params, settings);
	}
</script>

{#snippet routeField(label: string, unset: string | undefined)}
	<Select
		value={editing || kind === 'clone' ? route : chosen?.name}
		options={choices}
		{label}
		{unset}
		message={gone ? `${route} is not running. Available settings cannot be loaded.` : undefined}
		clearable={unset !== undefined}
		onchange={pick}
	/>
{/snippet}

{#snippet presetField()}
	{#if presetOptions.length}
		<Select bind:value={preset} options={presetOptions} label="Built-in voice" info="Choose a built-in model voice" search={presetOptions.length > 8} required />
	{:else}
		<Text bind:value={presetName} label="Built-in voice" info="The model does not list its voices. Enter a voice name." max={128} required />
	{/if}
{/snippet}

<Dialog bind:open title={editing ? `Edit ${editing.name}` : 'New voice'} confirm="Save" width={settings.length ? 'full' : 'wide'} busy={saving} {needs} onconfirm={save} onclose={() => recorder.cancel()}>
	{#if !editing}
		<Segmented bind:value={way} options={ways} aria="How the voice is made" />
	{/if}
	{#if modelless}
		<p class="secondary">{needs}. Start a speech model to continue.</p>
	{:else if editing}
		{#if kind === 'preset'}
			<FieldRow>
				{@render routeField('For', 'any running model that can speak it')}
				{@render presetField()}
			</FieldRow>
		{:else}
			{@render routeField('For', 'any running model that can speak it')}
		{/if}
		{#if editing.sample}
			<Textarea bind:value={transcript} label="Transcript" info="Sent with the reference clip to models that use transcripts" rows={2} maxRows={6} max={4000} />
		{/if}
		{#if kind === 'design'}
			<Textarea bind:value={style} label="Design" info="Original voice description. The saved clip is used as the reference voice, and this description accompanies each request." rows={1} maxRows={4} max={4000} />
		{/if}
	{:else if kind === 'clone'}
		<p class="secondary">Clone a voice from a recording of one speaker.</p>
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
			{#if kept > 0}<p class="secondary">{kept.toFixed(1)} seconds.</p>{/if}
			<Textarea bind:value={transcript} label="Transcript" info="Sent with the reference clip to models that use transcripts" message={unheard ? unheard : transcribes ? 'Automatically transcribed' : undefined} rows={2} maxRows={6} max={4000} />
		{/if}
		{@render routeField('For', 'any running model')}
	{:else if kind === 'design'}
		<p class="secondary">Describe a voice and generate samples. Each take varies. Save the take you want to use.</p>
		{@render routeField('Model', undefined)}
		<Textarea bind:value={words} label="Voice description" placeholder="A warm, low voice, unhurried, with a slight rasp" rows={2} maxRows={5} max={4000} />
	{:else}
		<p class="secondary">Save a built-in model voice with a custom name and settings.</p>
		<FieldRow>
			{@render routeField('Model', undefined)}
			{@render presetField()}
		</FieldRow>
	{/if}
	{#if !modelless}
		<FieldRow>
			<Text bind:value={name} label="Name" info="Name to use in the voice field of a request" max={64} required />
			{#if languages.length}
				<Select bind:value={() => language || undefined, (v) => (language = v ?? '')} options={languageOptions(languages, language)} label="Language" info="Default language when a request does not specify one" unset="Detect from text" search clearable />
			{:else}
				<Text bind:value={language} label="Language" info="Default language when a request does not specify one" unset="Detect from text" />
			{/if}
		</FieldRow>
		<Text bind:value={description} label="Description" max={1000} />
		{#if styled}
			<Textarea bind:value={style} label="Style" info="Emotion, pace and tone instructions sent with each request. Use wording supported by the model." rows={1} maxRows={4} max={4000} />
		{/if}
		{#if settings.length}
			<ParamsForm params={settings} bind:values={params} restingWord="Model default" title="Settings" />
		{/if}
		{#if strays.length}
			<Row gap={8} align="center">
				<p class="secondary">These settings are saved and sent unchanged, but {chosen?.name} does not list them: {strays.map((n) => `${n} ${params[n]}`).join(', ')}.</p>
				<NeoButton text onclick={dropStrays}>Remove</NeoButton>
			</Row>
		{/if}
		{#if !ownSpeed}
			<Slider bind:value={speed} min={0.5} max={2} step={0.05} label="Speed" resting={1} optional bounded={false} />
		{/if}
		{#if kind === 'design' && !editing}
			<Text bind:value={line} label="Sample text" info="Text used to generate the saved voice sample" max={1000} />
			<Row gap={8}>
				<NeoButton elevation={2} loading={taking} onclick={generate}>{#snippet icon()}<PlayIcon size={16} weight="fill" />{/snippet}{take ? 'Another take' : 'Generate'}</NeoButton>
				{#if take}<audio controls autoplay src={takeUrl}></audio>{/if}
			</Row>
		{:else if hearable}
			<Row gap={8} align="flex-end" wrap={false}>
				<span class="grow"><Text bind:value={line} label="Preview text" max={1000} /></span>
				<span class="trail"><NeoButton elevation={2} loading={trying} onclick={hear}>{#snippet icon()}<PlayIcon size={16} weight="fill" />{/snippet}Preview</NeoButton></span>
			</Row>
			{#if trial}<audio controls autoplay src={trial}></audio>{/if}
		{/if}
		{#if canShare || editing?.shared}
			<Switch bind:checked={shared} label="Share with every account" />
			{#if shared && kind === 'clone'}
				<Text bind:value={consent} label="Consent" info="Who agreed to their voice being copied, and how" max={1000} />
			{/if}
		{/if}
	{/if}
</Dialog>

<style>
	audio {
		width: 100%;
		height: 36px;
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
