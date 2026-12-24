import { SvelteMap } from 'svelte/reactivity';
import { reason, rpc } from '#lib/api/transport.js';
import type { Bot, BotActivity } from '#lib/proto/nebu/v1/bot_pb.js';
import type { CustomRuntime } from '#lib/proto/nebu/v1/custom_pb.js';
import { EventAction, EventKind, type Event } from '#lib/proto/nebu/v1/event_pb.js';
import type { Objective, Route, SchedulerConfig, Trace } from '#lib/proto/nebu/v1/gateway_pb.js';
import type { HostProfile } from '#lib/proto/nebu/v1/host_pb.js';
import type { Instance } from '#lib/proto/nebu/v1/instance_pb.js';
import type { Formation, MeshStatus, Node } from '#lib/proto/nebu/v1/mesh_pb.js';
import { MorpheusSessionState, type MorpheusSession } from '#lib/proto/nebu/v1/morpheus_pb.js';
import type { Pool } from '#lib/proto/nebu/v1/pool_pb.js';
import type { Build } from '#lib/proto/nebu/v1/recipe_pb.js';
import type { Install } from '#lib/proto/nebu/v1/runtime_pb.js';
import type { Settings } from '#lib/proto/nebu/v1/settings_pb.js';
import type { Slot } from '#lib/proto/nebu/v1/slot_pb.js';
import type { Source } from '#lib/proto/nebu/v1/source_pb.js';
import type { StoredModel, StoreStatus } from '#lib/proto/nebu/v1/store_pb.js';
import type { Task } from '#lib/proto/nebu/v1/task_pb.js';
import type { ToolServerStatus } from '#lib/proto/nebu/v1/tools_pb.js';

// Traces kept newest first for the live traffic views
const traceRing = 2000;
// Activity entries kept per bot
const activityRing = 500;

type Listener = (ev: Event) => void;

function put<T>(map: Map<string, T>, id: string, value: T, gone: boolean): void {
	if (gone) map.delete(id);
	else map.set(id, value);
}

// Reconciles a live SvelteMap with a freshly received snapshot without clearing keys that survived reconnect
function reconcile<T>(target: SvelteMap<string, T>, next: Map<string, T>): void {
	for (const k of target.keys()) {
		if (!next.has(k)) target.delete(k);
	}
	for (const [k, v] of next) {
		target.set(k, v);
	}
}

type SnapshotBuffer = {
	tasks: Map<string, Task>;
	instances: Map<string, Instance>;
	slots: Map<string, Slot>;
	routes: Map<string, Route>;
	installs: Map<string, Install>;
	builds: Map<string, Build>;
	models: Map<string, StoredModel>;
	sources: Map<string, Source>;
	bots: Map<string, Bot>;
	nodes: Map<string, Node>;
	formations: Map<string, Formation>;
	toolServers: Map<string, ToolServerStatus>;
	customRuntimes: Map<string, CustomRuntime>;
	pools: Map<string, Pool>;
	objectives: Map<string, Objective>;
	schedulerConfigs: Map<string, SchedulerConfig>;
	botActivity: Map<string, BotActivity[]>;
	morpheusSessions: Map<string, MorpheusSession>;
	traces: Trace[];
	host: HostProfile | undefined;
	store: StoreStatus | undefined;
	settings: Settings | undefined;
	mesh: MeshStatus | undefined;
};

function newSnapshot(): SnapshotBuffer {
	return {
		tasks: new Map(),
		instances: new Map(),
		slots: new Map(),
		routes: new Map(),
		installs: new Map(),
		builds: new Map(),
		models: new Map(),
		sources: new Map(),
		bots: new Map(),
		nodes: new Map(),
		formations: new Map(),
		toolServers: new Map(),
		customRuntimes: new Map(),
		pools: new Map(),
		objectives: new Map(),
		schedulerConfigs: new Map(),
		botActivity: new Map(),
		morpheusSessions: new Map(),
		traces: [],
		host: undefined,
		store: undefined,
		settings: undefined,
		mesh: undefined
	};
}

function sleep(ms: number, signal: AbortSignal): Promise<void> {
	return new Promise((resolve) => {
		const timer = setTimeout(resolve, ms);
		signal.addEventListener('abort', () => {
			clearTimeout(timer);
			resolve();
		});
	});
}

export function modelKey(m: { sourceId: string; repo: string; group: string }): string {
	return `${m.sourceId}/${m.repo}${m.group ? `/${m.group}` : ''}`;
}

// Mirrors the daemon's records by subscribing to its event stream with a snapshot on every connection
export class Live {
	connected = $state(false);
	error = $state<string | null>(null);
	// Set once the first full snapshot has arrived; preserved across reconnects while new snapshots stage
	ready = $state(false);
	// Incremented each time a full snapshot commits (initial connect and every reconnect)
	snapshotVersion = $state(0);
	// Incremented whenever a voice record is created, updated, or deleted
	voicesVersion = $state(0);
	// Incremented whenever a benchmark run is created, updated, or deleted
	benchmarksVersion = $state(0);
	tasks = new SvelteMap<string, Task>();
	instances = new SvelteMap<string, Instance>();
	slots = new SvelteMap<string, Slot>();
	routes = new SvelteMap<string, Route>();
	installs = new SvelteMap<string, Install>();
	builds = new SvelteMap<string, Build>();
	models = new SvelteMap<string, StoredModel>();
	sources = new SvelteMap<string, Source>();
	bots = new SvelteMap<string, Bot>();
	nodes = new SvelteMap<string, Node>();
	formations = new SvelteMap<string, Formation>();
	toolServers = new SvelteMap<string, ToolServerStatus>();
	customRuntimes = new SvelteMap<string, CustomRuntime>();
	pools = new SvelteMap<string, Pool>();
	objectives = new SvelteMap<string, Objective>();
	schedulerConfigs = new SvelteMap<string, SchedulerConfig>();
	botActivity = new SvelteMap<string, BotActivity[]>();
	morpheusSessions = new SvelteMap<string, MorpheusSession>();
	traces = $state<Trace[]>([]);
	host = $state<HostProfile | undefined>(undefined);
	store = $state<StoreStatus | undefined>(undefined);
	settings = $state<Settings | undefined>(undefined);
	mesh = $state<MeshStatus | undefined>(undefined);
	#abort: AbortController | undefined;
	#listeners = new Map<EventKind, Set<Listener>>();

	start(): void {
		if (this.#abort) return;
		this.#abort = new AbortController();
		void this.#run(this.#abort.signal);
	}

	stop(): void {
		this.#abort?.abort();
		this.#abort = undefined;
		this.connected = false;
		this.ready = false;
	}

	// Calls fn for every event of the kind, answering the call that stops it
	on(kind: EventKind, fn: Listener): () => void {
		let set = this.#listeners.get(kind);
		if (!set) {
			set = new Set();
			this.#listeners.set(kind, set);
		}
		set.add(fn);
		return () => set.delete(fn);
	}

	get activeTasks(): Task[] {
		return [...this.tasks.values()].filter((t) => t.state === 1 || t.state === 2);
	}

	get inMesh(): boolean {
		return this.mesh?.mesh !== undefined;
	}

	async #run(signal: AbortSignal): Promise<void> {
		let delay = 1000;
		while (!signal.aborted) {
			try {
				let snap: SnapshotBuffer | undefined = newSnapshot();
				for await (const res of rpc.events.watchEvents({ kinds: [], snapshot: true }, { signal })) {
					this.connected = true;
					this.error = null;
					delay = 1000;
					const ev = res.event;
					if (!ev) continue;
					if (ev.action === EventAction.SNAPSHOT_DONE) {
						if (snap) {
							this.#commit(snap);
							snap = undefined;
						}
						this.ready = true;
						this.snapshotVersion++;
						continue;
					}
					if (snap) {
						this.#stage(snap, ev);
					} else {
						this.#apply(ev);
					}
				}
			} catch (err) {
				if (signal.aborted) return;
				this.error = reason(err);
			}
			this.connected = false;
			await sleep(delay, signal);
			delay = Math.min(delay * 2, 30_000);
		}
	}

	#commit(snap: SnapshotBuffer): void {
		reconcile(this.tasks, snap.tasks);
		reconcile(this.instances, snap.instances);
		reconcile(this.slots, snap.slots);
		reconcile(this.routes, snap.routes);
		reconcile(this.installs, snap.installs);
		reconcile(this.builds, snap.builds);
		reconcile(this.models, snap.models);
		reconcile(this.sources, snap.sources);
		reconcile(this.bots, snap.bots);
		reconcile(this.nodes, snap.nodes);
		reconcile(this.formations, snap.formations);
		reconcile(this.toolServers, snap.toolServers);
		reconcile(this.customRuntimes, snap.customRuntimes);
		reconcile(this.pools, snap.pools);
		reconcile(this.objectives, snap.objectives);
		reconcile(this.schedulerConfigs, snap.schedulerConfigs);
		reconcile(this.botActivity, snap.botActivity);
		reconcile(this.morpheusSessions, snap.morpheusSessions);
		this.traces = snap.traces;
		this.host = snap.host;
		this.store = snap.store;
		this.settings = snap.settings;
		this.mesh = snap.mesh;
	}

	#stage(snap: SnapshotBuffer, ev: Event): void {
		const gone = ev.action === EventAction.DELETED;
		const p = ev.payload;
		switch (p.case) {
			case 'task':
				put(snap.tasks, ev.id, p.value, gone);
				break;
			case 'instance':
				put(snap.instances, ev.id, p.value, gone);
				break;
			case 'slot':
				put(snap.slots, ev.id, p.value, gone);
				break;
			case 'route':
				put(snap.routes, ev.id, p.value, gone);
				break;
			case 'install':
				put(snap.installs, ev.id, p.value, gone);
				break;
			case 'build':
				put(snap.builds, ev.id, p.value, gone);
				break;
			case 'model':
				put(snap.models, modelKey(p.value), p.value, gone);
				break;
			case 'source':
				put(snap.sources, ev.id, p.value, gone);
				break;
			case 'bot':
				put(snap.bots, ev.id, p.value, gone);
				break;
			case 'node':
				put(snap.nodes, ev.id, p.value, gone);
				break;
			case 'formation':
				put(snap.formations, ev.id, p.value, gone);
				break;
			case 'toolServer':
				put(snap.toolServers, ev.id, p.value, gone);
				break;
			case 'customRuntime':
				put(snap.customRuntimes, ev.id, p.value, gone);
				break;
			case 'pool':
				put(snap.pools, ev.id, p.value, gone);
				break;
			case 'objective':
				put(snap.objectives, ev.id, p.value, gone);
				break;
			case 'schedulerConfig':
				put(snap.schedulerConfigs, ev.id, p.value, gone);
				break;
			case 'botActivity': {
				const list = snap.botActivity.get(p.value.botId) ?? [];
				snap.botActivity.set(p.value.botId, [p.value, ...list].slice(0, activityRing));
				break;
			}
			case 'trace': {
				if (gone) {
					snap.traces = snap.traces.filter((t) => t.id !== p.value.id);
				} else {
					const i = snap.traces.findIndex((t) => t.id === p.value.id);
					if (i >= 0) snap.traces[i] = p.value;
					else snap.traces = [p.value, ...snap.traces].slice(0, traceRing);
				}
				break;
			}
			case 'morpheusSession': {
				const closed = gone || p.value.state === MorpheusSessionState.CLOSED;
				put(snap.morpheusSessions, ev.id, p.value, closed);
				break;
			}
			case 'host':
				snap.host = gone ? undefined : p.value;
				break;
			case 'store':
				snap.store = gone ? undefined : p.value;
				break;
			case 'settings':
				snap.settings = gone ? undefined : p.value;
				break;
			case 'meshStatus':
				snap.mesh = gone ? undefined : p.value;
				break;
			default:
				break;
		}
	}

	#apply(ev: Event): void {
		if (ev.kind === EventKind.VOICE) {
			this.voicesVersion++;
		}
		if (ev.kind === EventKind.BENCHMARK) {
			this.benchmarksVersion++;
		}
		const gone = ev.action === EventAction.DELETED;
		const p = ev.payload;
		switch (p.case) {
			case 'task':
				put(this.tasks, ev.id, p.value, gone);
				break;
			case 'instance':
				put(this.instances, ev.id, p.value, gone);
				break;
			case 'slot':
				put(this.slots, ev.id, p.value, gone);
				break;
			case 'route':
				put(this.routes, ev.id, p.value, gone);
				break;
			case 'install':
				put(this.installs, ev.id, p.value, gone);
				break;
			case 'build':
				put(this.builds, ev.id, p.value, gone);
				break;
			case 'model':
				put(this.models, modelKey(p.value), p.value, gone);
				break;
			case 'source':
				put(this.sources, ev.id, p.value, gone);
				break;
			case 'bot':
				put(this.bots, ev.id, p.value, gone);
				break;
			case 'node':
				put(this.nodes, ev.id, p.value, gone);
				break;
			case 'formation':
				put(this.formations, ev.id, p.value, gone);
				break;
			case 'toolServer':
				put(this.toolServers, ev.id, p.value, gone);
				break;
			case 'customRuntime':
				put(this.customRuntimes, ev.id, p.value, gone);
				break;
			case 'pool':
				put(this.pools, ev.id, p.value, gone);
				break;
			case 'objective':
				put(this.objectives, ev.id, p.value, gone);
				break;
			case 'schedulerConfig':
				put(this.schedulerConfigs, ev.id, p.value, gone);
				break;
			case 'botActivity': {
				const list = this.botActivity.get(p.value.botId) ?? [];
				this.botActivity.set(p.value.botId, [p.value, ...list].slice(0, activityRing));
				break;
			}
			case 'trace': {
				if (gone) {
					this.traces = this.traces.filter((t) => t.id !== p.value.id);
				} else {
					const i = this.traces.findIndex((t) => t.id === p.value.id);
					if (i >= 0) this.traces[i] = p.value;
					else this.traces = [p.value, ...this.traces].slice(0, traceRing);
				}
				break;
			}
			case 'morpheusSession': {
				const closed = gone || p.value.state === MorpheusSessionState.CLOSED;
				put(this.morpheusSessions, ev.id, p.value, closed);
				break;
			}
			case 'host':
				this.host = gone ? undefined : p.value;
				break;
			case 'store':
				this.store = gone ? undefined : p.value;
				break;
			case 'settings':
				this.settings = gone ? undefined : p.value;
				break;
			case 'meshStatus':
				this.mesh = gone ? undefined : p.value;
				break;
			default:
				break;
		}
		this.#listeners.get(ev.kind)?.forEach((fn) => fn(ev));
	}
}

export const live = new Live();
