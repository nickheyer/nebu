<script lang="ts">
	import { create } from '@bufbuild/protobuf';
	import type { ModelEntry } from '#lib/api/gateway.js';
	import { shortId } from '#lib/format.js';
	import { live } from '#lib/live/events.svelte.js';
	import { NeoButton } from '#lib/neo/buttons/index.js';
	import type { Mode } from '#lib/pages/chat/chat.svelte.js';
	import { browserVoice, defaultVoice, voice } from '#lib/pages/chat/voice.svelte.js';
	import { ChatImageSettingsSchema, ChatVideoSettingsSchema, type ChatSettings } from '#lib/proto/nebu/v1/chat_pb.js';
	import { ToolServerState, type ToolServerStatus } from '#lib/proto/nebu/v1/tools_pb.js';
	import Checklist from '#lib/ui/fields/Checklist.svelte';
	import Chips from '#lib/ui/fields/Chips.svelte';
	import FieldRow from '#lib/ui/fields/FieldRow.svelte';
	import FormSection from '#lib/ui/fields/FormSection.svelte';
	import NumberField from '#lib/ui/fields/Number.svelte';
	import Select from '#lib/ui/fields/Select.svelte';
	import Slider from '#lib/ui/fields/Slider.svelte';
	import Switch from '#lib/ui/fields/Switch.svelte';
	import Text from '#lib/ui/fields/Text.svelte';
	import Textarea from '#lib/ui/fields/Textarea.svelte';
	import type { Option } from '#lib/ui/fields/types.js';

	// The request settings of one conversation, the ones the chosen model takes: what an image or a video is to be for a
	// model that makes one, the prompt, sampling, tools and voice for any other. A field left empty is not sent
	let {
		settings = $bindable(),
		mode,
		defaults,
		servers,
		contextLength,
		userFallback,
		assistantFallback
	}: { settings: ChatSettings; mode: Mode; defaults: ModelEntry['defaults']; servers: ToolServerStatus[]; contextLength: number; userFallback: string; assistantFallback: string } = $props();

	// A model that makes images or videos takes what one is to be, and none of what a model that writes is sent
	const media = $derived(mode === 'image' || mode === 'video');

	type NumKey = 'temperature' | 'topP' | 'topK' | 'maxTokens' | 'seed';
	type ImageKey = 'width' | 'height' | 'steps' | 'count';
	type VideoKey = 'width' | 'height' | 'steps' | 'seconds' | 'fps';

	const apis = [
		{ value: 'openai', label: 'OpenAI' },
		{ value: 'anthropic', label: 'Anthropic' },
		{ value: 'ollama', label: 'Ollama' }
	];

	function read(key: NumKey): number | undefined {
		const v = settings[key] === '' ? NaN : globalThis.Number(settings[key]);
		return globalThis.Number.isNaN(v) ? undefined : v;
	}

	function write(key: NumKey, n: number | undefined) {
		settings[key] = n === undefined ? '' : String(n);
	}

	// One setting of the images asked for, zero while it is left to the model
	function image(key: ImageKey): number {
		return settings.image?.[key] ?? 0;
	}

	function setImage(key: ImageKey, n: number | undefined) {
		if (!settings.image) settings.image = create(ChatImageSettingsSchema);
		settings.image[key] = n ?? 0;
	}

	// One setting of the videos asked for, zero while it is left to the model
	function video(key: VideoKey): number {
		return settings.video?.[key] ?? 0;
	}

	function setVideo(key: VideoKey, n: number | undefined) {
		if (!settings.video) settings.video = create(ChatVideoSettingsSchema);
		settings.video[key] = n ?? 0;
	}

	// How long a video comes out when no length is asked for: the model's own count of frames, played at the frame rate
	// asked for or else at its own
	const lengthDefault = $derived.by(() => {
		const own = defaults?.videos;
		const rate = video('fps') || own?.fps;
		return own?.frames && rate ? Math.round((own.frames / rate) * 100) / 100 : own?.seconds;
	});

	// Every tool server on offer, one the conversation names and nobody runs kept so it can be unchecked
	const serverOptions = $derived.by((): Option<string>[] => {
		const options = servers.map((s): Option<string> => {
			const value = s.ref || s.server?.name || '';
			const node = s.nodeId ? live.nodes.get(s.nodeId)?.name || shortId(s.nodeId) : undefined;
			const failed = s.state === ToolServerState.FAILED;
			return { value, label: s.server?.name || value, description: node, disabled: failed && !settings.toolServers.includes(value), tip: failed ? s.error : undefined };
		});
		for (const ref of settings.toolServers) if (!options.some((o) => o.value === ref)) options.push({ value: ref, label: ref, description: 'missing' });
		return options;
	});

	const sourceOptions = $derived.by((): Option<string>[] => {
		const routes = voice.routes ?? [];
		const options = routes.map((r): Option<string> => ({ value: r, label: r, description: voice.speech.find((s) => s.name === r)?.family?.name || 'Speech route' }));
		if (voice.source && voice.source !== browserVoice && !routes.includes(voice.source)) options.push({ value: voice.source, label: voice.source, description: 'not running' });
		options.push({ value: browserVoice, label: 'Browser voice', description: "This device's own voices" });
		return options;
	});

	const voiceOptions = $derived(voice.voices.map((v): Option<string> => ({ value: v.voiceURI, label: v.name, description: v.lang })));

	// The voices the chosen route can speak in: the ones kept for it or for any route, then the model's own
	const keptOptions = $derived.by((): Option<string>[] => {
		const route = voice.route;
		const options = voice.kept
			.filter((v) => !v.model || v.model === voice.chosen)
			.map((v): Option<string> => ({ value: v.name, label: v.name, description: v.error || v.description || (v.mine ? '' : 'shared with you'), disabled: !!v.error, group: 'Voices' }));
		for (const name of route?.presets ?? []) if (!options.some((o) => o.value === name)) options.push({ value: name, label: name, group: `${route?.family?.name || voice.chosen}'s own` });
		if (voice.voice && !options.some((o) => o.value === voice.voice)) options.push({ value: voice.voice, label: voice.voice, description: `not a voice ${voice.chosen} speaks in`, disabled: true });
		return options;
	});

	const unsetVoice = $derived(voice.defaults.voice ? `the default voice, ${voice.defaults.voice}` : "the model's own, kept the same for you");
	const listenOptions = $derived(voice.transcription.map((r): Option<string> => ({ value: r, label: r })));
</script>

<div class="sections">
	{#if mode === 'image'}
		<FormSection title="Image" info="A setting left empty is not sent, and the model makes the image at its default">
			<FieldRow>
				<NumberField bind:value={() => image('width'), (n) => setImage('width', n)} min={0} step={16} unit="px" label="Width" fallback={defaults?.images?.width} emptyZero plain />
				<NumberField bind:value={() => image('height'), (n) => setImage('height', n)} min={0} step={16} unit="px" label="Height" fallback={defaults?.images?.height} emptyZero plain />
			</FieldRow>
			<FieldRow>
				<NumberField bind:value={() => image('steps'), (n) => setImage('steps', n)} min={0} label="Steps" fallback={defaults?.images?.steps} emptyZero plain />
				<NumberField bind:value={() => image('count'), (n) => setImage('count', n)} min={0} label="Images" info="Made for each message" fallback={defaults?.images?.n} emptyZero plain />
			</FieldRow>
		</FormSection>
	{:else if mode === 'video'}
		<FormSection title="Video" info="A setting left empty is not sent, and the model makes the video at its default">
			<FieldRow>
				<NumberField bind:value={() => video('width'), (n) => setVideo('width', n)} min={0} step={16} unit="px" label="Width" fallback={defaults?.videos?.width} emptyZero plain />
				<NumberField bind:value={() => video('height'), (n) => setVideo('height', n)} min={0} step={16} unit="px" label="Height" fallback={defaults?.videos?.height} emptyZero plain />
			</FieldRow>
			<FieldRow>
				<NumberField bind:value={() => video('seconds'), (n) => setVideo('seconds', n)} min={0} unit="s" label="Length" fallback={lengthDefault} emptyZero plain fraction />
				<NumberField bind:value={() => video('fps'), (n) => setVideo('fps', n)} min={0} unit="fps" label="Frame rate" fallback={defaults?.videos?.fps} emptyZero plain />
			</FieldRow>
			<NumberField bind:value={() => video('steps'), (n) => setVideo('steps', n)} min={0} label="Steps" fallback={defaults?.videos?.steps} emptyZero plain />
		</FormSection>
	{:else}
		<FormSection title="Prompt">
			<Textarea bind:value={settings.system} label="System prompt" info="Sent before the first message of every request" rows={3} maxRows={12} />
		</FormSection>
	{/if}
	<FormSection title="Names" info="The names over the messages of this conversation, which the model never sees">
		<FieldRow>
			<Text bind:value={settings.userName} label="Yours" max={32} unset={userFallback} />
			<Text bind:value={settings.assistantName} label="The model's" max={32} unset={assistantFallback} />
		</FieldRow>
	</FormSection>
	{#if !media}
		<FormSection title="Sampling" info="A setting left empty is not sent, and the server answers with its own">
			<Slider bind:value={() => read('temperature'), (n) => write('temperature', n)} min={0} max={2} step={0.05} label="Temperature" resting="the server's" optional bounded={false} />
			<Slider bind:value={() => read('topP'), (n) => write('topP', n)} min={0} max={1} step={0.01} label="Top p" resting="the server's" optional />
			<FieldRow>
				<NumberField bind:value={() => read('topK'), (n) => write('topK', n)} min={0} label="Top k" unset="the server's" optional plain />
				<NumberField bind:value={() => read('seed'), (n) => write('seed', n)} min={0} label="Seed" unset="a new one each time" optional plain />
			</FieldRow>
			<NumberField bind:value={() => read('maxTokens'), (n) => write('maxTokens', n)} min={1} max={contextLength || undefined} unit="tokens" label="Longest answer" unset="the server's" optional plain />
			<Chips bind:value={() => (settings.stop ? settings.stop.split('\n').filter(Boolean) : []), (v) => (settings.stop = v.join('\n'))} label="Stop sequences" info="Text that ends an answer as soon as the model writes it" />
		</FormSection>
		{#if serverOptions.length}
			<FormSection title="Tools">
				<Checklist bind:value={settings.toolServers} options={serverOptions} />
				{#if settings.toolServers.length}
					<Switch bind:checked={settings.approveTools} label="Ask before running a tool" />
					<Switch bind:checked={settings.mutatingTools} label="Let tools make changes" />
				{/if}
			</FormSection>
		{/if}
		<FormSection title="Voice" info="How answers are read aloud, kept by this browser for every conversation">
			<Select value={voice.chosen} options={sourceOptions} label="Reads aloud with" onchange={(v) => v && (voice.source = v)} />
			{#if voice.chosen === browserVoice}
				<Select bind:value={() => voice.browser || undefined, (v) => (voice.browser = v ?? '')} options={voiceOptions} label="Voice" unset="the device's default" message={voiceOptions.length ? undefined : 'This browser lists no voices'} search clearable />
			{:else if voice.named}
				<Text bind:value={voice.voice} label="Voice" info="The voice the speech route speaks in, by the name its provider gives it" unset={defaultVoice} max={64} />
			{:else}
				<Select bind:value={() => voice.voice || undefined, (v) => (voice.voice = v ?? '')} options={keptOptions} label="Voice" unset={unsetVoice} search={keptOptions.length > 8} clearable />
				<span class="more"><NeoButton text href="/voices">Make or change voices</NeoButton></span>
			{/if}
			<Slider bind:value={() => Math.round(voice.volume * 100), (n) => (voice.volume = (n ?? 100) / 100)} min={0} max={100} step={5} unit="%" label="Volume" info="How loud answers read aloud, calls and voices being heard are played, on top of the device's own volume" />
			<Switch bind:checked={voice.auto} label="Read each answer aloud as it is written" />
			{#if listenOptions.length > 1}
				<Select bind:value={() => voice.listen || undefined, (v) => (voice.listen = v ?? '')} options={listenOptions} label="Hears a call with" info="The route that writes out what you say when you talk with the model" unset={`the default, ${voice.defaults.transcription || listenOptions[0]?.value}`} clearable />
			{/if}
		</FormSection>
		<FormSection title="Request">
			<Select bind:value={settings.dialect} options={apis} label="API" info="The wire format the request is sent in. A conversation carrying audio goes over OpenAI, the only one of the three that carries it" />
			<Switch bind:checked={settings.stream} label="Stream the answer as it is written" />
		</FormSection>
	{/if}
</div>

<style>
	.sections {
		display: flex;
		flex-direction: column;
		gap: var(--nebu-space-5);
		min-width: 0;
	}
	.more {
		display: flex;
		justify-content: flex-end;
		margin-top: calc(-1 * var(--nebu-space-2));
	}
</style>
