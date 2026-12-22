<script lang="ts">
	import { clone, create } from '@bufbuild/protobuf';
	import { onMount, untrack } from 'svelte';
	import { fade } from 'svelte/transition';
	import { goto } from '$app/navigation';
	import { NeoButton, NeoCloseButton } from '#lib/neo/buttons/index.js';
	import { NeoCheckbox } from '#lib/neo/inputs/index.js';
	import { NeoPill } from '#lib/neo/pill/index.js';
	import { NeoProgressBar } from '#lib/neo/progress/index.js';
	import { NeoSkeletonText } from '#lib/neo/skeletons/index.js';
	import { listModels, transcribeAudio, type ModelEntry } from '#lib/api/gateway.js';
	import { ListQuery } from '#lib/api/list.svelte.js';
	import { reason, rpc } from '#lib/api/transport.js';
	import { session as account } from '#lib/auth/session.svelte.js';
	import { num, pct } from '#lib/format.js';
	import { live } from '#lib/live/events.svelte.js';
	import { launchEntry } from '#lib/pages/serve/serve.js';
	import { ChatTurnSchema, ConversationSchema, type ChatTurn, type Conversation } from '#lib/proto/nebu/v1/chat_pb.js';
	import { EventKind } from '#lib/proto/nebu/v1/event_pb.js';
	import type { ToolServerStatus } from '#lib/proto/nebu/v1/tools_pb.js';
	import { immersion } from '#lib/shell/chrome.svelte.js';
	import { toast } from '#lib/shell/notify.svelte.js';
	import { prefs } from '#lib/state/prefs.svelte.js';
	import { viewport } from '#lib/state/viewport.svelte.js';
	import Dialog from '#lib/ui/Dialog.svelte';
	import Empty from '#lib/ui/Empty.svelte';
	import List from '#lib/ui/List.svelte';
	import ListRow from '#lib/ui/ListRow.svelte';
	import LoadMore from '#lib/ui/LoadMore.svelte';
	import SearchBox from '#lib/ui/SearchBox.svelte';
	import Skeleton from '#lib/ui/Skeleton.svelte';
	import Picker from '#lib/ui/fields/Picker.svelte';
	import Text from '#lib/ui/fields/Text.svelte';
	import Textarea from '#lib/ui/fields/Textarea.svelte';
	import Card from '#lib/ui/layout/Card.svelte';
	import PageHeader from '#lib/ui/layout/PageHeader.svelte';
	import PanelHeader from '#lib/ui/layout/PanelHeader.svelte';
	import Sheet from '#lib/ui/layout/Sheet.svelte';
	import Toolbar from '#lib/ui/layout/Toolbar.svelte';
	import { byDay, ChatSession, chooseFiles, hasGhostMemory, modelMode, modelOptions, serializeChatSettings, takesAudio, takesImages, takesReferences, voiceOnly, type PendingCall } from '#lib/pages/chat/chat.svelte.js';
	import { Call, phaseLabel } from '#lib/pages/chat/talk.svelte.js';
	import { canRecord, clock, kindOf, Recorder, sendable, toWav, transcribes, typeOf, voice, type FileKind } from '#lib/pages/chat/voice.svelte.js';
	import { canListen } from '#lib/audio/pcm.js';
	import SettingsPanel from '#lib/pages/chat/SettingsPanel.svelte';
	import Effort from '#lib/pages/chat/Effort.svelte';
	import { reasoningRequest } from '#lib/pages/chat/effort.svelte.js';
	import Turn from '#lib/pages/chat/Turn.svelte';
	import ArrowDownIcon from 'phosphor-svelte/lib/ArrowDownIcon';
	import ArrowsInIcon from 'phosphor-svelte/lib/ArrowsInIcon';
	import ArrowsOutIcon from 'phosphor-svelte/lib/ArrowsOutIcon';
	import ChatsCircleIcon from 'phosphor-svelte/lib/ChatsCircleIcon';
	import ChatsIcon from 'phosphor-svelte/lib/ChatsIcon';
	import EyeIcon from 'phosphor-svelte/lib/EyeIcon';
	import EyeSlashIcon from 'phosphor-svelte/lib/EyeSlashIcon';
	import GhostIcon from 'phosphor-svelte/lib/GhostIcon';
	import MicrophoneIcon from 'phosphor-svelte/lib/MicrophoneIcon';
	import MicrophoneSlashIcon from 'phosphor-svelte/lib/MicrophoneSlashIcon';
	import PhoneCallIcon from 'phosphor-svelte/lib/PhoneCallIcon';
	import PhoneDisconnectIcon from 'phosphor-svelte/lib/PhoneDisconnectIcon';
	import PaperclipIcon from 'phosphor-svelte/lib/PaperclipIcon';
	import PaperPlaneRightIcon from 'phosphor-svelte/lib/PaperPlaneRightIcon';
	import PlayIcon from 'phosphor-svelte/lib/PlayIcon';
	import PlusIcon from 'phosphor-svelte/lib/PlusIcon';
	import SlidersHorizontalIcon from 'phosphor-svelte/lib/SlidersHorizontalIcon';
	import SparkleIcon from 'phosphor-svelte/lib/SparkleIcon';
	import StopIcon from 'phosphor-svelte/lib/StopIcon';
	import XIcon from 'phosphor-svelte/lib/XIcon';

	let { id = '' }: { id?: string } = $props();

	const session = new ChatSession({
		cacheSettings: true,
		reasoning: () => reasoningRequest(current),
		// An answer read aloud as it was written is whole now
		answered: (turn) => {
			if (voice.auto && !call.on) voice.follow(turn.text, turn);
		}
	});
	const recorder = new Recorder();
	const call = new Call();
	let calling = $state(false);
	let callModel = $state('');
	let hearing = $state(false);
	let models = $state<ModelEntry[]>([]);
	// The chosen model as the gateway lists it, with its modalities, defaults, and reasoning effort levels
	const current: ModelEntry | undefined = $derived(models.find((m) => m.id === session.model));
	let modelsLoaded = $state(false);
	let modelsError = $state('');
	let servers = $state<ToolServerStatus[]>([]);
	let query = $state('');
	let text = $state('');
	let attachments = $state<File[]>([]);
	let scroller = $state<HTMLDivElement>();
	let box = $state<HTMLDivElement>();
	let flow = $state<HTMLDivElement>();
	// Whether the thread follows its newest words, off once the person scrolls up to read
	let pinned = $state(true);
	let listOpen = $state(false);
	let settingsOpen = $state(false);
	let openError = $state('');
	let renaming = $state<Conversation>();
	let renameOpen = $state(false);
	let renameTitle = $state('');
	let renameBusy = $state(false);
	let deleting = $state<Conversation>();
	let deleteOpen = $state(false);
	let deleteTraces = $state(false);
	let deleteBusy = $state(false);
	let ghostBusy = $state(false);
	let settingsSaveTimer: ReturnType<typeof setTimeout> | undefined;

	function cancelSettingsSave() {
		clearTimeout(settingsSaveTimer);
		settingsSaveTimer = undefined;
	}

	function flushSettingsSave() {
		if (settingsSaveTimer === undefined) return;
		cancelSettingsSave();
		if (!session.ghost && !session.isNew && session.turns.length > 0) {
			const snapshot = clone(ConversationSchema, session.conversation);
			snapshot.model = session.model;
			void rpc.chat.putConversation({ conversation: snapshot }).catch(() => undefined);
		}
	}

	function onSettingsChange() {
		if (session.ghost) {
			session.syncGhost();
			return;
		}
		prefs.writeChatSettings(serializeChatSettings(session.settings));
		if (!session.isNew) {
			const convId = session.conversation.id;
			clearTimeout(settingsSaveTimer);
			settingsSaveTimer = setTimeout(() => {
				settingsSaveTimer = undefined;
				if (!session.ghost && !session.isNew && session.conversation.id === convId) {
					void session.save().catch((err) => toast.error('Could not save settings', reason(err)));
				}
			}, 500);
		}
	}

	const conversations = new ListQuery<Conversation, { query: string }>(async (p, cursor, limit, signal) => {
		const res = await rpc.chat.listConversations({ query: p.query, cursor, limit }, { signal });
		return { items: res.conversations, next: res.nextCursor };
	}, []);

	$effect(() => {
		void conversations.load({ query });
	});

	onMount(() => {
		void loadModels();
		void loadServers();
		void voice.load();
		let routeTimer: ReturnType<typeof setTimeout> | undefined;
		let toolTimer: ReturnType<typeof setTimeout> | undefined;
		const stops = [
			live.on(EventKind.ROUTE, () => {
				clearTimeout(routeTimer);
				routeTimer = setTimeout(() => void loadModels(), 300);
			}),
			live.on(EventKind.TOOL_SERVER, () => {
				clearTimeout(toolTimer);
				toolTimer = setTimeout(() => void loadServers(), 300);
			}),
			live.on(EventKind.TRACE, (ev) => {
				if (ev.payload.case === 'trace') session.observe(ev.payload.value);
			})
		];
		return () => {
			clearTimeout(routeTimer);
			clearTimeout(toolTimer);
			flushSettingsSave();
			stops.forEach((stop) => stop());
			recorder.cancel();
			call.end();
			voice.stop();
			session.dispose();
		};
	});

	// Lists the gateway's routes, taking the first ready text route when the pick is gone
	async function loadModels() {
		try {
			models = await listModels();
			modelsError = '';
			if (!models.some((m) => m.ready && !voiceOnly(m) && m.id === session.model)) {
				const ready = models.filter((m) => m.ready && !voiceOnly(m));
				session.model = (ready.find((m) => modelMode(m) === 'text') ?? ready[0])?.id ?? '';
			}
		} catch (err) {
			modelsError = reason(err);
			toast.error('Could not load models', modelsError);
		} finally {
			modelsLoaded = true;
		}
	}

	async function loadServers() {
		try {
			servers = (await rpc.tools.listToolServers({ mesh: true })).servers;
		} catch (err) {
			toast.error('Could not load tool servers', reason(err));
		}
	}

	async function fetchModels(q: string, _cursor: string, _limit: number, signal: AbortSignal) {
		models = await listModels(signal);
		return { items: modelOptions(models, q), next: '' };
	}

	$effect(() => {
		const want = id;
		untrack(() => {
			openError = '';
			pinned = true;
			if (!want) {
				if (prefs.ghost) {
					if (!session.ghost) {
						if (hasGhostMemory()) session.restoreGhost();
						else {
							session.ghost = true;
							session.syncGhost();
						}
					}
					voice.setGhost(true);
					return;
				}
				if (!session.isNew) {
					flushSettingsSave();
					call.end();
					voice.stop();
					session.newConversation();
				}
				return;
			}
			if (session.ghost || prefs.ghost) {
				prefs.setGhost(false);
				voice.setGhost(false);
			}
			if (session.conversation.id === want) return;
			flushSettingsSave();
			call.end();
			voice.stop();
			session.open(want).catch((err) => {
				openError = reason(err);
				toast.error('Conversation failed to open', openError);
			});
		});
	});

	// A new conversation takes its address on its first save, the router leaving focus and scroll where they are
	$effect(() => {
		if (!id && session.saved && !session.ghost) void goto(`/chat/${session.saved}`, { replace: true, reset: false });
	});

	const mode = $derived(modelMode(current));
	const media = $derived(mode === 'image' || mode === 'video');
	// What the model takes with a message: what a text model reads, and what one that makes images or videos works from
	const reads = $derived(media ? takesReferences(current) : { image: takesImages(current), audio: takesAudio(current), video: false });
	const kindWords: Record<FileKind, string> = { image: 'images', video: 'videos', audio: 'audio' };
	const taken = $derived((['image', 'video', 'audio'] as const).filter((k) => reads[k]).map((k) => kindWords[k]));
	const attach = $derived(taken.length > 0);
	const attachLabel = $derived(`${media ? 'Attach reference' : 'Attach'} ${taken.length > 1 ? `${taken.slice(0, -1).join(', ')} or ${taken[taken.length - 1]}` : (taken[0] ?? '')}`);
	const transcriber = $derived.by(() => {
		if (voice.effectiveListen) return voice.effectiveListen;
		const able = models.filter(transcribes);
		return (able.find((m) => m.id === voice.listen) ?? able.find((m) => m.id === voice.defaults.transcription) ?? able[0])?.id ?? '';
	});
	const mic = $derived(session.model === '' ? '' : !media && reads.audio ? 'attach' : transcriber ? 'transcribe' : '');
	const micLabel = $derived(!canRecord ? 'Microphone access requires HTTPS or localhost' : recorder.on ? 'Stop recording' : mic === 'attach' ? 'Record a voice message' : `Dictate, transcribed by ${transcriber}`);
	const unread = $derived(attachments.filter((f) => !reads[kindOf(f) ?? 'image']));
	const note = $derived.by(() => {
		if (unread.length) return `${session.model} does not support ${[...new Set(unread.map((f) => kindWords[kindOf(f) ?? 'image']))].join(' or ')} input. Remove ${unread.length === 1 ? 'the attachment' : 'the attachments'} or choose a model that supports it.`;
		return '';
	});
	const infoNote = $derived.by(() => {
		const audio = session.carriesAudio || (!media && attachments.some((f) => kindOf(f) === 'audio'));
		if (audio && (session.settings.dialect === 'anthropic' || session.settings.dialect === 'ollama')) return 'Audio messages automatically use the OpenAI API.';
		return '';
	});
	const anyReady = $derived(models.some((m) => m.ready && !voiceOnly(m)));
	const canSend = $derived((text.trim() !== '' || (!media && attachments.length > 0)) && unread.length === 0 && !recorder.on && !hearing && session.model !== '' && !session.busy && !session.opening);
	const isRealtime = $derived(current?.capabilities.includes('realtime') ?? false);
	// What a call still lacks, empty once the model can be talked with: realtime models speak and hear on their own,
	// while standard chat models need a speech route and either a transcriber or native audio input
	const callNeeds = $derived.by(() => {
		if (!canListen) return 'Microphone access requires HTTPS or localhost';
		if (isRealtime) return '';
		if (!voice.effectiveSpeech) return 'Start a speech model to make a call';
		if (!transcriber && !reads.audio) return 'Start a transcription model to make a call';
		return '';
	});
	const callLabel = $derived(call.on ? 'Hang up' : callNeeds || `Talk with ${session.model}`);
	// Switching models while in a call hangs up the call cleanly instead of mismatching the active session
	$effect(() => {
		const model = session.model;
		if (call.on && callModel && model !== callModel) untrack(() => call.end());
	});
	$effect(() => {
		const busy = session.busy;
		untrack(() => (busy ? voice.begin() : voice.end()));
	});
	$effect(() => {
		const written = session.draft;
		if (!voice.auto || !session.busy || call.on || mode !== 'text' || !written) return;
		untrack(() => voice.follow(written));
	});
	const shown = $derived(session.turns.filter((t) => t.role !== 'tool'));
	const lastAssistant = $derived(session.turns.findLast((t) => t.role === 'assistant'));
	const userFallback = $derived(account.displayName || 'You');
	// The model the conversation was last sent to names its answers, the word for it when it has none
	const assistantFallback = $derived(session.conversation.model || session.model || 'The model');
	const userName = $derived(session.settings.userName || userFallback);
	const assistantName = $derived(session.settings.assistantName || assistantFallback);
	const draftTurn = $derived(create(ChatTurnSchema, { role: 'assistant', text: session.draft, toolCalls: session.draftCalls }));
	const groups = $derived(byDay(conversations.items));
	const noRoute = $derived(modelsLoaded && !modelsError && !anyReady);
	const quiet = $derived(shown.length === 0 && !session.busy);
	// Theater gives the whole window to the thread, the app's rail and bars and the columns beside it standing down
	const theater = $derived(prefs.chatTheater);
	const hideThinking = $derived(prefs.chatHideThinking);
	const columns = $derived(viewport.ultrawide && !theater);
	// The settings stand beside the thread they tune wherever the window has the room, and open over it only on a narrow one
	const settingsBeside = $derived(!viewport.mobile);
	// Open beside the thread on a wide window until the person says otherwise, and in theater only once asked for there
	let theaterSettings = $state(false);
	const settingsColumn = $derived(settingsBeside && (theater ? theaterSettings : (prefs.chatSettingsOpen ?? viewport.ultrawide)));
	// Tokens the last answer left in the context and the most the route holds, both known only after an answer
	const contextUsed = $derived(lastAssistant ? lastAssistant.promptTokens + lastAssistant.completionTokens : 0);
	const contextMax = $derived(current?.inventory.context_length ?? 0);
	const modalityLabels: Record<string, string> = {
		image: 'reads images',
		audio: 'reads audio',
		video: 'reads video',
		speech: 'speaks',
		transcription: 'transcribes'
	};
	const facts = $derived(
		current
			? [
					contextMax ? `${num(contextMax)} tokens of context` : '',
					current.inventory.quantization,
					...(current.inventory.modalities ?? []).map((m) => modalityLabels[m] ?? '')
				].filter(Boolean)
			: []
	);

	$effect(() => {
		if (!theater) return;
		untrack(() => (theaterSettings = false));
		return immersion.enter();
	});

	// T turns theater on and off and escape leaves it, unless the keys are going into a box or a dialog
	function theaterKey(e: KeyboardEvent) {
		const el = e.target as HTMLElement | null;
		const typing = el?.closest('input, textarea, select, [contenteditable], [role=dialog], dialog') !== null;
		if (e.key === 'Escape' && recorder.on && !e.defaultPrevented) {
			e.preventDefault();
			recorder.cancel();
		} else if (e.key === 'Escape' && theater && !typing && !e.defaultPrevented) prefs.chatTheater = false;
		else if ((e.key === 't' || e.key === 'T') && !typing && !e.ctrlKey && !e.metaKey && !e.altKey) prefs.chatTheater = !theater;
	}

	// Follows the thread as it grows until the person scrolls up
	$effect(() => {
		if (!flow) return;
		const watcher = new ResizeObserver(() => {
			if (pinned && scroller) scroller.scrollTop = scroller.scrollHeight;
		});
		watcher.observe(flow);
		return () => watcher.disconnect();
	});

	function onscroll() {
		if (scroller) pinned = scroller.scrollHeight - scroller.scrollTop - scroller.clientHeight < 64;
	}

	// Puts the caret back in the message box after a press of Send or Stop took it
	function focusBox() {
		box?.querySelector('textarea')?.focus();
	}

	function stop() {
		if (call.on) call.interrupt();
		voice.stop();
		session.stop();
		focusBox();
	}

	// What the model is told of a call when the conversation has a prompt of its own, which stands in place of the one
	// a spoken conversation is given
	const spokenHint = 'Your words are read aloud. Answer the way people talk, in short plain sentences, with no lists, headings or markup.';

	// Starts a spoken conversation that carries on from this one, or hangs up the one under way. What is said both
	// ways joins the thread as it is said
	async function talk() {
		if (call.on) return call.end();
		if (callNeeds) return void toast.error('Cannot start call', callNeeds);
		voice.stop();
		session.stop();
		calling = true;
		callModel = session.model;
		const system = session.settings.system.trim();
		const speakRoute = voice.effectiveSpeech;
		try {
			await call.start(
				{
					model: session.model,
					voice: speakRoute ? voice.spokenFor(speakRoute) : '',
					speak: speakRoute,
					listen: transcriber,
					instructions: system ? `${system}\n\n${spokenHint}` : '',
					history: session.turns.filter((t) => (t.role === 'user' || t.role === 'assistant') && t.text !== '').map((t) => ({ role: t.role as 'user' | 'assistant', text: t.text })),
					ghost: session.ghost || undefined
				},
				{
					heard: (said) => {
						pinned = true;
						void session.said('user', said);
					},
					words: (_item, words) => session.voicing(words),
					settled: (item, words) => {
						session.voicing();
						void session.said('assistant', words, item).then(() => {
							if (!session.ghost) conversations.refresh();
						});
					},
					failed: (message) => toast.error('Call', message),
					ended: () => {
						callModel = '';
						session.voicing();
						focusBox();
					}
				}
			);
		} catch (err) {
			callModel = '';
			toast.error('The call failed to start', reason(err));
		} finally {
			calling = false;
		}
	}

	async function send() {
		if (!canSend) return;
		const prompt = text.trim();
		const files = attachments;
		text = '';
		attachments = [];
		pinned = true;
		focusBox();
		// In a call, what is typed is said into it and answered aloud; attachments end the call first
		if (call.on) {
			if (mode === 'text' && files.length === 0) {
				call.say(prompt);
				void session.said('user', prompt);
				return;
			}
			call.end();
		}
		try {
			if (mode === 'image') await session.makeImages(prompt, files);
			else if (mode === 'video') await session.makeVideo(prompt, files);
			else await session.send(prompt, files, servers);
		} catch (err) {
			text = prompt;
			attachments = files;
			toast.error('Send failed', reason(err));
		}
		if (!session.ghost) conversations.refresh();
	}

	async function attempt(title: string, step: () => Promise<void>) {
		pinned = true;
		try {
			await step();
		} catch (err) {
			toast.error(title, reason(err));
		}
		if (!session.ghost) conversations.refresh();
	}

	// Enter sends, shift and enter starts a new line
	function onkeydown(e: KeyboardEvent) {
		if (e.key !== 'Enter' || e.shiftKey || e.isComposing) return;
		e.preventDefault();
		void send();
	}

	async function attachFiles() {
		const picked = await chooseFiles((['image', 'video', 'audio'] as const).filter((k) => reads[k]).map((k) => `${k}/*`).join(','));
		const kept: File[] = [];
		// A text model hears audio the browser has made a format it reads, a model working from audio is given the file as it is
		hearing = !media && picked.some((f) => kindOf(f) === 'audio');
		try {
			for (const picked_ of picked) {
				const kind = kindOf(picked_);
				if (!kind || !reads[kind]) {
					toast.error(`${picked_.name} was not attached`, `${session.model} supports these input types: ${taken.join(', ')}`);
					continue;
				}
				// A file the browser gave no media type is given the one its name stands for
				const f = picked_.type ? picked_ : new File([picked_], picked_.name, { type: typeOf(picked_) });
				try {
					kept.push(kind === 'audio' && !media ? await sendable(f) : f);
				} catch (err) {
					toast.error(`${f.name} could not be read as audio`, reason(err));
				}
			}
		} finally {
			hearing = false;
		}
		attachments = [...attachments, ...kept];
	}

	async function record() {
		if (!canRecord) return void toast.error('Microphone unavailable', 'Microphone access requires HTTPS or localhost');
		if (recorder.on) return recorder.stop();
		let clip: Blob | undefined;
		try {
			clip = await recorder.record();
		} catch (err) {
			toast.error('Recording failed', reason(err));
			return;
		}
		if (!clip) return;
		const seconds = recorder.seconds;
		const into = mic;
		hearing = true;
		try {
			const wav = await toWav(clip);
			if (into === 'transcribe' && transcriber) {
				const { text: heard, trace } = await transcribeAudio(transcriber, wav, 'recording.wav', undefined, '', session.ghost);
				if (trace) session.addExtraTrace(trace);
				if (heard) text = text.trim() ? `${text.trimEnd()} ${heard}` : heard;
				else toast.info('No speech was detected in the recording');
			} else {
				attachments = [...attachments, new File([wav], `Recording ${clock(seconds)}.wav`, { type: 'audio/wav' })];
			}
		} catch (err) {
			toast.error(into === 'transcribe' ? 'Transcription failed' : 'Recording failed', reason(err));
		} finally {
			hearing = false;
			focusBox();
		}
	}

	function toggleSettings() {
		if (!settingsBeside) settingsOpen = true;
		else if (theater) theaterSettings = !theaterSettings;
		else prefs.chatSettingsOpen = !settingsColumn;
	}

	function closeSettings() {
		if (theater) theaterSettings = false;
		else prefs.chatSettingsOpen = false;
	}

	function latest() {
		pinned = true;
		if (scroller) scroller.scrollTo({ top: scroller.scrollHeight, behavior: viewport.reducedMotion ? 'auto' : 'smooth' });
	}

	// Messages shown after one, which a rewrite of it removes
	function laterThan(turn: ChatTurn): number {
		return shown.length - 1 - shown.indexOf(turn);
	}

	// Removes one message and leaves the rest, a conversation emptied by it giving way to a new one
	async function deleteTurn(turn: ChatTurn, removeTraces = false) {
		try {
			const remaining = await session.deleteTurn(turn, removeTraces);
			if (!remaining && !session.ghost) void goto('/chat', { replace: true });
		} catch (err) {
			toast.error('Delete failed', reason(err));
		}
		if (!session.ghost) conversations.refresh();
	}

	async function toggleGhost() {
		if (session.busy || ghostBusy || session.opening) return;
		cancelSettingsSave();
		call.end();
		voice.stop();
		recorder.cancel();
		if (session.ghost) {
			prefs.setGhost(false);
			voice.setGhost(false);
			session.exitGhost();
			text = '';
			attachments = [];
			return;
		}
		ghostBusy = true;
		try {
			const { evicted } = await session.enterGhost();
			prefs.setGhost(true);
			voice.setGhost(true);
			if (id) void goto('/chat', { replace: true, reset: false });
			if (evicted) {
				conversations.refresh();
				toast.info('Ghost mode enabled — removed session and traces from database');
			}
		} catch (err) {
			toast.error('Could not enable ghost mode', reason(err));
		} finally {
			ghostBusy = false;
		}
	}

	function newConversation() {
		listOpen = false;
		if (session.ghost) {
			call.end();
			voice.stop();
			recorder.cancel();
			session.resetGhost();
			text = '';
			attachments = [];
			return;
		}
		if (!id && session.turns.length > 0) {
			call.end();
			voice.stop();
			recorder.cancel();
			session.newConversation();
			text = '';
			attachments = [];
			return;
		}
		void goto('/chat');
	}

	function openConversation(c: Conversation) {
		listOpen = false;
		void goto(`/chat/${c.id}`);
	}

	function startRename(c: Conversation) {
		renaming = c;
		renameTitle = c.title;
		renameOpen = true;
	}

	async function rename() {
		const title = renameTitle.trim();
		const target = renaming;
		if (!title || !target) return;
		renameBusy = true;
		try {
			await rpc.chat.renameConversation({ id: target.id, title });
			if (session.conversation.id === target.id) session.conversation.title = title;
			renameOpen = false;
			conversations.refresh();
		} catch (err) {
			toast.error('Rename failed', reason(err));
		} finally {
			renameBusy = false;
		}
	}

	function startDelete(c: Conversation) {
		deleting = c;
		deleteTraces = false;
		deleteOpen = true;
	}

	async function confirmDelete() {
		const target = deleting;
		if (!target) return;
		deleteBusy = true;
		try {
			await rpc.chat.deleteConversation({
				id: target.id,
				deleteTraces,
				extraTraceIds: deleteTraces && target.id === session.conversation.id ? session.extraTraceIds : []
			});
			deleteOpen = false;
			deleting = undefined;
			if (session.conversation.id === target.id) {
				cancelSettingsSave();
				void goto('/chat');
			}
			conversations.refresh();
		} catch (err) {
			toast.error('Delete failed', reason(err));
		} finally {
			deleteBusy = false;
		}
	}
</script>

<!-- The search shows once there is a conversation to find or a search to clear -->
{#snippet search()}
	<Toolbar>
		{#if query || conversations.items.length}
			<span class="find"><SearchBox bind:value={query} width="100%" /></span>
		{:else}
			<span class="fill"></span>
		{/if}
		<NeoButton elevation={2} onclick={newConversation}>{#snippet icon()}<PlusIcon size={16} />{/snippet}New</NeoButton>
	</Toolbar>
{/snippet}

{#snippet conversationList()}
	{#if !conversations.settled}
		<Skeleton rows={6} dot={false} primary="20ch" secondary={false} facts={0} action={false} />
	{:else if conversations.error}
		<Empty text={conversations.error} action="Retry" onclick={() => conversations.refresh()} />
	{:else if conversations.items.length === 0}
		{#if query}
			<Empty text="No matches" action="Clear search" onclick={() => (query = '')} />
		{:else}
			<Empty icon={ChatsCircleIcon} text="No conversations" hint="Conversations appear here after you send the first message." />
		{/if}
	{:else}
		{#each groups as g (g.label)}
			<List head={{ primary: g.label }} label={g.label}>
				{#each g.items as c (c.id)}
					<ListRow
						primary={c.title || 'Untitled'}
						selected={c.id === session.conversation.id}
						onclick={() => openConversation(c)}
						menu={[
							{ label: 'Rename', onclick: () => startRename(c) },
							{ label: 'Delete', danger: true, onclick: () => startDelete(c) }
						]}
					/>
				{/each}
			</List>
		{/each}
		<LoadMore next={conversations.next} loading={conversations.loading} onmore={() => conversations.more()} />
	{/if}
{/snippet}

{#snippet settingsForm()}
	{#key session.conversation.id}
		<SettingsPanel
			bind:settings={() => session.settings, (v) => (session.conversation.settings = v)}
			{mode}
			defaults={current?.defaults}
			{servers}
			contextLength={current?.inventory.context_length ?? 0}
			{userFallback}
			{assistantFallback}
			readsAudio={reads.audio}
			ghost={session.ghost}
			onchange={onSettingsChange}
		/>
	{/key}
{/snippet}

{#snippet settingsToggle()}
	<NeoButton text aria-label="Settings" title="Settings" aria-pressed={settingsBeside ? settingsColumn : undefined} color={settingsColumn ? 'primary' : undefined} onclick={toggleSettings}>{#snippet icon()}<SlidersHorizontalIcon size={20} />{/snippet}</NeoButton>
{/snippet}

{#snippet head()}
	<div class="bar dense">
		{#if !columns}
			<NeoButton text aria-label="Conversations" title="Conversations" onclick={() => (listOpen = true)}>{#snippet icon()}<ChatsIcon size={20} />{/snippet}</NeoButton>
		{/if}
		<span class="model">
			<Picker bind:value={() => session.model || undefined, (v) => (session.model = v ?? '')} fetch={fetchModels} label="Model" placeholder={noRoute ? 'No models running' : 'Choose a model'} compact disabled={noRoute} current={session.model} />
		</span>
		<Effort model={current} />
		<span class="tools">
			<NeoButton
				text
				aria-label={session.ghost ? 'Leave ghost mode' : 'Ghost mode'}
				title={session.busy ? 'Wait for response to finish' : session.ghost ? 'Leave ghost mode (wipes in-memory chat and restores saved settings)' : 'Ghost mode: nothing saved to database, traces, logs, or browser cache'}
				aria-pressed={session.ghost}
				color={session.ghost ? 'primary' : undefined}
				disabled={session.busy || ghostBusy || session.opening}
				loading={ghostBusy}
				onclick={toggleGhost}
			>
				{#snippet icon()}<GhostIcon size={20} weight={session.ghost ? 'fill' : 'regular'} />{/snippet}
			</NeoButton>
			{#if !media}
				<NeoButton text aria-label={hideThinking ? 'Show thinking' : 'Hide thinking'} title={hideThinking ? 'Show thinking' : 'Hide thinking'} aria-pressed={hideThinking} color={hideThinking ? 'primary' : undefined} onclick={() => (prefs.chatHideThinking = !hideThinking)}>
					{#snippet icon()}{#if hideThinking}<EyeSlashIcon size={20} />{:else}<EyeIcon size={20} />{/if}{/snippet}
				</NeoButton>
			{/if}
			<NeoButton text aria-label={theater ? 'Leave theater mode' : 'Theater mode'} title={theater ? 'Leave theater mode (t)' : 'Theater mode (t)'} aria-pressed={theater} color={theater ? 'primary' : undefined} onclick={() => (prefs.chatTheater = !theater)}>
				{#snippet icon()}{#if theater}<ArrowsInIcon size={20} />{:else}<ArrowsOutIcon size={20} />{/if}{/snippet}
			</NeoButton>
			{@render settingsToggle()}
		</span>
	</div>
{/snippet}

{#snippet hero()}
	<div class="hero">
		<span class="orb" aria-hidden="true">
			{#if session.ghost}<GhostIcon size={36} weight="fill" />{:else}<SparkleIcon size={36} weight="fill" />{/if}
		</span>
		<h2 class="greeting">{assistantName}</h2>
		{#if facts.length}<p class="secondary">{facts.join(' \u00b7 ')}</p>{/if}
	</div>
{/snippet}

{#snippet messages()}
	{#if session.opening}
		<Skeleton kind="text" rows={6} />
	{:else if openError && shown.length === 0}
		<Empty icon={ChatsCircleIcon} text="Conversation failed to open" hint={openError} action="Start a new one" onclick={newConversation} />
	{:else if quiet && !modelsLoaded}
		<Skeleton kind="text" rows={2} />
	{:else if quiet && modelsError}
		<Empty icon={PlayIcon} text="Could not load models" hint={modelsError} action="Retry" onclick={loadModels} />
	{:else if quiet && !anyReady}
		{#if account.reads}
			<Empty icon={PlayIcon} text="No models are running" hint="Chat needs a running model" action={launchEntry(live).long} href={launchEntry(live).href} primary />
		{:else}
			<Empty icon={PlayIcon} text="No models are running" hint="Chat needs a running model" />
		{/if}
	{:else if quiet}
		{@render hero()}
	{/if}
	{#each shown as turn (turn.id || turn)}
		{@const idle = !session.busy && !session.opening}
		<Turn
			{turn}
			{session}
			name={turn.role === 'user' ? userName : assistantName}
			{hideThinking}
			traceLinks={account.reads}
			pending={turn === lastAssistant ? session.pending : []}
			later={laterThan(turn)}
			onedit={idle && (turn.role !== 'user' || session.model !== '') ? (text: string) => attempt('Edit failed', () => session.editTurn(turn, text, servers, mode)) : undefined}
			onretry={idle && session.model !== '' ? () => attempt('Could not regenerate the response', () => session.retryTurn(turn, servers, mode)) : undefined}
			ondelete={idle ? (removeTraces: boolean) => deleteTurn(turn, removeTraces) : undefined}
			onrun={(c: PendingCall) => attempt('Tool call failed', () => session.runCall(c, servers))}
			onskip={(c: PendingCall) => attempt('Tool call failed', () => session.skipCall(c, servers))}
		/>
	{/each}
	{#if session.busy}
		{#if mode === 'video'}
			<Turn turn={draftTurn} {session} name={assistantName} streaming>
				<div class="track">
					<span class="bar-fill"><NeoProgressBar value={session.videoProgress ?? 0} elevation={-1} height="8px" width="100%" color="primary" /></span>
					<span class="num secondary">{session.videoProgress === null ? 'Queued' : pct(session.videoProgress)}</span>
				</div>
			</Turn>
		{:else if mode === 'image'}
			<Turn turn={draftTurn} {session} name={assistantName} streaming>
				<div class="tiles">
					{#each { length: session.settings.image?.count || current?.defaults?.images?.n || 1 } as _, i (i)}
						<NeoSkeletonText lines={1} width="256px" height="256px" />
					{/each}
				</div>
			</Turn>
		{:else}
			<Turn turn={draftTurn} {session} name={assistantName} {hideThinking} streaming />
		{/if}
	{/if}
{/snippet}

{#snippet sendButton()}
	{#if session.busy}
		<NeoButton elevation={3} rounded aria-label="Stop" onclick={stop}>{#snippet icon()}<StopIcon size={20} weight="fill" />{/snippet}Stop</NeoButton>
	{:else}
		<NeoButton class="primary" elevation={3} rounded disabled={!canSend} onclick={send}>{#snippet icon()}<PaperPlaneRightIcon size={20} weight="fill" />{/snippet}Send</NeoButton>
	{/if}
{/snippet}

<!-- The message box and its controls are one console raised from the stage, the box a well pressed into it -->
{#snippet composer()}
	<div class="dock">
		{#if attachments.length}
			<div class="pills">
				{#each attachments as f, i (i)}
					<NeoPill size="small" close label={f.name} color={unread.includes(f) ? 'warning' : undefined} onClose={() => (attachments = attachments.filter((_, j) => j !== i))} />
				{/each}
			</div>
		{/if}
		{#if call.on}
			<div class="rec" role="status">
				<span class="ring" class:theirs={call.phase === 'speaking'} style:--level={call.muted && call.phase !== 'speaking' ? 0 : call.level} aria-hidden="true"></span>
				<span>{phaseLabel[call.phase]}</span>
				<span class="num">{clock(call.seconds)}</span>
				<span class="secondary">{call.phase === 'speaking' ? 'Speak to interrupt' : call.muted ? 'The microphone is off' : `${assistantName} is listening`}</span>
				<span class="recacts">
					<NeoButton text aria-pressed={call.muted} onclick={() => (call.muted = !call.muted)}>
						{#snippet icon()}{#if call.muted}<MicrophoneSlashIcon size={16} />{:else}<MicrophoneIcon size={16} />{/if}{/snippet}{call.muted ? 'Unmute' : 'Mute'}
					</NeoButton>
					<NeoButton text color="error" onclick={() => call.end()}>{#snippet icon()}<PhoneDisconnectIcon size={16} weight="fill" />{/snippet}Hang up</NeoButton>
				</span>
			</div>
		{/if}
		{#if recorder.on || hearing}
			<div class="rec" role="status">
				<span class="led" class:live={recorder.on} aria-hidden="true"></span>
				{#if recorder.on}
					<span>Recording</span>
					<span class="num">{clock(recorder.seconds)}</span>
					<span class="secondary">{mic === 'transcribe' ? 'Stop recording to transcribe into your message' : 'Stop recording to attach the audio'}</span>
					<span class="recacts">
						<NeoButton text onclick={() => recorder.cancel()}>{#snippet icon()}<XIcon size={16} />{/snippet}Cancel</NeoButton>
						<NeoButton text color="error" onclick={() => recorder.stop()}>{#snippet icon()}<StopIcon size={16} weight="fill" />{/snippet}Stop</NeoButton>
					</span>
				{:else}
					<span>{mic === 'transcribe' ? 'Transcribing' : 'Processing audio'}</span>
				{/if}
			</div>
		{/if}
		<div class="line">
			{#if attach}
				<span class="beside"><NeoButton text aria-label={attachLabel} title={attachLabel} disabled={hearing || call.on} onclick={attachFiles}>{#snippet icon()}<PaperclipIcon size={20} />{/snippet}</NeoButton></span>
			{/if}
			{#if mic}
				<span class="beside">
					<NeoButton text aria-label={micLabel} title={micLabel} aria-pressed={recorder.on} color={recorder.on ? 'error' : undefined} disabled={hearing || call.on} onclick={record}>
						{#snippet icon()}{#if recorder.on}<StopIcon size={20} weight="fill" />{:else}<MicrophoneIcon size={20} />{/if}{/snippet}
					</NeoButton>
				</span>
			{/if}
			{#if mode === 'text' && session.model !== ''}
				<span class="beside">
					<NeoButton text aria-label={callLabel} title={callLabel} aria-pressed={call.on} color={call.on ? 'error' : undefined} loading={calling} disabled={hearing || recorder.on} onclick={talk}>
						{#snippet icon()}{#if call.on}<PhoneDisconnectIcon size={20} weight="fill" />{:else}<PhoneCallIcon size={20} />{/if}{/snippet}
					</NeoButton>
				</span>
			{/if}
			<!-- svelte-ignore a11y_no_static_element_interactions -->
			<div class="box" bind:this={box} {onkeydown}>
				<Textarea bind:value={text} placeholder={session.model === '' ? 'No models running' : `Message ${assistantName}`} rows={1} maxRows={10} disabled={session.model === ''} />
			</div>
			<span class="beside">{@render sendButton()}</span>
		</div>
		<div class="under">
			{#if note}
				<span class="note">{note}</span>
			{:else if infoNote}
				<span class="info-note">{infoNote}</span>
			{:else}
				<span class="hint">{recorder.on ? 'Escape cancels the recording' : call.on ? 'Press Enter to speak your message in the call' : 'Enter to send, Shift+Enter for a new line'}</span>
			{/if}
			{#if contextUsed > 0 && contextMax > 0}
				<span class="gauge" title="{num(contextUsed)} of {num(contextMax)} context tokens used">
					<span class="meter"><NeoProgressBar value={Math.min(100, (contextUsed / contextMax) * 100)} elevation={-1} height="6px" width="100%" color={contextUsed / contextMax > 0.85 ? 'warning' : 'primary'} immediate /></span>
					<span class="num">{pct((contextUsed / contextMax) * 100)} of context</span>
				</span>
			{/if}
		</div>
	</div>
{/snippet}

<svelte:window onkeydown={theaterKey} />

<PageHeader title={id && session.conversation.title ? session.conversation.title : undefined} />

<div class="chat" class:theater>
	{#if columns}
		<div class="col side">
			<Card flush grow tools={search}>
				<div class="scroll">{@render conversationList()}</div>
			</Card>
		</div>
	{/if}
	<div class="col main">
		<section class="stage" class:ghost={session.ghost} aria-label="Conversation">
			{@render head()}
			{#if session.ghost}
				<div class="ghost-bar" role="status">
					<span class="ghost-icon" aria-hidden="true"><GhostIcon size={16} weight="fill" /></span>
					<span class="ghost-copy">Ghost mode — nothing saved to database, traces, logs, or browser cache.</span>
					<NeoButton text class="ghost-exit" disabled={session.busy || ghostBusy} onclick={toggleGhost}>Exit</NeoButton>
				</div>
			{/if}
			<div class="well">
				<div class="scroll thread" class:centred={quiet && !session.opening} bind:this={scroller} {onscroll}>
					<div class="flow" bind:this={flow}>{@render messages()}</div>
				</div>
				{#if !pinned}
					<span class="jump" transition:fade={{ duration: 120 }}>
						<NeoButton elevation={3} rounded aria-label="Jump to the latest message" title="Jump to the latest message" onclick={latest}>{#snippet icon()}<ArrowDownIcon size={18} />{/snippet}</NeoButton>
					</span>
				{/if}
			</div>
			{@render composer()}
		</section>
		{#if !columns}
			<Sheet bind:open={listOpen} width={360} side="left">
				<PanelHeader title="Conversations" onclose={() => (listOpen = false)} />
				<div class="sheetsearch">{@render search()}</div>
				<div class="sheetlist">{@render conversationList()}</div>
			</Sheet>
		{/if}
		{#if !settingsBeside}
			<Sheet bind:open={settingsOpen} width={400}>
				<PanelHeader title="Settings" onclose={() => (settingsOpen = false)} />
				{@render settingsForm()}
			</Sheet>
		{/if}
		<Dialog bind:open={renameOpen} title="Rename conversation" confirm="Rename" busy={renameBusy} needs={renameTitle.trim() ? '' : 'Give it a title'} onconfirm={rename}>
			<Text bind:value={renameTitle} label="Title" max={64} />
		</Dialog>
		<Dialog bind:open={deleteOpen} title="Delete conversation" confirm="Delete" danger busy={deleteBusy} onconfirm={confirmDelete}>
			<p class="confirm-text">Delete <strong>{deleting?.title || 'Untitled'}</strong>? This removes the conversation and any stored files.</p>
			<div class="delete-option">
				<NeoCheckbox bind:checked={deleteTraces} elevation={-1} label="Also delete traces and all database records" />
				<p class="secondary delete-hint">Permanently removes gateway traces, prompts, and responses for this session from the database and live view (retroactively like ghost mode).</p>
			</div>
		</Dialog>
	</div>
	{#if settingsColumn}
		<div class="col settings">
			<Card title="Settings" flush grow>
				{#snippet tools()}<NeoCloseButton text aria-label="Close settings" onclick={closeSettings} />{/snippet}
				<div class="scroll form">{@render settingsForm()}</div>
			</Card>
		</div>
	{/if}
</div>

<style>
	/* Fills the viewport under the top bar so only the columns scroll */
	.chat {
		--chat-measure: 48rem;

		display: flex;
		gap: var(--nebu-space-5);
		height: calc(100dvh - var(--nebu-top, 60px) - 1px - var(--nebu-pad-top) - var(--nebu-pad-bottom) - var(--nebu-bottom, 0px));
		min-height: 0;
	}
	/* Theater gives the thread the whole window, a wider measure and larger words */
	.chat.theater {
		--chat-measure: 60rem;

		height: 100dvh;
		font-size: 17px;
		animation: nebu-reveal 260ms var(--nebu-settle) backwards;
	}
	.col {
		display: flex;
		flex-direction: column;
		min-width: 0;
	}
	.side {
		flex: 0 0 280px;
	}
	.main {
		flex: 1 1 auto;
	}
	.settings {
		flex: 0 0 360px;
	}
	/* The stage is one slab holding the bar, the well the thread scrolls in and the console under it */
	.stage {
		display: flex;
		flex: 1 1 auto;
		flex-direction: column;
		gap: var(--nebu-space-3);
		min-width: 0;
		min-height: 0;
		padding: var(--nebu-space-3) var(--nebu-space-4) var(--nebu-space-4);
		background: var(--neo-background-color);
		border-radius: var(--neo-border-radius-md);
		box-shadow: var(--neo-box-shadow-raised-2), var(--nebu-machined);
	}
	.theater .stage {
		padding: var(--nebu-space-3) var(--nebu-space-5) var(--nebu-space-5);
		border-radius: 0;
		box-shadow: none;
	}
	.bar {
		display: flex;
		flex: 0 0 auto;
		gap: var(--nebu-space-2);
		align-items: center;
		min-width: 0;
	}
	/* The thread is read through a window pressed into the stage */
	.well {
		position: relative;
		display: flex;
		flex: 1 1 auto;
		flex-direction: column;
		min-height: 0;
		border-radius: var(--neo-border-radius-md);
		box-shadow: var(--neo-box-shadow-inset-3);
	}
	.scroll {
		display: flex;
		flex: 1 1 auto;
		flex-direction: column;
		height: 0;
		overflow-x: hidden;
		overflow-y: auto;
	}
	.thread,
	.form {
		padding: 0 var(--nebu-card-pad);
	}
	.thread {
		border-radius: inherit;
		scrollbar-gutter: stable both-edges;
	}
	.form {
		padding-right: calc(var(--nebu-card-pad) + var(--nebu-scroll-pad));
		padding-bottom: var(--nebu-space-3);
		scrollbar-gutter: stable;
	}
	/* The thread and the console under it share one reading column in the middle of the stage */
	.flow {
		display: flex;
		flex: 1 0 auto;
		flex-direction: column;
		gap: var(--nebu-space-5);
		width: 100%;
		max-width: var(--chat-measure);
		min-width: 0;
		margin: 0 auto;
		padding: var(--nebu-space-5) 0;
	}
	.centred .flow {
		justify-content: center;
	}
	/* A new conversation opens on the model it talks to, its mark on an orb raised from the well */
	.hero {
		display: flex;
		flex-direction: column;
		gap: var(--nebu-space-2);
		align-items: center;
		padding: var(--nebu-space-6) 0;
		text-align: center;
	}
	.orb {
		display: grid;
		place-items: center;
		width: 88px;
		height: 88px;
		margin-bottom: var(--nebu-space-3);
		color: var(--neo-color-primary);
		background: var(--neo-background-color);
		border-radius: 50%;
		box-shadow: var(--neo-box-shadow-convex-4), var(--nebu-machined);
	}
	.greeting {
		max-width: 100%;
		font-size: var(--nebu-text-title);
		overflow-wrap: anywhere;
	}
	.jump {
		position: absolute;
		right: var(--nebu-space-4);
		bottom: var(--nebu-space-4);
		display: inline-flex;
	}
	.model {
		display: flex;
		flex: 1 1 12rem;
		min-width: 0;
		max-width: 32rem;
	}
	.tools {
		display: inline-flex;
		flex: 0 0 auto;
		gap: var(--nebu-space-1);
		align-items: center;
		margin-left: auto;
	}
	.model > :global(*) {
		flex: 1 1 auto;
		min-width: 0;
	}
	.sheetsearch {
		display: flex;
		min-width: 0;
	}
	.sheetlist {
		display: flex;
		flex-direction: column;
		min-width: 0;
		margin: var(--nebu-space-3) calc(-1 * (var(--nebu-sheet-pad) + var(--nebu-scroll-pad))) 0 calc(-1 * var(--nebu-sheet-pad));
		--nebu-row-inset: var(--nebu-sheet-pad);
	}
	.dock {
		display: flex;
		flex: 0 0 auto;
		flex-direction: column;
		gap: var(--nebu-space-2);
		width: 100%;
		max-width: calc(var(--chat-measure) + 2 * var(--nebu-space-4));
		min-width: 0;
		margin: 0 auto;
		padding: var(--nebu-space-3) var(--nebu-space-4);
		background: var(--neo-background-color);
		border-radius: 20px;
		box-shadow: var(--neo-box-shadow-raised-3), var(--nebu-machined);
	}
	.find {
		display: flex;
		flex: 1 1 0;
		min-width: 0;
	}
	.pills {
		display: flex;
		flex-wrap: wrap;
		gap: var(--nebu-space-1);
	}
	.rec {
		display: flex;
		flex-wrap: wrap;
		gap: var(--nebu-space-2);
		align-items: center;
		min-height: 32px;
		font-size: var(--nebu-text-secondary);
	}
	.led {
		width: 10px;
		height: 10px;
		background: var(--neo-shadow-color-dark);
		border-radius: 50%;
	}
	.led.live {
		background: var(--neo-color-error);
		box-shadow: 0 0 8px color-mix(in srgb, var(--neo-color-error) 70%, transparent);
		animation: led-live 1.2s ease-in-out infinite;
	}
	@keyframes led-live {
		50% {
			opacity: 0.35;
		}
	}
	/* Whoever is making sound in a call swells the ring, the person's in the accent and the model's in green */
	.ring {
		width: 10px;
		height: 10px;
		margin: 0 6px;
		background: var(--neo-color-primary);
		border-radius: 50%;
		box-shadow: 0 0 0 calc(var(--level, 0) * 9px) color-mix(in srgb, var(--neo-color-primary) 30%, transparent);
		transition: box-shadow 80ms linear;
	}
	.ring.theirs {
		background: var(--neo-color-success);
		box-shadow: 0 0 0 calc(var(--level, 0) * 9px) color-mix(in srgb, var(--neo-color-success) 30%, transparent);
	}
	.recacts {
		display: inline-flex;
		gap: var(--nebu-space-1);
		margin-left: auto;
	}
	.note {
		color: var(--neo-color-warning);
	}
	.info-note {
		color: var(--nebu-text-muted);
	}
	.ghost-bar {
		display: flex;
		flex: 0 0 auto;
		gap: var(--nebu-space-2);
		align-items: center;
		min-width: 0;
		padding: 4px var(--nebu-space-3);
		font-size: var(--nebu-text-caption);
		color: var(--neo-color-primary);
		background: color-mix(in srgb, var(--neo-color-primary) 9%, transparent);
		border: 1px solid color-mix(in srgb, var(--neo-color-primary) 28%, transparent);
		border-radius: var(--neo-border-radius);
	}
	.ghost-icon {
		display: inline-flex;
		flex: 0 0 auto;
	}
	.ghost-copy {
		flex: 1 1 auto;
		min-width: 0;
	}
	.ghost-bar :global(.ghost-exit) {
		--neo-btn-padding: 0 8px;
		--neo-btn-margin: 0;
		flex: 0 0 auto;
		min-height: 24px;
		font-size: var(--nebu-text-caption);
	}
	.confirm-text {
		margin: 0;
		font-size: var(--nebu-text-secondary);
		line-height: 1.5;
	}
	.delete-option {
		display: flex;
		flex-direction: column;
		gap: var(--nebu-space-1);
		padding-top: var(--nebu-space-1);
	}
	.delete-hint {
		margin: 0;
		padding-left: 28px;
		font-size: var(--nebu-text-caption);
		line-height: 1.4;
	}
	.line {
		display: flex;
		gap: var(--nebu-space-2);
		align-items: flex-end;
		min-width: 0;
	}
	.box {
		flex: 1 1 auto;
		min-width: 0;
	}
	.box :global(.neo-textarea-group) {
		margin: 0;
	}
	.beside {
		display: inline-flex;
		flex: 0 0 auto;
		align-items: center;
		min-height: var(--nebu-input-height);
	}
	.under {
		display: flex;
		flex-wrap: wrap;
		gap: var(--nebu-space-1) var(--nebu-space-4);
		align-items: center;
		justify-content: space-between;
		min-height: 20px;
		font-size: var(--nebu-text-caption);
		color: var(--nebu-text-muted);
	}
	.gauge {
		display: inline-flex;
		gap: var(--nebu-space-2);
		align-items: center;
		margin-left: auto;
	}
	.meter {
		display: inline-flex;
		width: 72px;
	}
	.track {
		display: flex;
		gap: var(--nebu-space-3);
		align-items: center;
		max-width: 32rem;
	}
	.bar-fill {
		display: flex;
		flex: 1 1 auto;
		min-width: 0;
	}
	.tiles {
		display: flex;
		flex-wrap: wrap;
		gap: var(--nebu-space-2);
	}
	/* A narrow window gives its width to the words, the stage losing its own frame */
	@media (max-width: 720px) {
		.stage {
			gap: var(--nebu-space-2);
			padding: 0;
			box-shadow: none;
		}
		.thread {
			padding: 0 var(--nebu-space-3);
		}
		.dock {
			padding: var(--nebu-space-2) var(--nebu-space-3);
			border-radius: 16px;
		}
		.hint {
			display: none;
		}
		.under:not(:has(.gauge, .note, .info-note)) {
			display: none;
		}
	}
</style>
