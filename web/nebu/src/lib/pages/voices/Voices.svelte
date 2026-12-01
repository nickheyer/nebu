<script lang="ts">
	import { create } from '@bufbuild/protobuf';
	import { onMount } from 'svelte';
	import { NeoButton } from '#lib/neo/buttons/index.js';
	import { ListQuery } from '#lib/api/list.svelte.js';
	import { reason, rpc } from '#lib/api/transport.js';
	import { session as account } from '#lib/auth/session.svelte.js';
	import { enumLabel } from '#lib/format.js';
	import { live } from '#lib/live/events.svelte.js';
	import { volume } from '#lib/audio/pcm.js';
	import { clock } from '#lib/pages/chat/voice.svelte.js';
	import VoiceEditor from '#lib/pages/voices/VoiceEditor.svelte';
	import { EventKind } from '#lib/proto/nebu/v1/event_pb.js';
	import { VoiceKind, VoiceKindSchema, VoiceSchema, type SpeechRoute, type Voice } from '#lib/proto/nebu/v1/voice_pb.js';
	import { toast } from '#lib/shell/notify.svelte.js';
	import Dialog from '#lib/ui/Dialog.svelte';
	import Empty from '#lib/ui/Empty.svelte';
	import List from '#lib/ui/List.svelte';
	import ListRow from '#lib/ui/ListRow.svelte';
	import RowAction from '#lib/ui/RowAction.svelte';
	import SearchBox from '#lib/ui/SearchBox.svelte';
	import Skeleton from '#lib/ui/Skeleton.svelte';
	import FieldRow from '#lib/ui/fields/FieldRow.svelte';
	import Slider from '#lib/ui/fields/Slider.svelte';
	import Switch from '#lib/ui/fields/Switch.svelte';
	import Text from '#lib/ui/fields/Text.svelte';
	import Textarea from '#lib/ui/fields/Textarea.svelte';
	import Card from '#lib/ui/layout/Card.svelte';
	import PageHeader from '#lib/ui/layout/PageHeader.svelte';
	import PlusIcon from 'phosphor-svelte/lib/PlusIcon';
	import UserSoundIcon from 'phosphor-svelte/lib/UserSoundIcon';

	// What a voice says when it is played from the list
	const line = 'Hello. This is how I sound when I read to you.';

	let query = $state('');
	const list = new ListQuery<Voice, { query: string }>(async (p, _cursor, _limit, signal) => {
		const res = await rpc.voices.listVoices({ query: p.query }, { signal });
		return { items: res.voices, next: '' };
	}, []);

	$effect(() => {
		void list.load({ query });
	});

	let routes = $state<SpeechRoute[]>([]);
	let transcribes = $state(false);
	let routesLoaded = $state(false);

	async function loadRoutes() {
		try {
			const res = await rpc.voices.listSpeechRoutes({});
			routes = res.speech;
			transcribes = res.transcription.length > 0;
		} catch (err) {
			toast.error('Speech routes failed to list', reason(err));
		} finally {
			routesLoaded = true;
		}
	}

	let player: HTMLAudioElement | undefined;
	let playing = $state('');
	let fetching = $state('');

	function quiet() {
		player?.pause();
		if (player) URL.revokeObjectURL(player.src);
		player = undefined;
		playing = '';
	}

	function sound(id: string, wav: Uint8Array) {
		quiet();
		player = new Audio(URL.createObjectURL(new Blob([new Uint8Array(wav)], { type: 'audio/wav' })));
		player.volume = volume();
		player.onended = quiet;
		playing = id;
		void player.play();
	}

	// Speaks a sentence in the voice, which is how it will sound in an answer
	async function play(v: Voice) {
		if (playing === v.id) return quiet();
		fetching = v.id;
		try {
			const res = await rpc.voices.previewVoice({ voice: create(VoiceSchema, { id: v.id }), text: line });
			sound(v.id, res.audio);
		} catch (err) {
			toast.error(`${v.name} could not be heard`, reason(err));
		} finally {
			fetching = '';
		}
	}

	// Plays the recording the voice speaks from
	async function playClip(v: Voice) {
		try {
			const res = await rpc.voices.getVoiceSample({ id: v.id });
			sound(v.id, res.data);
		} catch (err) {
			toast.error(`The clip of ${v.name} failed to load`, reason(err));
		}
	}

	onMount(() => {
		void loadRoutes();
		let timer: ReturnType<typeof setTimeout> | undefined;
		const stop = live.on(EventKind.ROUTE, () => {
			clearTimeout(timer);
			timer = setTimeout(() => void loadRoutes(), 300);
		});
		return () => {
			clearTimeout(timer);
			stop();
			quiet();
		};
	});

	let making = $state(false);

	let editing = $state<Voice>();
	let editOpen = $state(false);
	let saving = $state(false);
	let draft = $state({ name: '', description: '', language: '', transcript: '', instructions: '', speed: undefined as number | undefined, shared: false, consent: '' });

	function edit(v: Voice) {
		editing = v;
		draft = { name: v.name, description: v.description, language: v.language, transcript: v.transcript, instructions: v.instructions, speed: v.speed || undefined, shared: v.shared, consent: v.consent };
		editOpen = true;
	}

	async function save() {
		const v = editing;
		if (!v) return;
		saving = true;
		try {
			await rpc.voices.updateVoice({ voice: create(VoiceSchema, { ...v, name: draft.name.trim(), description: draft.description.trim(), language: draft.language.trim(), transcript: draft.transcript.trim(), instructions: draft.instructions.trim(), speed: draft.speed ?? 0, shared: draft.shared, consent: draft.consent.trim() }) });
			toast.success(`Saved ${draft.name.trim()}`);
			editOpen = false;
			list.refresh();
		} catch (err) {
			toast.error('Save failed', reason(err));
		} finally {
			saving = false;
		}
	}

	async function remove(v: Voice) {
		try {
			await rpc.voices.deleteVoice({ id: v.id });
			toast.success(`Deleted ${v.name}`);
			list.refresh();
		} catch (err) {
			toast.error(`Delete ${v.name} failed`, reason(err));
		}
	}

	const voices = $derived([...list.items].sort((a, b) => Number(b.mine) - Number(a.mine) || a.name.localeCompare(b.name)));
	const editNeeds = $derived(!draft.name.trim() ? 'Name the voice' : editing?.sample && editing.kind !== VoiceKind.PRESET && !draft.transcript.trim() ? 'A voice needs the words its clip says' : draft.shared && editing?.kind === VoiceKind.CLONED && !editing.shared && !draft.consent.trim() ? 'Say who agreed to their voice being shared' : '');
</script>

<PageHeader />

<Card title="Voices" info="A voice is made once and named after: in chat, in a call, and as the voice of a speech request" flush>
	{#snippet tools()}
		<SearchBox bind:value={query} label="Search voices" />
		<NeoButton class="primary" elevation={2} onclick={() => (making = true)}>{#snippet icon()}<PlusIcon size={16} />{/snippet}Voice</NeoButton>
	{/snippet}
	{#if !list.settled}
		<Skeleton rows={3} secondary="24ch" />
	{:else if list.error}
		<Empty text={list.error} action="Retry" onclick={() => list.refresh()} />
	{:else if voices.length === 0 && query}
		<Empty icon={UserSoundIcon} text="No voices match" />
	{:else if voices.length === 0}
		<Empty icon={UserSoundIcon} text="No voices" hint={routesLoaded && routes.length === 0 ? 'A voice is spoken by a speech model, and none is running' : 'Clone one from a recording, describe one, or name one a model speaks in'} action="Make a voice" onclick={() => (making = true)} primary />
	{:else}
		<List head={{ primary: 'Voice', secondary: 'What it is', facts: ['Kind', 'Model', 'Language', 'Clip'] }}>
			{#each voices as v (v.id)}
				<ListRow
					lamp={v.error ? 'warning' : 'success'}
					shape={v.mine ? 'filled' : 'hollow'}
					primary={v.name}
					primaryTip={v.mine ? (v.shared ? 'Yours, shared with every account' : 'Yours') : 'Shared with you by another account'}
					secondary={v.error || v.description || v.instructions || v.transcript}
					secondaryColor={v.error ? 'warning' : undefined}
					secondaryTip={v.error ? `It cannot speak now: ${v.error}` : undefined}
					facts={[
						{ value: enumLabel(VoiceKindSchema, v.kind) },
						{ value: v.model || 'any', tip: v.model ? undefined : 'Any running model that can speak it' },
						{ value: v.language || '—' },
						{ value: v.sample ? clock(Math.round(v.sample.seconds)) : '—', tip: v.sample ? undefined : 'A preset speaks as its model does and has no clip' }
					]}
					menu={v.mine
						? [
								{ label: 'Edit', onclick: () => edit(v) },
								...(v.sample ? [{ label: 'Hear its clip', onclick: () => playClip(v) }] : []),
								{ label: 'Delete', danger: true, confirm: `Delete ${v.name}?`, onclick: () => remove(v) }
							]
						: v.sample
							? [{ label: 'Hear its clip', onclick: () => playClip(v) }]
							: undefined}
				>
					{#snippet action()}
						<RowAction label={playing === v.id ? 'Stop' : 'Hear it'} play={playing !== v.id} loading={fetching === v.id} disabled={!!v.error} onclick={() => play(v)} />
					{/snippet}
				</ListRow>
			{/each}
		</List>
	{/if}
</Card>

<VoiceEditor bind:open={making} {routes} {transcribes} canShare={account.reads} onsaved={() => list.refresh()} />

<Dialog bind:open={editOpen} title="Edit {editing?.name ?? 'voice'}" confirm="Save" busy={saving} needs={editNeeds} onconfirm={save}>
	<Text bind:value={draft.name} label="Name" info="What a request's voice field says" max={64} required />
	<Text bind:value={draft.description} label="Description" max={1000} />
	<FieldRow>
		<Text bind:value={draft.language} label="Language" info="What it speaks unless a request names another" unset="whatever the text is in" max={64} />
		<Slider bind:value={draft.speed} min={0.5} max={2} step={0.05} label="Speed" resting={1} optional />
	</FieldRow>
	{#if editing?.sample}
		<Textarea bind:value={draft.transcript} label="What the clip says" info="A speech model carries on from the clip and its words, so a wrong word here spoils the voice" rows={2} maxRows={6} max={4000} />
	{/if}
	{#if editing?.kind !== VoiceKind.PRESET || draft.instructions}
		<Textarea bind:value={draft.instructions} label={editing?.kind === VoiceKind.DESIGNED ? 'Design' : 'Style'} info="Sent with every request in this voice, in the words its model takes" rows={1} maxRows={4} max={4000} />
	{/if}
	{#if account.reads || editing?.shared}
		<Switch bind:checked={draft.shared} label="Share with every account" />
		{#if draft.shared && editing?.kind === VoiceKind.CLONED}
			<Text bind:value={draft.consent} label="Consent" info="Who agreed to their voice being copied, and how" max={1000} required />
		{/if}
	{/if}
</Dialog>
