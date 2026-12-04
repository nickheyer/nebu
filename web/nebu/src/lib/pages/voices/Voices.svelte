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
	import { settingsSummary } from '#lib/pages/voices/voices.js';
	import { EventKind } from '#lib/proto/nebu/v1/event_pb.js';
	import { VoiceKindSchema, VoiceSchema, type SpeechRoute, type Voice } from '#lib/proto/nebu/v1/voice_pb.js';
	import { toast } from '#lib/shell/notify.svelte.js';
	import Empty from '#lib/ui/Empty.svelte';
	import List from '#lib/ui/List.svelte';
	import ListRow from '#lib/ui/ListRow.svelte';
	import RowAction from '#lib/ui/RowAction.svelte';
	import SearchBox from '#lib/ui/SearchBox.svelte';
	import Skeleton from '#lib/ui/Skeleton.svelte';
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
			transcribes = res.transcribers.length > 0;
		} catch (err) {
			toast.error('Could not load speech routes', reason(err));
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

	// The form that makes a voice, and changes the one it is given
	let editorOpen = $state(false);
	let editing = $state<Voice>();

	function make() {
		editing = undefined;
		editorOpen = true;
	}

	function edit(v: Voice) {
		editing = v;
		editorOpen = true;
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

	// What the list says of one voice beyond its record: whether its route is running, and its settings
	function standing(v: Voice) {
		const route = routes.find((r) => r.name === v.model);
		const idle = routesLoaded && v.model !== '' && !route;
		// What the voice is, for one that says nothing more of itself
		const own = v.preset ? `${v.preset}, a built-in voice from ${v.model || 'a model'}` : '';
		return { idle, set: settingsSummary(v, route), own };
	}
</script>

<PageHeader />

<Card title="Voices" info="Save voices to use by name in chats, calls and speech requests." flush>
	{#snippet tools()}
		<SearchBox bind:value={query} label="Search voices" />
		<NeoButton class="primary" elevation={2} onclick={make}>{#snippet icon()}<PlusIcon size={16} />{/snippet}Voice</NeoButton>
	{/snippet}
	{#if !list.settled}
		<Skeleton rows={3} secondary="24ch" />
	{:else if list.error}
		<Empty text={list.error} action="Retry" onclick={() => list.refresh()} />
	{:else if voices.length === 0 && query}
		<Empty icon={UserSoundIcon} text="No voices match" />
	{:else if voices.length === 0}
		<Empty icon={UserSoundIcon} text="No voices" hint={routesLoaded && routes.length === 0 ? 'Start a speech model to create and use voices.' : 'Clone a recording, describe a new voice, or customize a built-in voice.'} action="Create voice" onclick={make} primary />
	{:else}
		<List head={{ primary: 'Voice', secondary: 'Description', facts: ['Kind', 'Model', 'Settings', 'Language', 'Clip'] }}>
			{#each voices as v (v.id)}
				{@const now = standing(v)}
				<ListRow
					lamp={v.error || now.idle ? 'warning' : 'success'}
					shape={v.mine ? 'filled' : 'hollow'}
					primary={v.name}
					primaryTip={v.mine ? (v.shared ? 'Yours, shared with every account' : 'Yours') : 'Shared with you by another account'}
					secondary={v.error || (now.idle ? `${v.model} is not running` : '') || v.description || v.instructions || v.transcript || now.own}
					secondaryColor={v.error || now.idle ? 'warning' : undefined}
					secondaryTip={v.error ? `Voice unavailable: ${v.error}` : now.idle ? `The voice was made for ${v.model}, which is not running. Start it or select another model in the voice settings.` : undefined}
					facts={[
						{ value: enumLabel(VoiceKindSchema, v.kind) },
						{ value: v.model || 'any', tip: v.model ? (now.idle ? 'Not running' : undefined) : 'Any running model that can speak it' },
						{ value: now.set || 'N/A', tip: now.set || "Uses the model default settings", clip: true },
						{ value: v.language || 'N/A' },
						{ value: v.sample ? clock(Math.round(v.sample.seconds)) : 'N/A', tip: v.sample ? undefined : 'Built-in voices have no reference clip' }
					]}
					menu={v.mine
						? [
								{ label: 'Edit', onclick: () => edit(v) },
								...(v.sample ? [{ label: 'Play sample', onclick: () => playClip(v) }] : []),
								{ label: 'Delete', danger: true, confirm: `Delete ${v.name}?`, onclick: () => remove(v) }
							]
						: v.sample
							? [{ label: 'Play sample', onclick: () => playClip(v) }]
							: undefined}
				>
					{#snippet action()}
						<RowAction label={playing === v.id ? 'Stop' : 'Preview'} play={playing !== v.id} loading={fetching === v.id} disabled={!!v.error} onclick={() => play(v)} />
					{/snippet}
				</ListRow>
			{/each}
		</List>
	{/if}
</Card>

<VoiceEditor bind:open={editorOpen} voice={editing} {routes} {transcribes} canShare={account.reads} onsaved={() => list.refresh()} />
