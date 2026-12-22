import { flushSync, untrack } from 'svelte';

const prefix = 'nebu.';
const chatSettingsKey = 'chat.sidebarSettings';

function read<T>(key: string, fallback: T): T {
	try {
		const raw = localStorage.getItem(prefix + key);
		return raw === null ? fallback : (JSON.parse(raw) as T);
	} catch {
		return fallback;
	}
}

function write(key: string, value: unknown): void {
	try {
		localStorage.setItem(prefix + key, JSON.stringify(value));
	} catch {
		return;
	}
}

// Choices the browser remembers between visits
class Prefs {
	// While true, chat-related settings do not write to localStorage and revert when turned off
	ghost = $state(false);
	#reverting = false;

	railCollapsed = $state(read('rail', false));
	discoverSource = $state(read('discover.source', ''));
	discoverSourceLabel = $state(read('discover.sourceLabel', ''));
	// The columns picked for each source's results, unset while the source's own choice stands
	discoverColumns = $state<Record<string, string[]>>(read('discover.columns', {}));
	// Whether the chat settings stand open beside the thread, unset until the person opens or closes them
	chatSettingsOpen = $state<boolean | null>(read('chat.settings', null));
	chatTheater = $state(read('chat.theater', false));
	// Whether thinking blocks are visually hidden from the chat thread
	chatHideThinking = $state(read('chat.hideThinking', false));
	trafficWindow = $state(read('traffic.window', '5m'));
	trafficTimeline = $state(read('traffic.timeline', false));
	serveDismissed = $state<string[]>(read('serve.dismissed', []));
	morpheusOpen = $state(read('morpheus.open', false));
	// The route Morpheus talks to, the first ready text route while empty
	morpheusModel = $state(read('morpheus.model', ''));
	// Whether Morpheus waits for the person before a call that changes something
	morpheusAsks = $state(read('morpheus.asks', true));
	morpheusWidth = $state(read('morpheus.width', 0));
	// The last Morpheus session opened in this browser
	morpheusSessionId = $state(read('morpheus.session', ''));
	// The reasoning effort level the person chose for a model, by model name, a model absent here asked for its own default
	efforts = $state<Record<string, string>>(read('chat.efforts', {}));

	constructor() {
		$effect.root(() => {
			$effect(() => write('rail', this.railCollapsed));
			$effect(() => write('discover.source', this.discoverSource));
			$effect(() => write('discover.sourceLabel', this.discoverSourceLabel));
			$effect(() => write('discover.columns', this.discoverColumns));
			$effect(() => {
				const v = this.chatSettingsOpen;
				if (!untrack(() => this.ghost || this.#reverting)) write('chat.settings', v);
			});
			$effect(() => {
				const v = this.chatTheater;
				if (!untrack(() => this.ghost || this.#reverting)) write('chat.theater', v);
			});
			$effect(() => {
				const v = this.chatHideThinking;
				if (!untrack(() => this.ghost || this.#reverting)) write('chat.hideThinking', v);
			});
			$effect(() => write('traffic.window', this.trafficWindow));
			$effect(() => write('traffic.timeline', this.trafficTimeline));
			$effect(() => write('serve.dismissed', this.serveDismissed));
			$effect(() => write('morpheus.open', this.morpheusOpen));
			$effect(() => write('morpheus.model', this.morpheusModel));
			$effect(() => write('morpheus.asks', this.morpheusAsks));
			$effect(() => write('morpheus.width', this.morpheusWidth));
			$effect(() => write('morpheus.session', this.morpheusSessionId));
			$effect(() => {
				const v = this.efforts;
				if (!untrack(() => this.ghost || this.#reverting)) write('chat.efforts', v);
			});
		});
	}

	// Enters or leaves ghost-mode cache isolation. Leaving reverts chat preferences back to whatever is cached in localStorage.
	setGhost(on: boolean): void {
		if (this.ghost === on) return;
		if (on) {
			this.ghost = true;
			return;
		}
		this.#reverting = true;
		try {
			this.chatSettingsOpen = read<boolean | null>('chat.settings', null);
			this.chatTheater = read('chat.theater', false);
			this.chatHideThinking = read('chat.hideThinking', false);
			this.efforts = read<Record<string, string>>('chat.efforts', {});
			this.ghost = false;
			flushSync();
		} finally {
			this.#reverting = false;
		}
	}

	// Cached chat sidebar settings JSON, or null when nothing has been cached yet.
	readChatSettings(): Record<string, unknown> | null {
		return read<Record<string, unknown> | null>(chatSettingsKey, null);
	}

	// Caches chat sidebar settings in localStorage unless ghost mode is active.
	writeChatSettings(value: Record<string, unknown>): void {
		if (this.ghost || this.#reverting) return;
		write(chatSettingsKey, value);
	}
}

export const prefs = new Prefs();
