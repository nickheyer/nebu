<script lang="ts">
	import { onMount } from 'svelte';
	import { reason, rpc } from '#lib/api/transport.js';
	import { live } from '#lib/live/events.svelte.js';
	import { DiskLimitsSchema, DownloadsSchema, VoiceDefaultsSchema } from '#lib/proto/nebu/v1/settings_pb.js';
	import { ownOptions, routeNote, transcriberOptions } from '#lib/pages/voices/voices.js';
	import type { SpeechRoute, TranscriptionRoute, Voice } from '#lib/proto/nebu/v1/voice_pb.js';
	import type { HeaderTab } from '#lib/shell/chrome.svelte.js';
	import Empty from '#lib/ui/Empty.svelte';
	import Skeleton from '#lib/ui/Skeleton.svelte';
	import Bytes from '#lib/ui/fields/Bytes.svelte';
	import FieldRow from '#lib/ui/fields/FieldRow.svelte';
	import NumberField from '#lib/ui/fields/Number.svelte';
	import SaveBar from '#lib/ui/fields/SaveBar.svelte';
	import Select from '#lib/ui/fields/Select.svelte';
	import Text from '#lib/ui/fields/Text.svelte';
	import type { Option } from '#lib/ui/fields/types.js';
	import Card from '#lib/ui/layout/Card.svelte';
	import Columns from '#lib/ui/layout/Columns.svelte';
	import PageHeader from '#lib/ui/layout/PageHeader.svelte';
	import BrandPlate from '#lib/pages/settings/BrandPlate.svelte';
	import DownloadWindows from '#lib/pages/settings/DownloadWindows.svelte';
	import { SectionDraft, SettingsForm } from '#lib/pages/settings/form.svelte.js';

	let { tabs }: { tabs: HeaderTab[] } = $props();

	const form = new SettingsForm();
	const downloads = new SectionDraft(form, DownloadsSchema, (s) => s.downloads, (s, v) => (s.downloads = v), 'Saved download settings');
	const storage = new SectionDraft(form, DiskLimitsSchema, (s) => s.storage, (s, v) => (s.storage = v), 'Saved storage settings');
	const speech = new SectionDraft(form, VoiceDefaultsSchema, (s) => s.voice, (s, v) => (s.voice = v), 'Saved speech settings');

	// What is running that speaks and transcribes, and the voices every account may speak in
	let speaking = $state<SpeechRoute[]>([]);
	let transcribing = $state<TranscriptionRoute[]>([]);
	let shared = $state<Voice[]>([]);

	onMount(async () => {
		try {
			const [routes, voices] = await Promise.all([rpc.voices.listSpeechRoutes({}), rpc.voices.listVoices({})]);
			speaking = routes.speech;
			transcribing = routes.transcribers;
			shared = voices.voices.filter((v) => v.shared);
		} catch {
			return;
		}
	});

	// The choices of a setting, the one in force kept among them when nothing running bears its name
	function among(names: Option<string>[], held: string, missing: string): Option<string>[] {
		return held && !names.some((o) => o.value === held) ? [...names, { value: held, label: held, description: missing }] : names;
	}

	const speakOptions = $derived(among(speaking.map((r) => ({ value: r.name, label: r.name, description: routeNote(r) })), speech.draft.speechModel, 'not running'));
	// Each route that transcribes, with what it does
	const hearOptions = $derived(transcriberOptions(transcribing, speech.draft.transcriptionModel));
	// The voices everyone may speak in: the shared ones, then each running model voices. A name two models share is
	// listed under the first
	const voiceOptions = $derived.by(() => {
		const options = shared.map((v): Option<string> => ({ value: v.name, label: v.name, description: v.description || (v.model ? `for ${v.model}` : ''), group: 'Shared voices' }));
		for (const r of speaking) for (const o of ownOptions(r, `${r.name}'s own`)) if (!options.some((k) => k.value === o.value)) options.push(o);
		return among(options, speech.draft.voice, 'Not shared or listed by a running model');
	});

	const levels = ['debug', 'info', 'warn', 'error'].map((l) => ({ value: l, label: l[0]!.toUpperCase() + l.slice(1) }));
	const storedLabel = $derived(form.stored?.hostLabel ?? '');
	const storedLevel = $derived(form.stored?.logLevel || form.defaults?.logLevel || '');
	let hostLabel = $state('');
	let logLevel = $state('');
	let hostSaving = $state(false);
	let hostError = $state<string | undefined>(undefined);
	const hostDirty = $derived(hostLabel.trim() !== storedLabel || logLevel !== storedLevel);

	$effect(() => {
		hostLabel = storedLabel;
		logLevel = storedLevel;
	});

	async function saveHost() {
		hostSaving = true;
		hostError = undefined;
		try {
			await form.save((s) => {
				s.hostLabel = hostLabel.trim();
				s.logLevel = logLevel;
			}, 'Saved host settings');
		} catch (err) {
			hostError = reason(err);
		} finally {
			hostSaving = false;
		}
	}

	function discardHost() {
		hostLabel = storedLabel;
		logLevel = storedLevel;
		hostError = undefined;
	}
</script>

<PageHeader {tabs} active="general" />

{#if form.error && !form.ready}
	<Card><Empty text="Settings failed to load" hint={form.error} action="Retry" onclick={() => form.load()} /></Card>
{:else if !form.ready}
	<Card><Skeleton rows={4} kind="facts" /></Card>
{:else}
	<Columns ratio="1/1">
		{#snippet left()}
			<Card title="Host">
				<FieldRow>
					<Text bind:value={hostLabel} label="Host label" info="Host name shown below the logo and in the mesh" unset={live.host?.hostname ? live.host.hostname : undefined} max={64} />
					<Select bind:value={logLevel} options={levels} label="Log level" />
				</FieldRow>
				<SaveBar dirty={hostDirty} saving={hostSaving} error={hostError} onsave={saveHost} ondiscard={discardHost} />
			</Card>
			<Card title="Speech" info="Default models and voice for speech requests, calls and voice creation">
				<FieldRow>
					<Select bind:value={() => speech.draft.speechModel || undefined, (v) => (speech.draft.speechModel = v ?? '')} options={speakOptions} label="Speech model" unset={speaking[0] ? `Automatic: ${speaking[0].name}` : 'First running speech model'} clearable />
					<Select bind:value={() => speech.draft.transcriptionModel || undefined, (v) => (speech.draft.transcriptionModel = v ?? '')} options={hearOptions} label="Transcription model" info="Used when a request does not specify a transcription model" unset={transcribing[0] ? `Automatic: ${transcribing[0].name}` : 'First running transcription or audio chat model'} clearable />
				</FieldRow>
				<Select bind:value={() => speech.draft.voice || undefined, (v) => (speech.draft.voice = v ?? '')} options={voiceOptions} label="Voice" info="Default for requests with no voice or an unknown voice, when the selected route supports it. Choose a built-in voice or one shared with all accounts." unset="Model default" search={voiceOptions.length > 8} clearable />
				<SaveBar dirty={speech.dirty} saving={speech.saving} error={speech.error} onsave={() => speech.save()} ondiscard={() => speech.discard()} />
			</Card>
			<BrandPlate />
		{/snippet}
		{#snippet right()}
			<Card title="Downloads">
				<FieldRow>
					<NumberField bind:value={downloads.draft.connections} min={1} max={64} label="Connections per file" />
					<NumberField bind:value={downloads.draft.retries} min={1} max={100} label="Attempts per chunk" />
				</FieldRow>
				<Bytes bind:value={() => Number(downloads.draft.maxBytesPerSecond), (n) => (downloads.draft.maxBytesPerSecond = BigInt(n))} label="Speed limit per second" units={['KB', 'MB', 'GB']} emptyZero unset="no limit" />
				<DownloadWindows bind:value={downloads.draft.windows} />
				<SaveBar dirty={downloads.dirty} saving={downloads.saving} error={downloads.error} onsave={() => downloads.save()} ondiscard={() => downloads.discard()} />
			</Card>
			<Card title="Storage">
				<FieldRow wide>
					<Bytes bind:value={() => Number(storage.draft.maxBytes), (n) => (storage.draft.maxBytes = BigInt(n))} label="Store limit" info="Remove unused models first when storage exceeds this limit" emptyZero unset="no limit" />
					<Bytes bind:value={() => Number(storage.draft.minFreeBytes), (n) => (storage.draft.minFreeBytes = BigInt(n))} label="Keep free" info="Minimum disk space to keep free during downloads" emptyZero unset="nothing" />
				</FieldRow>
				<SaveBar dirty={storage.dirty} saving={storage.saving} error={storage.error} onsave={() => storage.save()} ondiscard={() => storage.discard()} />
			</Card>
		{/snippet}
	</Columns>
{/if}
