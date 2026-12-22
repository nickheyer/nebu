import { clone } from '@bufbuild/protobuf';
import { Code } from '@connectrpc/connect';
import { untrack } from 'svelte';
import { page } from '$app/state';
import { listModels, type ModelEntry } from '#lib/api/gateway.js';
import { isCancel, isCode, reason, rpc } from '#lib/api/transport.js';
import { session as account } from '#lib/auth/session.svelte.js';
import { date, enumLabel, plural } from '#lib/format.js';
import { live } from '#lib/live/events.svelte.js';
import { modelMode } from '#lib/pages/chat/chat.svelte.js';
import { reasoningRequest } from '#lib/pages/chat/effort.svelte.js';
import type { ChatTurn } from '#lib/proto/nebu/v1/chat_pb.js';
import { EventKind } from '#lib/proto/nebu/v1/event_pb.js';
import { RouteState } from '#lib/proto/nebu/v1/gateway_pb.js';
import { InstanceState, InstanceStateSchema } from '#lib/proto/nebu/v1/instance_pb.js';
import { MorpheusSessionSchema, MorpheusSessionState, type MorpheusPendingCall, type MorpheusSession } from '#lib/proto/nebu/v1/morpheus_pb.js';
import { SlotStateSchema } from '#lib/proto/nebu/v1/slot_pb.js';
import { TaskState } from '#lib/proto/nebu/v1/task_pb.js';
import { chrome } from '#lib/shell/chrome.svelte.js';
import { pageOf } from '#lib/shell/nav.js';
import { prefs } from '#lib/state/prefs.svelte.js';

// Names of one kind the context lists at most
const most = 20;

// The asks offered on an empty thread, by the route of the open page
const asks: Record<string, string[]> = {
	'/discover/[source]/[repo]': ['Set up this model', 'Which weights fit this host?'],
	'/models/[source]/[repo]/[[group]]': ['Run this with the best settings'],
	'/runtimes/[[id]]/[[tab]]': ['Install the right build for this host']
};

export const span = { min: 320, base: 400, page: 640 };

export function isLiveState(s: MorpheusSessionState): boolean {
	return (
		s === MorpheusSessionState.IDLE ||
		s === MorpheusSessionState.RUNNING ||
		s === MorpheusSessionState.WAITING_APPROVAL ||
		s === MorpheusSessionState.WAITING_TASK
	);
}

function sleep(ms: number, signal: AbortSignal): Promise<void> {
	return new Promise((resolve) => {
		const timer = setTimeout(resolve, ms);
		signal.addEventListener(
			'abort',
			() => {
				clearTimeout(timer);
				resolve();
			},
			{ once: true }
		);
	});
}

function hasOpenThink(text: string): boolean {
	const lower = text.toLowerCase();
	const openAt = lower.lastIndexOf('<think>');
	if (openAt < 0) return false;
	return lower.lastIndexOf('</think>') < openAt;
}

function activityMs(s: MorpheusSession): number {
	return (date(s.lastActivityAt) ?? date(s.updatedAt) ?? date(s.createdAt))?.getTime() ?? 0;
}

// Active Morpheus session state synced from the daemon
let sessionId = $state('');
let session = $state<MorpheusSession | undefined>(undefined);
let title = $state('');
let turns = $state<ChatTurn[]>([]);
let draft = $state('');
let pending = $state<MorpheusPendingCall[]>([]);
let followingTaskIds = $state<string[]>([]);
let state = $state<MorpheusSessionState>(MorpheusSessionState.UNSPECIFIED);
let idleExpiresAt = $state<Date | undefined>(undefined);
let idleTimeoutSeconds = $state(0);
let sessionError = $state('');
let opening = $state(false);
let openError = $state('');
let sending = $state(false);
let historyOpen = $state(false);

// Gateway model state
let model = $state('');
let models = $state<ModelEntry[]>([]);
let modelsLoaded = $state(false);
let modelsError = $state('');
let modelsPromise: Promise<void> | undefined;
let routeSubscribed = false;

// Composer text preserved across panel open/close
let text = $state('');

// Watch stream coordination
let watchAbort: AbortController | undefined;
let watchingId = $state('');
let watchGen = 0;
let watchEvents = 0;
let openGen = 0;

// Signed-in owner subject last seen, undefined until auth first settles
let owner: string | undefined;
let seenSnapshot = 0;

// The chosen route as the gateway lists it, with the reasoning effort levels its model takes
function entry(): ModelEntry | undefined {
	return models.find((m) => m.id === model);
}

// Where the open page sits and its title, as the top bar reads them
function looking(): string {
	const head = chrome.header;
	const from = head?.back?.label ?? pageOf(page.url.pathname)?.label ?? '';
	return [from, head?.title === from ? '' : head?.title].filter(Boolean).join(' / ');
}

function line(label: string, names: string[]): string {
	return names.length ? `${label}: ${names.slice(0, most).join(', ')}` : '';
}

// The open page and the state of the daemon as the shell holds them, names and states only
function context(): string {
	const head = chrome.header;
	const tab = head?.tabs?.find((t) => t.id === head.active)?.label;
	const params = Object.entries(page.params)
		.filter(([, v]) => v)
		.map(([k, v]) => `${k}=${v}`)
		.join(' ');
	const host = live.settings?.hostLabel || live.host?.hostname || '';
	const lines = [
		`Page: ${looking()}${tab ? `, tab ${tab}` : ''}`,
		`Address: ${page.url.pathname}${page.url.search}`,
		`Route: ${page.route.id ?? ''}${params ? `  ${params}` : ''}`,
		`Signed in as ${[account.displayName, account.role].filter(Boolean).join(', ')}`,
		host ? `Host: ${host}${live.inMesh ? `, mesh of ${plural(live.nodes.size, 'node')}` : ''}` : '',
		line('Instances', [...live.instances.values()].filter((i) => i.state !== InstanceState.STOPPED).map((i) => `${i.name} ${enumLabel(InstanceStateSchema, i.state)}`)),
		line('Slots', [...live.slots.values()].map((s) => `${s.name} ${enumLabel(SlotStateSchema, s.state)}`)),
		line('Routes ready', [...live.routes.values()].filter((r) => r.status?.state === RouteState.READY).map((r) => r.name)),
		line('Tasks running', live.activeTasks.map((t) => t.title))
	];
	return lines.filter(Boolean).join('\n');
}

// Lists the gateway's routes, keeping the current or remembered text route while ready and taking the first ready one otherwise
async function loadModels(): Promise<void> {
	try {
		models = await listModels();
		modelsError = '';
		const ready = models.filter((m) => m.ready && modelMode(m) === 'text');
		if (!ready.some((m) => m.id === model)) {
			model = (ready.find((m) => m.id === prefs.morpheusModel) ?? ready[0])?.id ?? '';
		}
	} catch (err) {
		modelsError = reason(err);
	} finally {
		modelsLoaded = true;
	}
}

function applySession(s: MorpheusSession, adoptModel = false): void {
	const same = s.id === sessionId;
	const prevTurnCount = turns.length;
	const prevState = state;
	const nextTurns = s.turns.length > 0 || s.turnCount === 0 || !same ? s.turns : turns;

	session = s;
	sessionId = s.id;
	title = s.title;
	turns = nextTurns;
	pending = s.pendingCalls;
	followingTaskIds = s.followingTaskIds;
	state = s.state;
	idleExpiresAt = date(s.idleExpiresAt);
	idleTimeoutSeconds = s.idleTimeoutSeconds;
	sessionError = s.error;
	openError = '';

	if (s.state !== MorpheusSessionState.RUNNING) {
		draft = s.draftText;
	} else if (s.draftText !== '' || !same || prevState !== MorpheusSessionState.RUNNING || nextTurns.length !== prevTurnCount) {
		draft = s.draftText;
	}

	if (adoptModel && s.model) {
		const ready = models.filter((m) => m.ready && modelMode(m) === 'text');
		if (!modelsLoaded || ready.some((m) => m.id === s.model)) {
			model = s.model;
		}
	}
}

function markClosed(): void {
	state = MorpheusSessionState.CLOSED;
	idleExpiresAt = undefined;
	pending = [];
	draft = '';
	followingTaskIds = [];
	if (session) {
		const copy = clone(MorpheusSessionSchema, session);
		copy.state = MorpheusSessionState.CLOSED;
		copy.idleExpiresAt = undefined;
		copy.pendingCalls = [];
		copy.pendingCount = 0;
		copy.draftText = '';
		copy.followingTaskIds = [];
		session = copy;
	}
}

function detachWatch(): void {
	watchGen++;
	watchAbort?.abort();
	watchAbort = undefined;
	watchingId = '';
}

function resetActive(clearPref: boolean): void {
	openGen++;
	detachWatch();
	sessionId = '';
	session = undefined;
	title = '';
	turns = [];
	draft = '';
	pending = [];
	followingTaskIds = [];
	state = MorpheusSessionState.UNSPECIFIED;
	idleExpiresAt = undefined;
	idleTimeoutSeconds = 0;
	sessionError = '';
	openError = '';
	opening = false;
	if (clearPref) prefs.morpheusSessionId = '';
}

function attachWatch(id: string): void {
	if (!id) {
		detachWatch();
		return;
	}
	detachWatch();
	const gen = watchGen;
	const abort = new AbortController();
	watchAbort = abort;
	watchingId = id;
	void runWatch(id, gen, abort.signal);
}

async function runWatch(id: string, gen: number, signal: AbortSignal): Promise<void> {
	let delay = 1000;
	while (!signal.aborted && gen === watchGen && sessionId === id) {
		try {
			for await (const res of rpc.morpheus.watchMorpheusSession({ id }, { signal })) {
				if (signal.aborted || gen !== watchGen || sessionId !== id) return;
				delay = 1000;
				watchEvents++;
				const ev = res.event;
				if (!ev) continue;
				if (ev.session) applySession(ev.session);
				if (ev.reasoningDelta) {
					if (!hasOpenThink(draft)) draft += '<think>\n';
					draft += ev.reasoningDelta;
				}
				if (ev.draftDelta) {
					if (hasOpenThink(draft)) draft += '\n</think>\n\n';
					draft += ev.draftDelta;
				}
				if (ev.closed) {
					markClosed();
					if (gen === watchGen) {
						watchAbort = undefined;
						watchingId = '';
					}
					return;
				}
			}
			if (signal.aborted || gen !== watchGen || sessionId !== id) return;
			if (!isLiveState(state)) {
				watchAbort = undefined;
				watchingId = '';
				return;
			}
		} catch (err) {
			if (signal.aborted || isCancel(err) || gen !== watchGen || sessionId !== id) return;
			if (isCode(err, Code.NotFound)) {
				try {
					const got = await rpc.morpheus.getMorpheusSession({ id }, { signal });
					if (signal.aborted || gen !== watchGen || sessionId !== id) return;
					if (got.session) {
						applySession(got.session);
						if (!isLiveState(got.session.state)) {
							watchAbort = undefined;
							watchingId = '';
							return;
						}
					} else {
						resetActive(true);
						return;
					}
				} catch (getErr) {
					if (signal.aborted || isCancel(getErr) || gen !== watchGen) return;
					if (isCode(getErr, Code.NotFound) || isCode(getErr, Code.PermissionDenied)) {
						resetActive(true);
						return;
					}
				}
			}
		}
		await sleep(delay, signal);
		delay = Math.min(delay * 2, 15_000);
	}
}

async function openSessionInternal(id: string, silentNotFound = false): Promise<void> {
	if (!id) {
		resetActive(true);
		return;
	}
	const gen = ++openGen;
	detachWatch();
	opening = true;
	openError = '';
	try {
		const res = await rpc.morpheus.getMorpheusSession({ id });
		if (gen !== openGen) return;
		if (!res.session) {
			if (prefs.morpheusSessionId === id) prefs.morpheusSessionId = '';
			resetActive(false);
			if (!silentNotFound) throw new Error(`session ${id} not found`);
			return;
		}
		applySession(res.session, true);
		prefs.morpheusSessionId = res.session.id;
		if (isLiveState(res.session.state)) {
			attachWatch(res.session.id);
		}
	} catch (err) {
		if (gen !== openGen) return;
		if (isCode(err, Code.NotFound) || isCode(err, Code.PermissionDenied)) {
			if (prefs.morpheusSessionId === id) prefs.morpheusSessionId = '';
			resetActive(false);
			if (silentNotFound) return;
		}
		openError = reason(err);
		if (!silentNotFound) throw err;
	} finally {
		if (gen === openGen) opening = false;
	}
}

async function refreshCurrent(id: string): Promise<void> {
	try {
		const res = await rpc.morpheus.getMorpheusSession({ id });
		if (sessionId !== id) return;
		if (!res.session) {
			resetActive(true);
			return;
		}
		applySession(res.session);
		if (isLiveState(res.session.state)) {
			attachWatch(res.session.id);
		} else {
			detachWatch();
		}
	} catch (err) {
		if (sessionId !== id) return;
		if (isCode(err, Code.NotFound) || isCode(err, Code.PermissionDenied)) {
			resetActive(true);
		}
	}
}

const liveSessions = $derived.by<MorpheusSession[]>(() => {
	const items: MorpheusSession[] = [];
	let sawCurrent = false;
	for (const s of live.morpheusSessions.values()) {
		if (!isLiveState(s.state)) continue;
		if (s.id === sessionId) sawCurrent = true;
		items.push(s);
	}
	if (!sawCurrent && session && isLiveState(state)) {
		items.push(session);
	}
	items.sort((a, b) => activityMs(b) - activityMs(a) || b.id.localeCompare(a.id));
	return items;
});

const totalWaiting = $derived.by(() => {
	let count = 0;
	let sawCurrent = false;
	for (const s of live.morpheusSessions.values()) {
		if (!isLiveState(s.state)) continue;
		if (s.id === sessionId) {
			sawCurrent = true;
			count += watchingId === sessionId ? pending.length : s.pendingCount || s.pendingCalls.length;
		} else {
			count += s.pendingCount || s.pendingCalls.length;
		}
	}
	if (!sawCurrent && sessionId && isLiveState(state)) {
		count += pending.length;
	}
	return count;
});

const anyRunning = $derived.by(() => {
	if (sending) return true;
	if (sessionId && (state === MorpheusSessionState.RUNNING || state === MorpheusSessionState.WAITING_TASK)) return true;
	for (const s of live.morpheusSessions.values()) {
		if (s.id === sessionId && watchingId === sessionId) continue;
		if (s.state === MorpheusSessionState.RUNNING || s.state === MorpheusSessionState.WAITING_TASK) return true;
	}
	return false;
});

$effect.root(() => {
	// Resumes the saved session on sign-in, and clears active state on sign-out or account switch
	$effect(() => {
		if (!account.ready) return;
		const signedIn = account.signedIn && account.reads;
		const subject = account.user?.subject ?? '';
		untrack(() => {
			if (!signedIn) {
				if (owner !== undefined) {
					owner = undefined;
					resetActive(true);
				}
				return;
			}
			if (owner === undefined) {
				owner = subject;
				if (prefs.morpheusSessionId && !sessionId && !opening) {
					void openSessionInternal(prefs.morpheusSessionId, true);
				}
				return;
			}
			if (subject !== owner) {
				owner = subject;
				resetActive(true);
			}
		});
	});

	// Reconnects live watch and refreshes models after the daemon event stream reconnects
	$effect(() => {
		const v = live.snapshotVersion;
		if (v <= 0 || v === seenSnapshot) return;
		const reconnect = seenSnapshot > 0;
		seenSnapshot = v;
		untrack(() => {
			if (reconnect && modelsLoaded) void loadModels();
			if (reconnect && sessionId) {
				void refreshCurrent(sessionId);
			} else if (!sessionId && prefs.morpheusSessionId && account.ready && account.signedIn && account.reads && !opening) {
				void openSessionInternal(prefs.morpheusSessionId, true);
			}
		});
	});

	// Attaches live watch if the currently viewed session becomes live (for example from another tab)
	$effect(() => {
		const id = sessionId;
		const liveEntry = id ? live.morpheusSessions.get(id) : undefined;
		if (!id || !liveEntry || !isLiveState(liveEntry.state)) return;
		untrack(() => {
			if (!opening && watchingId !== id) {
				attachWatch(id);
			}
		});
	});
});

// The assistant in the shell: daemon-backed sessions, live stream state, and composer state
export const morpheus = {
	get sessionId(): string {
		return sessionId;
	},
	get session(): MorpheusSession | undefined {
		return session;
	},
	get title(): string {
		return title;
	},
	get turns(): ChatTurn[] {
		return turns;
	},
	get draft(): string {
		return draft;
	},
	get busy(): boolean {
		return state === MorpheusSessionState.RUNNING || sending;
	},
	get opening(): boolean {
		return opening;
	},
	get openError(): string {
		return openError;
	},
	get error(): string {
		return sessionError;
	},
	get pending(): MorpheusPendingCall[] {
		return pending;
	},
	get followingTaskIds(): string[] {
		return followingTaskIds;
	},
	get state(): MorpheusSessionState {
		return state;
	},
	get idleExpiresAt(): Date | undefined {
		return idleExpiresAt;
	},
	get idleTimeoutSeconds(): number {
		return idleTimeoutSeconds;
	},
	get model(): string {
		return model;
	},
	get models(): ModelEntry[] {
		return models;
	},
	get modelsLoaded(): boolean {
		return modelsLoaded;
	},
	get modelsError(): string {
		return modelsError;
	},
	get entry(): ModelEntry | undefined {
		return entry();
	},
	// Whether the open page is one Morpheus is offered on
	get here(): boolean {
		return pageOf(page.url.pathname)?.morpheus === true;
	},
	get open(): boolean {
		return prefs.morpheusOpen;
	},
	set open(on: boolean) {
		prefs.morpheusOpen = on;
	},
	get width(): number {
		return prefs.morpheusWidth || span.base;
	},
	set width(px: number) {
		prefs.morpheusWidth = Math.round(px);
	},
	get text(): string {
		return text;
	},
	set text(value: string) {
		text = value;
	},
	get historyOpen(): boolean {
		return historyOpen;
	},
	set historyOpen(on: boolean) {
		historyOpen = on;
	},
	get looking(): string {
		return looking();
	},
	// The asks for the open page, the failed record it shows asked about first
	get asks(): string[] {
		const id = page.route.id ?? '';
		if (id === '/serve/[[instance]]' && live.instances.get(page.params['instance'] ?? '')?.state === InstanceState.FAILED) return ['Why did this fail?'];
		if (id === '/tasks/[[id]]' && live.tasks.get(page.params['id'] ?? '')?.state === TaskState.FAILED) return ['What went wrong here?'];
		return asks[id] ?? ['What can this host run well?'];
	},
	get liveSessions(): MorpheusSession[] {
		return liveSessions;
	},
	get totalWaiting(): number {
		return totalWaiting;
	},
	get anyRunning(): boolean {
		return anyRunning;
	},
	// Terminal task state for a task-completion follow-up turn, undefined for ordinary turns
	note(turn: ChatTurn): TaskState | undefined {
		return turn.taskState !== TaskState.UNSPECIFIED ? turn.taskState : undefined;
	},
	// The first line of a task-completion turn, what follows it being for the model alone
	noteLine(turn: ChatTurn): string {
		return turn.text.split('\n', 1)[0] ?? '';
	},
	// Lists the gateway's routes the first time the panel is shown, and refreshes as routes change
	start(): Promise<void> {
		if (!routeSubscribed) {
			routeSubscribed = true;
			let timer: ReturnType<typeof setTimeout> | undefined;
			live.on(EventKind.ROUTE, () => {
				clearTimeout(timer);
				timer = setTimeout(() => void loadModels().catch(() => undefined), 300);
			});
		}
		if (prefs.morpheusSessionId && !sessionId && !opening && account.ready && account.signedIn && account.reads) {
			void openSessionInternal(prefs.morpheusSessionId, true);
		}
		return (modelsPromise ??= loadModels());
	},
	reloadModels(): Promise<void> {
		modelsLoaded = false;
		modelsError = '';
		return (modelsPromise = loadModels());
	},
	pick(next: string): void {
		model = next;
		prefs.morpheusModel = next;
	},
	newSession(): void {
		resetActive(true);
	},
	openSession(id: string): Promise<void> {
		return openSessionInternal(id, false);
	},
	async send(prompt: string): Promise<void> {
		if (!model || !prompt.trim()) return;
		const wasWatching = watchingId;
		const before = watchEvents;
		const r = reasoningRequest(entry());
		sending = true;
		try {
			const res = await rpc.morpheus.sendMorpheusMessage({
				sessionId,
				prompt,
				model,
				pageContext: context(),
				askBeforeChanges: prefs.morpheusAsks,
				effort: r.effort ?? '',
				...(r.thinking !== undefined ? { thinking: r.thinking } : {})
			});
			if (res.session) {
				prefs.morpheusSessionId = res.session.id;
				if (!(wasWatching === res.session.id && watchEvents > before)) {
					applySession(res.session);
				}
				if (isLiveState(res.session.state) && watchingId !== res.session.id) {
					attachWatch(res.session.id);
				}
			}
		} finally {
			sending = false;
		}
	},
	// Opens the panel and sends a message, which stays in the box when it cannot be sent yet
	async ask(prompt: string): Promise<void> {
		prefs.morpheusOpen = true;
		historyOpen = false;
		await this.start();
		if (!prompt) return;
		if (this.busy || opening || model === '' || modelsError) text = prompt;
		else await this.send(prompt);
	},
	async stop(): Promise<void> {
		if (!sessionId) return;
		await rpc.morpheus.stopMorpheusSession({ id: sessionId });
	},
	async retry(): Promise<void> {
		if (!sessionId || !model) return;
		const wasWatching = watchingId;
		const before = watchEvents;
		const r = reasoningRequest(entry());
		sending = true;
		try {
			const res = await rpc.morpheus.retryMorpheusTurn({
				sessionId,
				model,
				pageContext: context(),
				askBeforeChanges: prefs.morpheusAsks,
				effort: r.effort ?? '',
				...(r.thinking !== undefined ? { thinking: r.thinking } : {})
			});
			if (res.session) {
				if (!(wasWatching === res.session.id && watchEvents > before)) {
					applySession(res.session);
				}
				if (isLiveState(res.session.state) && watchingId !== res.session.id) {
					attachWatch(res.session.id);
				}
			}
		} finally {
			sending = false;
		}
	},
	async approve(call: { id: string }, run: boolean): Promise<void> {
		if (!sessionId) return;
		const wasWatching = watchingId;
		const before = watchEvents;
		const res = await rpc.morpheus.approveMorpheusToolCall({
			sessionId,
			toolCallId: call.id,
			run,
			pageContext: context()
		});
		if (res.session) {
			if (!(wasWatching === res.session.id && watchEvents > before)) {
				applySession(res.session);
			}
			if (isLiveState(res.session.state) && watchingId !== res.session.id) {
				attachWatch(res.session.id);
			}
		}
	},
	async closeLiveSession(id: string): Promise<void> {
		await rpc.morpheus.closeMorpheusSession({ id });
		if (id === sessionId) {
			detachWatch();
			markClosed();
		}
	},
	async renameSession(id: string, nextTitle: string): Promise<MorpheusSession | undefined> {
		const res = await rpc.morpheus.renameMorpheusSession({ id, title: nextTitle });
		const updated = res.session?.title ?? nextTitle;
		if (id === sessionId) {
			title = updated;
			if (session) {
				const copy = clone(MorpheusSessionSchema, session);
				copy.title = updated;
				if (res.session?.updatedAt) copy.updatedAt = res.session.updatedAt;
				session = copy;
			}
		}
		return res.session;
	},
	async deleteSession(id: string): Promise<void> {
		await rpc.morpheus.deleteMorpheusSession({ id });
		if (id === sessionId) {
			resetActive(true);
		} else if (prefs.morpheusSessionId === id) {
			prefs.morpheusSessionId = '';
		}
	}
};
