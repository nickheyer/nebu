import { create, clone, fromJson, toJson, type JsonObject } from '@bufbuild/protobuf';
import { timestampNow } from '@bufbuild/protobuf/wkt';
import { chat, deleteVideo, images, pollVideo, startVideo, videoContent, type ChatMessage, type ChatParams, type Dialect, type ModelEntry, type VideoJob } from '#lib/api/gateway.js';
import { date, num } from '#lib/format.js';
import { isCancel, reason, rpc } from '#lib/api/transport.js';
import { ChatFileSchema, ChatSettingsSchema, ChatTurnSchema, ConversationSchema, type ChatFile, type ChatSettings, type ChatTurn, type Conversation } from '#lib/proto/nebu/v1/chat_pb.js';
import { TraceToolCallSchema, type Trace, type TraceToolCall } from '#lib/proto/nebu/v1/gateway_pb.js';
import type { ToolServerStatus } from '#lib/proto/nebu/v1/tools_pb.js';
import type { Option } from '#lib/ui/fields/types.js';
import { typeOf } from '#lib/pages/chat/voice.svelte.js';
import { toast } from '#lib/shell/notify.svelte.js';
import { prefs } from '#lib/state/prefs.svelte.js';

export type Mode = 'text' | 'image' | 'video' | 'other';

// A tool call waiting for the person to run or skip it
export type PendingCall = { id: string; name: string; arguments: string; server?: ToolServerStatus; serverRef?: string };

// What a session does differently from the chat page's, every one unset there
export type ChatOptions = {
	// False for a conversation never saved through ChatService
	kept?: boolean;
	// True to seed new non-ghost conversations from browser-cached sidebar settings
	cacheSettings?: boolean;
	// Answers a call the page runs itself, nothing for one the daemon's tool servers run
	runs?: (call: PendingCall, signal?: AbortSignal) => Promise<{ text: string; failed: boolean } | undefined>;
	// Whether a call the model made runs without waiting for the person
	auto?: (call: PendingCall) => boolean;
	// The reasoning effort or explicit thinking toggle every request asks for, empty for the route's own default
	reasoning?: () => { effort?: string; thinking?: boolean };
	answered?: (turn: ChatTurn) => void;
};

export function defaultChatSettings(): ChatSettings {
	return create(ChatSettingsSchema, { dialect: 'openai', stream: true });
}

export function serializeChatSettings(s: ChatSettings): Record<string, unknown> {
	return toJson(ChatSettingsSchema, s, { alwaysEmitImplicit: true }) as Record<string, unknown>;
}

export function cachedChatSettings(): ChatSettings {
	const raw = prefs.readChatSettings();
	if (!raw) return defaultChatSettings();
	try {
		const s = fromJson(ChatSettingsSchema, raw as JsonObject, { ignoreUnknownFields: true });
		if (!s.dialect) s.dialect = 'openai';
		if (!('stream' in raw)) s.stream = true;
		return s;
	} catch {
		return defaultChatSettings();
	}
}

// Active ghost conversation kept strictly in JS heap RAM so navigating within the SPA preserves it while tab reload,
// New, or leaving ghost mode wipes it immediately and revokes all blob URLs.
type GhostMemory = {
	conversation: Conversation;
	model: string;
	files: Record<string, string>;
};

let ghostMemory: GhostMemory | null = null;

export function hasGhostMemory(): boolean {
	return ghostMemory !== null;
}

function revokeGhostMemory(keep?: Set<string>): void {
	if (!ghostMemory) return;
	for (const [id, url] of Object.entries(ghostMemory.files)) {
		if (keep?.has(id)) continue;
		if (url.startsWith('blob:')) URL.revokeObjectURL(url);
	}
	ghostMemory = null;
}

function dialectOf(s: string): Dialect {
	return s === 'anthropic' || s === 'ollama' ? s : 'openai';
}

function numOr(s: string): number | undefined {
	if (s === '') return undefined;
	const n = Number(s);
	return Number.isNaN(n) ? undefined : n;
}

// The settings of an image or a video a request carries, each only when it is set to a number above zero. One left
// unset is not sent, so the model makes it at its default
function set<K extends string>(settings: Record<K, number | undefined>): Partial<Record<K, number>> {
	const out: Partial<Record<K, number>> = {};
	for (const name in settings) {
		const n = settings[name];
		if (n !== undefined && Number.isFinite(n) && n > 0) out[name] = n;
	}
	return out;
}

// Reads a file as a data URL
function dataUrl(blob: Blob): Promise<string> {
	return new Promise((resolve, reject) => {
		const r = new FileReader();
		r.onload = () => resolve(String(r.result));
		r.onerror = () => reject(r.error);
		r.readAsDataURL(blob);
	});
}

function bytesOf(url: string): Uint8Array {
	const b64 = url.slice(url.indexOf(',') + 1);
	const bin = atob(b64);
	const out = new Uint8Array(bin.length);
	for (let i = 0; i < bin.length; i++) out[i] = bin.charCodeAt(i);
	return out;
}

function mediaTypeOfDataUrl(url: string, fallback = 'image/png'): string {
	const m = /^data:([^;,]+)/.exec(url);
	return m?.[1]?.trim() || fallback;
}

function extOfMediaType(mt: string): string {
	const sub = mt.toLowerCase().split(';')[0]?.split('/')[1] ?? 'png';
	if (sub === 'jpeg') return 'jpg';
	return sub.replace(/[^a-z0-9]/g, '') || 'png';
}

// Removes completed <think>...</think> blocks from prior assistant turns sent back in history when answer text remains
function historyText(text: string): string {
	const stripped = text.replace(/<think>[\s\S]*?<\/think>\s*/gi, '').trim();
	return stripped || text;
}

// One open conversation, its turns, the request in flight, and the files it shows
export class ChatSession {
	conversation = $state<Conversation>(create(ConversationSchema, { id: crypto.randomUUID(), settings: defaultChatSettings() }));
	model = $state('');
	ghost = $state(false);
	// Trace IDs collected outside saved turns (e.g. microphone dictation) for retroactive purge
	extraTraceIds = $state<string[]>([]);
	busy = $state(false);
	// Set while a saved conversation is being fetched
	opening = $state(false);
	pending = $state<PendingCall[]>([]);
	// Streamed text of the turn being written
	draft = $state('');
	draftTrace = $state('');
	// Tool calls the gateway ran for the turn being written, from the trace stream
	draftCalls = $state<TraceToolCall[]>([]);
	files = $state<Record<string, string>>({});
	videoProgress = $state<number | null>(null);
	#abort: AbortController | undefined;
	#saved = $state('');
	#options: ChatOptions;

	constructor(options: ChatOptions = {}) {
		this.#options = options;
		if (options.cacheSettings) {
			this.conversation = create(ConversationSchema, { id: crypto.randomUUID(), settings: cachedChatSettings() });
		}
	}

	get settings(): ChatSettings {
		return this.conversation.settings ?? (this.conversation.settings = defaultChatSettings());
	}

	get turns(): ChatTurn[] {
		return this.conversation.turns;
	}

	get isNew(): boolean {
		return this.#saved === '';
	}

	// The id the conversation was last saved under, empty until its first save
	get saved(): string {
		return this.#saved;
	}

	addExtraTrace(id: string): void {
		if (!id || this.ghost || this.extraTraceIds.includes(id)) return;
		this.extraTraceIds = [...this.extraTraceIds, id];
	}

	#setFile(id: string, url: string): void {
		const prev = this.files[id];
		if (prev && prev !== url && prev.startsWith('blob:')) URL.revokeObjectURL(prev);
		this.files[id] = url;
	}

	#revokeFiles(keep?: Set<string>): void {
		for (const [id, url] of Object.entries(this.files)) {
			if (keep?.has(id)) continue;
			if (url.startsWith('blob:')) URL.revokeObjectURL(url);
			delete this.files[id];
		}
	}

	#pruneFiles(turns: ChatTurn[]): void {
		const keep = new Set<string>();
		for (const t of turns) for (const f of [...t.images, ...t.media]) keep.add(f.id);
		this.#revokeFiles(keep);
	}

	syncGhost(): void {
		if (!this.ghost) return;
		ghostMemory = { conversation: this.conversation, model: this.model, files: { ...this.files } };
	}

	restoreGhost(): boolean {
		if (!ghostMemory) return false;
		this.stop();
		this.conversation = ghostMemory.conversation;
		this.model = ghostMemory.model;
		this.files = { ...ghostMemory.files };
		this.#saved = '';
		this.pending = [];
		this.extraTraceIds = [];
		this.#voiced.clear();
		this.ghost = true;
		return true;
	}

	dispose(): void {
		this.stop();
		if (this.ghost) {
			this.syncGhost();
			return;
		}
		this.#revokeFiles();
	}

	newConversation(): void {
		this.stop();
		this.#revokeFiles();
		const settings = this.#options.cacheSettings && !this.ghost ? cachedChatSettings() : clone(ChatSettingsSchema, this.settings);
		this.conversation = create(ConversationSchema, { id: crypto.randomUUID(), settings });
		this.#saved = '';
		this.pending = [];
		this.extraTraceIds = [];
		this.#voiced.clear();
		if (this.ghost) this.syncGhost();
	}

	// Wipes the current ghost transcript and its in-memory blobs while staying in ghost mode
	resetGhost(): void {
		this.stop();
		this.#revokeFiles();
		revokeGhostMemory();
		const settings = clone(ChatSettingsSchema, this.settings);
		this.conversation = create(ConversationSchema, { id: crypto.randomUUID(), settings });
		this.#saved = '';
		this.pending = [];
		this.extraTraceIds = [];
		this.#voiced.clear();
		this.ghost = true;
		this.syncGhost();
	}

	// Turns ghost mode on mid-session: materializes every turn file into RAM, deletes any persisted conversation,
	// chat files, and gateway traces on the server, and transitions the active thread into RAM-only ghost mode.
	async enterGhost(): Promise<{ evicted: boolean }> {
		if (this.ghost) return { evicted: false };
		this.stop();
		const loads: Promise<void>[] = [];
		for (const t of this.turns) {
			for (const f of [...t.images, ...t.media]) {
				if (!this.files[f.id] && !f.url) loads.push(this.loadFile(f));
			}
		}
		if (loads.length) await Promise.all(loads);

		let evicted = false;
		const savedId = this.#saved;
		const turnTraces = this.turns.map((t) => t.traceId).filter(Boolean);
		const extra = [...this.extraTraceIds];
		const fileIds = this.turns.flatMap((t) => [...t.images, ...t.media].map((f) => f.id)).filter(Boolean);

		if (savedId) {
			await rpc.chat.deleteConversation({ id: savedId, deleteTraces: true, extraTraceIds: extra });
			evicted = true;
		} else {
			const traceIds = [...new Set([...turnTraces, ...extra])];
			if (traceIds.length) {
				await rpc.chat.deleteChatTraces({ ids: traceIds });
				evicted = true;
			}
			if (fileIds.length) {
				await rpc.chat.deleteChatFiles({ ids: fileIds });
				evicted = true;
			}
		}

		this.#saved = '';
		this.conversation.id = crypto.randomUUID();
		this.conversation.title = '';
		for (const t of this.conversation.turns) t.traceId = '';
		this.extraTraceIds = [];
		this.#voiced.clear();
		this.ghost = true;
		this.syncGhost();
		return { evicted };
	}

	// Leaves ghost mode, wiping the in-memory transcript & blobs and starting a fresh conversation from cached settings.
	// Call prefs.setGhost(false) before calling this so cached settings are read cleanly.
	exitGhost(): void {
		this.stop();
		this.#revokeFiles();
		revokeGhostMemory();
		this.ghost = false;
		this.newConversation();
	}

	// Loads a saved conversation, the model staying on the current pick
	async open(id: string): Promise<void> {
		this.stop();
		if (this.ghost) {
			this.#revokeFiles();
			this.ghost = false;
		}
		revokeGhostMemory();
		this.opening = true;
		try {
			const res = await rpc.chat.getConversation({ id });
			if (!res.conversation) throw new Error(`conversation ${id} not found`);
			this.#revokeFiles();
			this.conversation = res.conversation;
			if (!this.conversation.settings) this.conversation.settings = defaultChatSettings();
			this.#saved = id;
			this.pending = [];
			this.extraTraceIds = [];
			this.#voiced.clear();
			for (const t of this.conversation.turns) for (const f of [...t.images, ...t.media]) void this.loadFile(f);
		} finally {
			this.opening = false;
		}
	}

	async loadFile(f: ChatFile): Promise<void> {
		if (this.files[f.id] || f.url) return;
		try {
			const res = await rpc.chat.getChatFile({ id: f.id });
			const blob = new Blob([new Uint8Array(res.data)], { type: f.mediaType });
			this.#setFile(f.id, f.mediaType.startsWith('video/') ? URL.createObjectURL(blob) : await dataUrl(blob));
		} catch (err) {
			toast.error(`${f.name || 'File'} failed to load`, reason(err));
		}
	}

	fileUrl(f: ChatFile): string {
		return f.url || this.files[f.id] || '';
	}

	async save(): Promise<void> {
		if (this.ghost || this.#options.kept === false || this.conversation.turns.length === 0) return;
		this.conversation.model = this.model;
		const res = await rpc.chat.putConversation({ conversation: this.conversation });
		if (res.conversation) {
			this.conversation.title = res.conversation.title;
			this.conversation.updatedAt = res.conversation.updatedAt;
			this.conversation.createdAt = res.conversation.createdAt;
			// A turn saved before turns had ids takes the one the daemon gave it
			for (const [i, t] of this.turns.entries()) if (!t.id) t.id = res.conversation.turns[i]?.id ?? '';
		}
		this.#saved = this.conversation.id;
	}

	// Takes the turns the daemon answers after changing them, an emptied conversation giving way to a new one
	#adopt(c: Conversation | undefined): boolean {
		this.pending = [];
		if (!c) {
			this.newConversation();
			return false;
		}
		this.#pruneFiles(c.turns);
		this.conversation.turns = c.turns;
		this.conversation.title = c.title;
		this.conversation.updatedAt = c.updatedAt;
		for (const t of c.turns) for (const f of [...t.images, ...t.media]) void this.loadFile(f);
		return true;
	}

	// Saves a conversation the daemon has not seen, so a turn of it can be named in a request
	async #known(): Promise<void> {
		if (this.isNew || this.turns.some((t) => !t.id)) await this.save();
	}

	// Removes one turn from the conversation and nothing else, answering whether the conversation is still there
	async deleteTurn(turn: ChatTurn, deleteTraces = false): Promise<boolean> {
		if (this.ghost) {
			const dropToolIds = new Set(turn.toolCalls.map((c) => c.id));
			const next = this.turns.filter((t) => t.id !== turn.id && !(t.role === 'tool' && dropToolIds.has(t.toolCallId)));
			this.#pruneFiles(next);
			this.conversation.turns = next;
			this.pending = [];
			this.syncGhost();
			return next.length > 0;
		}
		await this.#known();
		const res = await rpc.chat.deleteTurn({ id: this.conversation.id, turnId: turn.id, deleteTraces });
		return this.#adopt(res.conversation);
	}

	// Rewrites a turn in place, drops what followed it, and asks the model again when the turn is the person's
	async editTurn(turn: ChatTurn, text: string, servers: ToolServerStatus[], mode: Mode): Promise<void> {
		if (this.ghost) {
			const i = this.turns.findIndex((t) => t.id === turn.id);
			if (i < 0) return;
			const kept = this.turns.slice(0, i + 1);
			kept[i]!.text = text;
			this.#pruneFiles(kept);
			this.conversation.turns = kept;
			this.pending = [];
			this.syncGhost();
			if (turn.role === 'user') await this.#again(servers, mode);
			return;
		}
		await this.#known();
		const res = await rpc.chat.editTurn({ id: this.conversation.id, turnId: turn.id, text });
		if (this.#adopt(res.conversation) && turn.role === 'user') await this.#again(servers, mode);
	}

	// Asks the model again from a turn, its own answer rewritten or the answer to the person's turn
	async retryTurn(turn: ChatTurn, servers: ToolServerStatus[], mode: Mode): Promise<void> {
		if (this.ghost) {
			const i = this.turns.findIndex((t) => t.id === turn.id);
			if (i < 0) return;
			const kept = turn.role === 'user' ? this.turns.slice(0, i + 1) : this.turns.slice(0, i);
			this.#pruneFiles(kept);
			this.conversation.turns = kept;
			this.pending = [];
			this.syncGhost();
			if (kept.length > 0) await this.#again(servers, mode);
			return;
		}
		await this.#known();
		const res = await rpc.chat.retryTurn({ id: this.conversation.id, turnId: turn.id });
		if (this.#adopt(res.conversation)) await this.#again(servers, mode);
	}

	// Has the model answer the turns the conversation now ends on, in the way the route answers
	async #again(servers: ToolServerStatus[], mode: Mode): Promise<void> {
		if (mode !== 'image' && mode !== 'video') return this.answer(servers);
		const prompt = this.turns.findLast((t) => t.role === 'user');
		if (!prompt) throw new Error(`no earlier prompt is available to generate ${mode === 'image' ? 'an image' : 'a video'}`);
		if (mode === 'image') await this.makeImages(prompt.text, [], false);
		else await this.makeVideo(prompt.text, [], false);
	}

	// The items of a call that became turns, each by the turn it became
	#voiced = new Map<string, string>();

	// Shows the words of an answer being spoken in a call as the answer being written, nothing once it is said
	voicing(words?: string): void {
		this.busy = words !== undefined;
		this.draft = words ?? '';
	}

	// Adds a turn said in a call, which joins the conversation as a typed one does. An answer said again under the
	// same key, as when it is cut back to what was heard of it, takes its new words, and leaves when none were heard
	async said(role: 'user' | 'assistant', text: string, key = ''): Promise<void> {
		const id = key ? this.#voiced.get(key) : undefined;
		const known = id ? this.turns.find((t) => t.id === id) : undefined;
		if (known) {
			if (known.text === text) return;
			if (text) known.text = text;
			else this.conversation.turns = this.turns.filter((t) => t.id !== id);
		} else if (text) {
			const now = timestampNow();
			const turn = create(ChatTurnSchema, { id: crypto.randomUUID(), role, text, startedAt: now, finishedAt: now, dialect: 'openai' });
			if (key) this.#voiced.set(key, turn.id);
			this.conversation.turns = [...this.turns, turn];
		} else {
			return;
		}
		await this.#persist();
	}

	// Saves the conversation, a failure raising a toast
	async #persist(): Promise<void> {
		if (this.ghost) {
			this.syncGhost();
			return;
		}
		try {
			await this.save();
		} catch (err) {
			toast.error('Conversation failed to save', reason(err));
		}
	}

	stop(): void {
		this.#abort?.abort();
		this.#abort = undefined;
		this.busy = false;
	}

	// Ensures all image and audio attachments referenced by existing turns are loaded as data URLs before sending
	async #ensureTurnFiles(): Promise<void> {
		const jobs: Promise<void>[] = [];
		for (const t of this.turns) {
			for (const f of t.images) {
				if ((f.mediaType.startsWith('image/') || isAudio(f)) && !this.fileUrl(f)) {
					jobs.push(this.loadFile(f));
				}
			}
		}
		if (jobs.length) await Promise.all(jobs);
	}

	// The messages the gateway sees for the turns so far, calls no tool turn answers left out
	#messages(): ChatMessage[] {
		const answered = new Set(this.turns.filter((t) => t.role === 'tool').map((t) => t.toolCallId));
		return this.turns.map((t) => {
			const calls = t.toolCalls.filter((c) => answered.has(c.id));
			const images = t.images.filter((f) => f.mediaType.startsWith('image/')).map((f) => {
				const url = this.fileUrl(f);
				if (!url.startsWith('data:') && !url.startsWith('http://') && !url.startsWith('https://')) {
					throw new Error(`${f.name || 'An image'} has not loaded, so it cannot be sent`);
				}
				return url;
			});
			const audio = t.images.filter(isAudio).map((f) => {
				const url = this.fileUrl(f);
				if (!url.startsWith('data:')) throw new Error(`${f.name || 'A recording'} has not loaded, so it cannot be sent`);
				return url;
			});
			return {
				role: t.role as ChatMessage['role'],
				text: t.role === 'assistant' ? historyText(t.text) : t.text,
				images: images.length ? images : undefined,
				audio: audio.length ? audio : undefined,
				toolCalls: calls.length ? calls.map((c) => ({ id: c.id, name: c.name, arguments: c.arguments })) : undefined,
				toolCallId: t.toolCallId || undefined
			};
		});
	}

	// The request settings, the chosen servers' tools sent as the request's own when each call waits for approval
	#params(servers: ToolServerStatus[]): ChatParams {
		const s = this.settings;
		const approved = s.approveTools ? servers.filter((x) => s.toolServers.includes(x.ref || x.server?.name || '')).flatMap((x) => x.tools.filter((t) => s.mutatingTools || t.readOnly).map((t) => ({ name: t.name, description: t.description, schema: t.schema }))) : [];
		const r = this.#options.reasoning?.();
		return {
			model: this.model,
			dialect: this.carriesAudio ? 'openai' : dialectOf(s.dialect),
			system: s.system,
			stream: s.stream,
			temperature: numOr(s.temperature),
			topP: numOr(s.topP),
			topK: numOr(s.topK),
			maxTokens: numOr(s.maxTokens),
			stop: s.stop ? s.stop.split('\n').filter(Boolean) : [],
			seed: numOr(s.seed),
			tools: approved,
			toolServers: s.approveTools ? [] : s.toolServers,
			mutatingTools: s.mutatingTools,
			effort: r?.effort || undefined,
			thinking: r?.thinking,
			ghost: this.ghost || undefined
		};
	}

	get carriesAudio(): boolean {
		return this.turns.some((t) => t.images.some(isAudio));
	}

	// Appends a user turn with its images and asks the model for the answer
	async send(text: string, attachments: File[], servers: ToolServerStatus[]): Promise<void> {
		const turn = create(ChatTurnSchema, { id: crypto.randomUUID(), role: 'user', text, startedAt: timestampNow(), dialect: this.settings.dialect });
		await this.#keep(turn, attachments);
		this.conversation.turns = [...this.turns, turn];
		await this.answer(servers);
	}

	// Keeps the files a person attached to a turn with the conversation, each shown from what was attached
	async #keep(turn: ChatTurn, attachments: File[]): Promise<void> {
		for (const file of attachments) {
			const mediaType = typeOf(file) || 'image/png';
			if (this.ghost) {
				const f = create(ChatFileSchema, { id: crypto.randomUUID(), mediaType, sizeBytes: BigInt(file.size), name: file.name });
				turn.images.push(f);
				this.#setFile(f.id, mediaType.startsWith('video/') ? URL.createObjectURL(file) : await dataUrl(file));
				continue;
			}
			const stored = await rpc.chat.putChatFile({ file: create(ChatFileSchema, { id: crypto.randomUUID(), mediaType, sizeBytes: BigInt(file.size), name: file.name }), data: new Uint8Array(await file.arrayBuffer()) });
			if (!stored.file) continue;
			turn.images.push(stored.file);
			this.#setFile(stored.file.id, mediaType.startsWith('video/') ? URL.createObjectURL(file) : await dataUrl(file));
		}
	}

	// The turn a prompt goes in: a new one holding the files attached to it, or the one the conversation already ends
	// on. The session is busy from here on, and is not when the files could not be kept, which is thrown
	async #prompted(prompt: string, attachments: File[], fresh: boolean): Promise<ChatTurn | undefined> {
		this.busy = true;
		if (!fresh) return this.turns.findLast((t) => t.role === 'user');
		const turn = create(ChatTurnSchema, { id: crypto.randomUUID(), role: 'user', text: prompt, startedAt: timestampNow() });
		try {
			await this.#keep(turn, attachments);
		} catch (err) {
			this.busy = false;
			throw err;
		}
		this.conversation.turns = [...this.turns, turn];
		return turn;
	}

	// The files of a turn as the data URLs a model is given them to work from
	async #references(turn: ChatTurn | undefined): Promise<string[]> {
		const out: string[] = [];
		for (const f of turn?.images ?? []) {
			if (!this.files[f.id]) await this.loadFile(f);
			const url = this.files[f.id];
			if (!url) throw new Error(`${f.name || 'An attachment'} has not loaded, so it cannot be sent`);
			out.push(url.startsWith('data:') ? url : await dataUrl(new Blob([await (await fetch(url)).blob()], { type: f.mediaType })));
		}
		return out;
	}

	// Asks the model to continue from the turns so far, running tool rounds until it answers
	async answer(servers: ToolServerStatus[]): Promise<void> {
		const params = this.#params(servers);
		this.busy = true;
		this.draft = '';
		this.draftTrace = '';
		this.draftCalls = [];
		this.pending = [];
		const abort = new AbortController();
		this.#abort = abort;
		const assistant = create(ChatTurnSchema, { id: crypto.randomUUID(), role: 'assistant', startedAt: timestampNow(), dialect: params.dialect });
		const conv = this.conversation;
		// Set once the answer has joined the turns, nothing that fails after it being a failure of the answer
		let joined = false;
		try {
			await this.#ensureTurnFiles();
			const calls: PendingCall[] = [];
			let thinking = false;
			for await (const ev of chat(params, this.#messages(), this.settings.approveTools, abort.signal)) {
				switch (ev.type) {
					case 'trace':
						if (!this.ghost) {
							assistant.traceId = ev.id;
							this.draftTrace = ev.id;
						}
						break;
					case 'reasoning':
						if (!assistant.firstTokenAt) assistant.firstTokenAt = timestampNow();
						if (!thinking) {
							this.draft += '<think>\n';
							thinking = true;
						}
						this.draft += ev.text;
						break;
					case 'text':
						if (!assistant.firstTokenAt) assistant.firstTokenAt = timestampNow();
						if (thinking) {
							this.draft += '\n</think>\n\n';
							thinking = false;
						}
						this.draft += ev.text;
						break;
					case 'tool_call': {
						if (thinking) {
							this.draft += '\n</think>';
							thinking = false;
						}
						const def = this.#serverOf(ev.name, servers);
						const serverRef = def ? def.ref || def.server?.name || '' : '';
						calls.push({ id: ev.id, name: ev.name, arguments: ev.arguments, server: def, serverRef });
						assistant.toolCalls.push(create(TraceToolCallSchema, { id: ev.id, name: ev.name, arguments: ev.arguments, server: serverRef }));
						break;
					}
					case 'usage':
						if (ev.prompt) assistant.promptTokens = ev.prompt;
						if (ev.completion) assistant.completionTokens = ev.completion;
						break;
					case 'stop':
						assistant.stop = ev.reason;
						break;
				}
			}
			if (thinking) this.draft += '\n</think>';
			assistant.text = this.draft;
			assistant.finishedAt = timestampNow();
			this.#takeRan(assistant);
			this.conversation.turns = [...this.turns, assistant];
			joined = true;
			this.draft = '';
			await this.#persist();
			if (assistant.text && this.conversation === conv) this.#options.answered?.(assistant);
			if (calls.length) this.pending = calls;
			for (const call of calls) {
				if (abort.signal.aborted) break;
				if (this.#options.auto?.(call)) await this.runCall(call, servers, abort.signal);
			}
		} catch (err) {
			if (joined) throw err;
			if (this.conversation !== conv) {
				this.draft = '';
				this.draftCalls = [];
				return;
			}
			assistant.text = this.draft;
			assistant.finishedAt = timestampNow();
			this.#takeRan(assistant);
			if (isCancel(err) || abort.signal.aborted) {
				assistant.stop = 'cancelled';
				if (this.draft || assistant.toolCalls.length) this.conversation.turns = [...this.turns, assistant];
			} else {
				assistant.error = reason(err);
				this.conversation.turns = [...this.turns, assistant];
			}
			this.draft = '';
			await this.#persist();
		} finally {
			if (this.#abort === abort) {
				this.#abort = undefined;
				this.busy = false;
			}
		}
	}

	// Moves the calls the gateway ran for the turn being written onto the finished turn
	#takeRan(turn: ChatTurn): void {
		merge(turn, this.draftCalls);
		this.draftCalls = [];
	}

	// Shows the calls the gateway ran for a request on the turn being written or the turn it produced
	observe(trace: Trace): void {
		if (this.ghost) return;
		const ran = trace.toolCalls.filter((c) => c.server);
		if (ran.length === 0) return;
		if (this.busy && trace.id === this.draftTrace) {
			this.draftCalls = ran;
			return;
		}
		const turn = this.turns.find((t) => t.role === 'assistant' && t.traceId === trace.id);
		if (turn && merge(turn, ran)) void this.#persist();
	}

	#serverOf(tool: string, servers: ToolServerStatus[]): ToolServerStatus | undefined {
		return servers.find((s) => s.tools.some((t) => t.name === tool));
	}

	// Runs an approved call through the page or the daemon, appends its tool turn, and continues once every call is settled, a stopped call left waiting
	async runCall(call: PendingCall, servers: ToolServerStatus[], signal?: AbortSignal): Promise<void> {
		let text = '';
		let failed = false;
		let took = 0;
		const started = Date.now();
		try {
			const own = await this.#options.runs?.(call, signal);
			if (own) {
				text = own.text;
				failed = own.failed;
				took = Date.now() - started;
			} else {
				const res = await rpc.tools.callTool(
					{ name: call.name, arguments: call.arguments, nodeId: call.server?.nodeId ?? '' },
					{ signal, headers: this.ghost ? { 'X-Nebu-Ghost': '1' } : undefined }
				);
				text = res.parts.map((p) => (p.type === 'image' ? `[image ${p.mediaType}]` : p.text)).join('\n');
				failed = res.failed;
				took = res.tookMs;
			}
		} catch (err) {
			if (signal?.aborted) return;
			text = reason(err);
			failed = true;
			took = Date.now() - started;
		}
		await this.settle(call, text, failed, servers, took);
	}

	// Records a call's answer as a tool turn and continues once every pending call is settled
	async settle(call: PendingCall, text: string, failed: boolean, servers: ToolServerStatus[], took = 0): Promise<void> {
		const record = this.turns.findLast((t) => t.role === 'assistant')?.toolCalls.find((c) => c.id === call.id);
		if (record) {
			record.result = text;
			record.failed = failed;
			record.tookMs = took;
		}
		this.conversation.turns = [...this.turns, create(ChatTurnSchema, { id: crypto.randomUUID(), role: 'tool', text, toolCallId: call.id, startedAt: timestampNow(), finishedAt: timestampNow() })];
		this.pending = this.pending.filter((c) => c.id !== call.id);
		if (this.pending.length === 0) await this.answer(servers);
	}

	async skipCall(call: PendingCall, servers: ToolServerStatus[]): Promise<void> {
		await this.settle(call, 'skipped', true, servers);
	}

	// Makes images for a prompt from the files attached to it, the prompt added as a new user turn unless the conversation already ends on it
	async makeImages(prompt: string, attachments: File[] = [], fresh = true): Promise<void> {
		const asked = await this.#prompted(prompt, attachments, fresh);
		const abort = new AbortController();
		this.#abort = abort;
		const assistant = create(ChatTurnSchema, { id: crypto.randomUUID(), role: 'assistant', startedAt: timestampNow() });
		const conv = this.conversation;
		try {
			const { width, height, steps, count } = this.settings.image ?? {};
			const res = await images({ model: this.model, prompt, ...set({ width, height, steps, count }), references: await this.#references(asked), ghost: this.ghost || undefined }, abort.signal);
			assistant.traceId = this.ghost ? '' : res.trace;
			for (const [i, url] of res.urls.entries()) {
				const mediaType = mediaTypeOfDataUrl(url, 'image/png');
				if (this.ghost) {
					const f = create(ChatFileSchema, { id: crypto.randomUUID(), mediaType, name: `image-${i + 1}.${extOfMediaType(mediaType)}` });
					assistant.media.push(f);
					this.#setFile(f.id, url);
					continue;
				}
				const stored = await rpc.chat.putChatFile({ file: create(ChatFileSchema, { id: crypto.randomUUID(), mediaType, name: `image-${i + 1}.${extOfMediaType(mediaType)}` }), data: bytesOf(url) });
				if (stored.file) {
					assistant.media.push(stored.file);
					this.#setFile(stored.file.id, url);
				}
			}
			assistant.stop = 'stop';
		} catch (err) {
			if (isCancel(err) || abort.signal.aborted) assistant.stop = 'cancelled';
			else assistant.error = reason(err);
		} finally {
			assistant.finishedAt = timestampNow();
			if (this.conversation === conv) {
				this.conversation.turns = [...this.turns, assistant];
				await this.#persist();
			}
			if (this.#abort === abort) {
				this.#abort = undefined;
				this.busy = false;
			}
		}
	}

	// Makes a video for a prompt from the pictures, videos and sound attached to it, the prompt added as a new user turn
	// unless the conversation already ends on it
	async makeVideo(prompt: string, attachments: File[] = [], fresh = true): Promise<void> {
		const asked = await this.#prompted(prompt, attachments, fresh);
		this.videoProgress = 0;
		const abort = new AbortController();
		this.#abort = abort;
		const assistant = create(ChatTurnSchema, { id: crypto.randomUUID(), role: 'assistant', startedAt: timestampNow() });
		const conv = this.conversation;
		// The job once the gateway has taken it, so one the person stops is stopped there too
		let job: VideoJob | undefined;
		try {
			const { width, height, seconds, fps, steps } = this.settings.video ?? {};
			const ghost = this.ghost;
			job = await startVideo({ model: this.model, prompt, ...set({ width, height, seconds, fps, steps }), references: await this.#references(asked), ghost: ghost || undefined }, abort.signal);
			assistant.traceId = ghost ? '' : (job.trace ?? '');
			while (job.status !== 'completed' && job.status !== 'failed') {
				await new Promise((r) => setTimeout(r, 1500));
				if (abort.signal.aborted) throw new DOMException('aborted', 'AbortError');
				job = await pollVideo(job.id, abort.signal, ghost);
				this.videoProgress = job.progress ?? null;
			}
			if (job.status === 'failed') throw new Error(job.error?.message ?? 'video failed');
			if (ghost) {
				const blob = await videoContent(job.id, abort.signal, true);
				void deleteVideo(job.id, true).catch(() => undefined);
				const f = create(ChatFileSchema, { id: crypto.randomUUID(), mediaType: job.mime_type || 'video/webm', sizeBytes: BigInt(blob.size), name: `${job.id}.${job.output_format ?? 'webm'}` });
				assistant.media.push(f);
				this.#setFile(f.id, URL.createObjectURL(blob));
			} else {
				// The gateway holds the finished video, and the conversation takes it from there. Sent back up from here it
				// would be tens of megabytes through whatever proxy is in front of nebu, which gives an upload a minute
				const stored = await rpc.chat.putChatFile({ file: create(ChatFileSchema, { id: crypto.randomUUID(), mediaType: job.mime_type || 'video/webm', name: `${job.id}.${job.output_format ?? 'webm'}` }), video: job.id });
				if (stored.file) {
					assistant.media.push(stored.file);
					// Kept, so a download that fails here costs nothing: the video loads from the conversation instead
					try {
						this.#setFile(stored.file.id, URL.createObjectURL(await videoContent(job.id, abort.signal)));
					} catch {
						void this.loadFile(stored.file);
					}
					// The conversation keeps the video now, so the gateway need not hold its copy
					void deleteVideo(job.id).catch(() => undefined);
				}
			}
			assistant.stop = 'stop';
		} catch (err) {
			if (isCancel(err) || abort.signal.aborted) {
				assistant.stop = 'cancelled';
				if (job) void deleteVideo(job.id, this.ghost).catch(() => undefined);
			} else assistant.error = reason(err);
		} finally {
			assistant.finishedAt = timestampNow();
			this.videoProgress = null;
			if (this.conversation === conv) {
				this.conversation.turns = [...this.turns, assistant];
				await this.#persist();
			}
			if (this.#abort === abort) {
				this.#abort = undefined;
				this.busy = false;
			}
		}
	}
}

// Adds or refreshes calls on a turn by id, answering whether anything changed
function merge(turn: ChatTurn, calls: TraceToolCall[]): boolean {
	let changed = false;
	for (const c of calls) {
		const have = turn.toolCalls.find((x) => x.id === c.id);
		if (!have) {
			turn.toolCalls.push(create(TraceToolCallSchema, c));
			changed = true;
		} else if (have.result !== c.result || have.failed !== c.failed || have.tookMs !== c.tookMs) {
			have.result = c.result;
			have.failed = c.failed;
			have.tookMs = c.tookMs;
			changed = true;
		}
	}
	return changed;
}

function isAudio(f: ChatFile): boolean {
	return f.mediaType.startsWith('audio/');
}

// Whether a gateway model chats, makes images, or makes videos. Omni models with completion stay text-capable.
export function modelMode(m: ModelEntry | undefined): Mode {
	if (!m) return 'text';
	if (m.capabilities.includes('completion')) return 'text';
	if (m.capabilities.includes('videos')) return 'video';
	if (m.capabilities.includes('images')) return 'image';
	return 'other';
}

export function takesImages(m: ModelEntry | undefined): boolean {
	return (m?.inventory.modalities ?? []).includes('image') && modelMode(m) === 'text';
}

export function takesAudio(m: ModelEntry | undefined): boolean {
	return (m?.inventory.modalities ?? []).includes('audio') && modelMode(m) === 'text';
}

// What a model that makes images or videos takes to work from beside a prompt, as its runtime said of itself
export function takesReferences(m: ModelEntry | undefined): { image: boolean; audio: boolean; video: boolean } {
	const mode = modelMode(m);
	const kinds = (mode === 'video' ? m?.references?.videos : mode === 'image' ? m?.references?.images : undefined) ?? [];
	return { image: kinds.includes('image'), audio: kinds.includes('audio'), video: kinds.includes('video') };
}

export function voiceOnly(m: ModelEntry): boolean {
	return modelMode(m) === 'other' && (m.capabilities.includes('speech') || m.capabilities.includes('transcription'));
}

// Ready routes holding every typed word, text routes first, context and quantization in each tooltip
export function modelOptions(models: ModelEntry[], query: string): Option<string>[] {
	const words = query.toLowerCase().split(/\s+/).filter(Boolean);
	const ready = models.filter((m) => m.ready && !voiceOnly(m) && words.every((w) => m.id.toLowerCase().includes(w)));
	const rank = (m: ModelEntry) => (modelMode(m) === 'text' ? 0 : 1);
	return [...ready]
		.sort((a, b) => rank(a) - rank(b) || a.id.localeCompare(b.id))
		.map((m) => {
			const inv = m.inventory;
			const facts = [inv.context_length ? `${num(inv.context_length)} context` : '', inv.quantization, modelMode(m) === 'text' ? '' : modelMode(m)].filter(Boolean);
			return { value: m.id, label: m.id, tip: facts.join('\n') || undefined };
		});
}

export type DayGroup = { label: string; items: Conversation[] };

// Conversations in their listed order under Today, Yesterday, or their date
export function byDay(list: Conversation[], now = new Date()): DayGroup[] {
	const today = now.toDateString();
	const yesterday = new Date(now.getTime() - 86_400_000).toDateString();
	const groups: DayGroup[] = [];
	for (const c of list) {
		const d = date(c.updatedAt) ?? date(c.createdAt);
		const day = d?.toDateString() ?? '';
		const label = !d ? 'Undated' : day === today ? 'Today' : day === yesterday ? 'Yesterday' : d.toLocaleDateString(undefined, { weekday: 'short', day: 'numeric', month: 'short', year: d.getFullYear() === now.getFullYear() ? undefined : 'numeric' });
		const last = groups[groups.length - 1];
		if (last?.label === label) last.items.push(c);
		else groups.push({ label, items: [c] });
	}
	return groups;
}

// Opens the browser's file chooser for images and answers the files picked
export function chooseFiles(accept: string): Promise<File[]> {
	return new Promise((resolve) => {
		const chooser = document.createElement('input');
		chooser.type = 'file';
		chooser.accept = accept;
		chooser.multiple = true;
		chooser.addEventListener('change', () => resolve(Array.from(chooser.files ?? [])));
		chooser.addEventListener('cancel', () => resolve([]));
		chooser.click();
	});
}
