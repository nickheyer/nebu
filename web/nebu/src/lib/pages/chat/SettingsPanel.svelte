<script lang="ts">
	import { create } from '@bufbuild/protobuf';
	import { untrack } from 'svelte';
	import type { ModelEntry } from '#lib/api/gateway.js';
	import { num, shortId } from '#lib/format.js';
	import { live } from '#lib/live/events.svelte.js';
	import { NeoButton } from '#lib/neo/buttons/index.js';
	import { NeoTextarea } from '#lib/neo/inputs/index.js';
	import { serializeChatSettings, type Mode } from '#lib/pages/chat/chat.svelte.js';
	import { browserVoice, voice } from '#lib/pages/chat/voice.svelte.js';
	import { routeNote, transcriberOptions, unsetVoice, voiceOptions as routeVoices } from '#lib/pages/voices/voices.js';
	import { ChatImageSettingsSchema, ChatVideoSettingsSchema, type ChatSettings } from '#lib/proto/nebu/v1/chat_pb.js';
	import { ToolServerState, type ToolServerStatus } from '#lib/proto/nebu/v1/tools_pb.js';
	import Collapse from '#lib/ui/Collapse.svelte';
	import Checklist from '#lib/ui/fields/Checklist.svelte';
	import Chips from '#lib/ui/fields/Chips.svelte';
	import FieldLabel from '#lib/ui/fields/FieldLabel.svelte';
	import FormSection from '#lib/ui/fields/FormSection.svelte';
	import NumberField from '#lib/ui/fields/Number.svelte';
	import Select from '#lib/ui/fields/Select.svelte';
	import Slider from '#lib/ui/fields/Slider.svelte';
	import Switch from '#lib/ui/fields/Switch.svelte';
	import Text from '#lib/ui/fields/Text.svelte';
	import { fieldTip } from '#lib/ui/fields/tip.js';
	import { fieldId, type Option } from '#lib/ui/fields/types.js';

	// The request settings of one conversation: top identity controls (system prompt or media parameters) always visible,
	// with collapsible sampling, tools, voice, and conversation/request areas beneath crisp dividers.
	let {
		settings = $bindable(),
		mode,
		defaults,
		servers,
		contextLength,
		userFallback,
		assistantFallback,
		readsAudio = false,
		ghost = false,
		onchange
	}: {
		settings: ChatSettings;
		mode: Mode;
		defaults: ModelEntry['defaults'];
		servers: ToolServerStatus[];
		contextLength: number;
		userFallback: string;
		assistantFallback: string;
		readsAudio?: boolean;
		ghost?: boolean;
		onchange?: () => void;
	} = $props();

	const promptId = fieldId();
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

	// Notifies the parent only when the person edits a conversation setting (not on initial mount / conversation load)
	let lastSnapshot = JSON.stringify(serializeChatSettings(untrack(() => settings)));
	$effect(() => {
		const next = JSON.stringify(serializeChatSettings(settings));
		if (next === lastSnapshot) return;
		lastSnapshot = next;
		onchange?.();
	});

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

	const maxTokensValue = $derived(read('maxTokens'));
	const maxTokensWarning = $derived(
		contextLength > 0 && maxTokensValue !== undefined && maxTokensValue > contextLength
			? `Exceeds model context length (${num(contextLength)} tokens).`
			: undefined
	);

	// Count of overridden sampling parameters for the collapsed Sampling status badge
	const samplingCount = $derived(
		[
			settings.temperature !== '',
			settings.topP !== '',
			settings.topK !== '',
			settings.seed !== '',
			settings.maxTokens !== '',
			settings.stop.trim() !== ''
		].filter(Boolean).length
	);
	const samplingNote = $derived(samplingCount ? `${samplingCount} set` : undefined);

	// Every tool server on offer, one the conversation names and nobody runs kept so it can be unchecked
	const serverOptions = $derived.by((): Option<string>[] => {
		const options = servers.map((s): Option<string> => {
			const value = s.ref || s.server?.name || '';
			const node = s.nodeId ? live.nodes.get(s.nodeId)?.name || shortId(s.nodeId) : undefined;
			const failed = s.state === ToolServerState.FAILED;
			const retrying = s.state === ToolServerState.CONNECTING && !!s.error;
			const desc = [node, retrying ? 'retrying' : undefined].filter(Boolean).join(' · ') || undefined;
			return { value, label: s.server?.name || value, description: desc, disabled: failed && !settings.toolServers.includes(value), tip: s.error || undefined };
		});
		for (const ref of settings.toolServers) if (!options.some((o) => o.value === ref)) options.push({ value: ref, label: ref, description: 'missing' });
		return options;
	});
	const toolsNote = $derived(settings.toolServers.length ? `${settings.toolServers.length} enabled` : undefined);

	// What reads aloud: each ready speech route with its runtime, any stopped pinned pick, and browser voices
	const sourceOptions = $derived.by((): Option<string>[] => {
		const options = voice.speech.map((r): Option<string> => ({ value: r.name, label: r.name, description: routeNote(r) }));
		if (voice.sourceStopped) options.push({ value: voice.source, label: voice.source, description: 'not running' });
		options.push({ value: browserVoice, label: 'Browser voice', description: 'Read aloud only — live calls use a server speech model' });
		return options;
	});

	const speechDefault = $derived(voice.speechDefault);
	const usingBrowser = $derived(voice.source === browserVoice || (!voice.source && !speechDefault));
	const voiceOptions = $derived(voice.voices.map((v): Option<string> => ({ value: v.voiceURI, label: v.name, description: v.lang })));
	const keptOptions = $derived(routeVoices(voice.route, voice.kept, voice.voice));
	const listenOptions = $derived(transcriberOptions(voice.transcribers, voice.listen));
	const listenDefault = $derived(voice.listenDefault);
	const showVoiceArea = $derived(!media || listenOptions.length > 0);

	const voiceNote = $derived.by(() => {
		if (media) return voice.effectiveListen || undefined;
		if (voice.auto) return 'Auto-read';
		if (voice.source === browserVoice) return 'Browser voice';
		if (voice.sourceStopped) return `${voice.source} (not running)`;
		if (voice.effectiveSpeech) return voice.effectiveSpeech;
		return voice.can ? 'Browser voice' : 'Off';
	});

	const requestNote = $derived.by(() => {
		const parts: string[] = [];
		if (settings.dialect && settings.dialect !== 'openai') {
			parts.push(apis.find((a) => a.value === settings.dialect)?.label ?? settings.dialect);
		}
		if (!settings.stream) parts.push('no stream');
		return parts.length ? parts.join(' · ') : undefined;
	});

	const conversationNote = $derived.by(() => {
		const parts: string[] = [];
		if (settings.userName.trim() || settings.assistantName.trim()) parts.push('custom');
		if (!media && requestNote) parts.push(requestNote);
		return parts.length ? parts.join(' · ') : undefined;
	});
</script>

{#snippet clearPrompt()}
	<NeoButton text class="clear-btn" onclick={() => (settings.system = '')}>Clear</NeoButton>
{/snippet}

<div class="chat-settings">
	<div class="identity">
		{#if mode === 'image'}
			<div class="pair">
				<NumberField bind:value={() => image('width'), (n) => setImage('width', n)} min={0} step={16} unit="px" label="Width" info={fieldTip('width', 'Output image width in pixels')} fallback={defaults?.images?.width} emptyZero plain />
				<NumberField bind:value={() => image('height'), (n) => setImage('height', n)} min={0} step={16} unit="px" label="Height" info={fieldTip('height', 'Output image height in pixels')} fallback={defaults?.images?.height} emptyZero plain />
			</div>
			<div class="pair">
				<NumberField bind:value={() => image('steps'), (n) => setImage('steps', n)} min={0} label="Steps" info={fieldTip('steps', 'Diffusion sampling steps per image')} fallback={defaults?.images?.steps} emptyZero plain />
				<NumberField bind:value={() => image('count'), (n) => setImage('count', n)} min={0} label="Images" info={fieldTip('n', 'Number of images generated per message')} fallback={defaults?.images?.n} emptyZero plain />
			</div>
			<p class="caption secondary">Leave empty to use model defaults.</p>
		{:else if mode === 'video'}
			<div class="pair">
				<NumberField bind:value={() => video('width'), (n) => setVideo('width', n)} min={0} step={16} unit="px" label="Width" info={fieldTip('width', 'Output video width in pixels')} fallback={defaults?.videos?.width} emptyZero plain />
				<NumberField bind:value={() => video('height'), (n) => setVideo('height', n)} min={0} step={16} unit="px" label="Height" info={fieldTip('height', 'Output video height in pixels')} fallback={defaults?.videos?.height} emptyZero plain />
			</div>
			<div class="pair">
				<NumberField bind:value={() => video('seconds'), (n) => setVideo('seconds', n)} min={0} unit="s" label="Length" info={fieldTip('seconds', 'Target video duration in seconds')} fallback={lengthDefault} emptyZero plain fraction />
				<NumberField bind:value={() => video('fps'), (n) => setVideo('fps', n)} min={0} unit="fps" label="Frame rate" info={fieldTip('fps', 'Output video frames per second')} fallback={defaults?.videos?.fps} emptyZero plain />
			</div>
			<NumberField bind:value={() => video('steps'), (n) => setVideo('steps', n)} min={0} label="Steps" info={fieldTip('steps', 'Diffusion sampling steps')} fallback={defaults?.videos?.steps} emptyZero plain />
			<p class="caption secondary">Leave empty to use model defaults.</p>
		{:else}
			<div class="prompt-field">
				<FieldLabel label="System prompt" info={fieldTip('system', 'Sent before the first message of every request')} forId={promptId} end={settings.system ? clearPrompt : undefined} />
				<NeoTextarea
					id={promptId}
					bind:value={settings.system}
					placeholder="Optional instructions for the model"
					rows={3}
					elevation={-1}
					placement="inside"
					floating={false}
					width="100%"
					resize="none"
					autoResize={{ min: 3, max: 8 }}
					aria-label="System prompt"
				/>
			</div>
		{/if}
	</div>

	<div class="areas">
		{#if !media}
			<Collapse label="Sampling" info="Leave empty to use server defaults." note={samplingNote} heading indent={false}>
				<div class="area-body">
					<FormSection>
						<Slider
							inline
							bind:value={() => read('temperature'), (n) => write('temperature', n)}
							min={0}
							max={2}
							step={0.05}
							label="Temperature"
							info={fieldTip('temperature', 'Sampling randomness; higher values produce more varied output')}
							resting="Server default"
							optional
							bounded={false}
						/>
						<Slider
							inline
							bind:value={() => read('topP'), (n) => write('topP', n)}
							min={0}
							max={1}
							step={0.01}
							label="Top p"
							info={fieldTip('top_p', 'Nucleus sampling cumulative probability cutoff')}
							resting="Server default"
							optional
						/>
						<div class="pair">
							<NumberField
								bind:value={() => read('topK'), (n) => write('topK', n)}
								min={0}
								label="Top k"
								info={fieldTip('top_k', 'Restrict sampling to the top k most likely tokens')}
								unset="Server default"
								optional
								plain
							/>
							<NumberField
								bind:value={() => read('seed'), (n) => write('seed', n)}
								min={0}
								label="Seed"
								info={fieldTip('seed', settings.dialect === 'anthropic' ? 'Deterministic sampling seed (ignored by Anthropic API)' : 'Deterministic sampling seed for reproducible outputs')}
								unset="Random"
								optional
								plain
							/>
						</div>
						<NumberField
							bind:value={() => read('maxTokens'), (n) => write('maxTokens', n)}
							min={1}
							unit="tokens"
							label="Max response tokens"
							info={fieldTip('max_tokens', 'Maximum number of tokens generated per response')}
							unset="Server default"
							optional
							plain
						/>
						{#if maxTokensWarning}
							<p class="warning-text">{maxTokensWarning}</p>
						{/if}
						<Chips
							bind:value={() => (settings.stop ? settings.stop.split('\n').filter(Boolean) : []), (v) => (settings.stop = v.join('\n'))}
							label="Stop sequences"
							info={fieldTip('stop', 'Stop generating when the model produces any of these sequences')}
						/>
					</FormSection>
				</div>
			</Collapse>
		{/if}

		{#if !media && serverOptions.length}
			<Collapse label="Tools" note={toolsNote} heading indent={false}>
				<div class="area-body">
					<FormSection>
						<Checklist bind:value={settings.toolServers} options={serverOptions} />
						{#if settings.toolServers.length}
							<Switch bind:checked={settings.approveTools} label="Ask before running a tool" info={fieldTip('approve_tools', 'Wait for approval in chat before running each tool call')} />
							<Switch bind:checked={settings.mutatingTools} label="Let tools make changes" info={fieldTip('mutating_tools', 'Allow write or mutating tools to execute')} />
						{/if}
					</FormSection>
				</div>
			</Collapse>
		{/if}

		{#if showVoiceArea}
			<Collapse label="Voice" note={voiceNote} heading indent={false}>
				<div class="area-body">
					<p class="caption secondary">
						{ghost ? 'Session only (not cached in ghost mode).' : 'Applies across conversations in this browser.'}
					</p>
					{#if !media}
						<FormSection title="Speaking" info="Read aloud and live voice calls.">
							<Select
								bind:value={() => voice.source || undefined, (v) => (voice.source = v ?? '')}
								options={sourceOptions}
								label="Speech model"
								info={fieldTip('speech_model', 'Speech model for read aloud and live calls; clear to follow server default')}
								unset={speechDefault ? `${speechDefault} (server default)` : 'Browser voice'}
								clearable
							/>
							{#if voice.sourceStopped}
								<p class="warning-text">
									{voice.source} is not running — using {voice.effectiveSpeech || 'Browser voice'} until started or cleared.
								</p>
							{/if}
							{#if usingBrowser}
								<Select
									bind:value={() => voice.browser || undefined, (v) => (voice.browser = v ?? '')}
									options={voiceOptions}
									label="Voice"
									unset="Device default"
									message={voiceOptions.length ? undefined : 'No browser voices available'}
									search={voiceOptions.length > 8}
									clearable
								/>
							{:else if voice.route}
								<Select
									bind:value={() => voice.voice || undefined, (v) => (voice.voice = v ?? '')}
									options={keptOptions}
									label="Voice"
									unset={unsetVoice(voice.route)}
									message={keptOptions.length ? undefined : `${voice.route.name} has no built-in or saved voices`}
									search={keptOptions.length > 8}
									clearable
								/>
								<div class="link-row caption">
									<NeoButton text href="/voices">Manage voices</NeoButton>
								</div>
							{/if}
							<Switch bind:checked={voice.auto} label="Read answers aloud" info="Automatically speak each assistant response as it is written" />
							<Slider
								inline
								bind:value={() => Math.round(voice.volume * 100), (n) => (voice.volume = (n ?? 100) / 100)}
								min={0}
								max={100}
								step={5}
								unit="%"
								label="Volume"
								info="Playback volume for read aloud, calls, and voice previews"
							/>
						</FormSection>
					{/if}
					<FormSection title="Listening" info="Microphone dictation and live call transcription.">
						{#if listenOptions.length}
							<Select
								bind:value={() => voice.listen || undefined, (v) => (voice.listen = v ?? '')}
								options={listenOptions}
								label="Transcription model"
								info={fieldTip('transcription_model', 'Used for microphone dictation and live call transcription')}
								unset={listenDefault ? `${listenDefault} (server default)` : undefined}
								search={listenOptions.length > 8}
								clearable
							/>
							{#if voice.listenStopped}
								<p class="warning-text">
									{voice.listen} is not running{voice.effectiveListen ? ` — using ${voice.effectiveListen} instead.` : '.'}
								</p>
							{/if}
						{:else}
							<p class="caption secondary">No transcription or audio model running.</p>
						{/if}
						{#if !media && readsAudio}
							<p class="caption secondary">This model natively reads audio — the microphone records an audio attachment sent directly to the model instead of transcribing to text.</p>
						{/if}
					</FormSection>
				</div>
			</Collapse>
		{/if}

		<Collapse label={media ? 'Names' : 'Names & Request'} note={conversationNote} heading indent={false}>
			<div class="area-body">
				<FormSection title="Display names" info="Shown over messages in this conversation. Not sent to the model.">
					<div class="pair">
						<Text bind:value={settings.userName} label="Yours" max={32} unset={userFallback} />
						<Text bind:value={settings.assistantName} label="The model's" max={32} unset={assistantFallback} />
					</div>
				</FormSection>
				{#if !media}
					<div class="request-opts">
						<Collapse label="Request options" note={requestNote} quiet indent={false}>
							<div class="request-fields">
								<Select bind:value={settings.dialect} options={apis} label="API" info={fieldTip('dialect', 'Wire format for chat requests; audio messages automatically use OpenAI')} />
								<Switch bind:checked={settings.stream} label="Stream responses" info={fieldTip('stream', 'Stream answer tokens incrementally as the model writes them')} />
							</div>
						</Collapse>
					</div>
				{/if}
			</div>
		</Collapse>
	</div>
</div>

<style>
	.chat-settings {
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
	.prompt-field {
		display: flex;
		flex-direction: column;
		gap: 4px;
		min-width: 0;
	}
	.prompt-field :global(.neo-textarea-group) {
		min-width: 0;
		margin: 0;
	}
	.prompt-field :global(.clear-btn) {
		--neo-btn-padding: 0 6px;
		--neo-btn-margin: 0;
		min-height: 22px;
		font-size: var(--nebu-text-caption);
	}
	/* Compact 2-column grid for the 308px sidebar where FieldRow would always stack */
	.pair {
		display: grid;
		grid-template-columns: minmax(0, 1fr) minmax(0, 1fr);
		gap: var(--nebu-space-3);
		align-items: start;
		min-width: 0;
	}
	/* Top-level collapsible areas sit under crisp horizontal rules with zero outer gap */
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
	.caption {
		margin: 0;
		font-size: var(--nebu-text-caption);
		line-height: 1.4;
	}
	.warning-text {
		margin: 0;
		font-size: var(--nebu-text-caption);
		line-height: 1.4;
		color: var(--neo-color-warning);
	}
	.link-row {
		display: flex;
		justify-content: flex-end;
		margin-top: calc(-1 * var(--nebu-space-2));
	}
	.request-opts {
		padding-top: var(--nebu-space-3);
		border-top: 1px solid var(--nebu-border);
	}
	.request-fields {
		display: flex;
		flex-direction: column;
		gap: var(--nebu-space-3);
		padding-top: var(--nebu-space-2);
		min-width: 0;
	}
	.request-fields > :global(* + *) {
		padding-top: var(--nebu-space-3);
		border-top: 1px solid color-mix(in srgb, var(--nebu-border) 42%, transparent);
	}
</style>
