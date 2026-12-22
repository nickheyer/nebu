import { flushSync, untrack } from 'svelte';
import { audioFormat, type ModelEntry } from '#lib/api/gateway.js';
import { SpeechStream } from '#lib/api/speech.js';
import { reason, rpc } from '#lib/api/transport.js';
import { decode, PcmPlayer, setVolume, setVolumeGhost, volume, wavOf } from '#lib/audio/pcm.js';
import { live } from '#lib/live/events.svelte.js';
import { speaksIn } from '#lib/pages/voices/voices.js';
import type { ChatTurn } from '#lib/proto/nebu/v1/chat_pb.js';
import { EventKind } from '#lib/proto/nebu/v1/event_pb.js';
import type { SpeechRoute, TranscriptionRoute, Voice as KeptVoice } from '#lib/proto/nebu/v1/voice_pb.js';
import { toast } from '#lib/shell/notify.svelte.js';

export const browserVoice = 'browser';
export const canRecord = typeof MediaRecorder !== 'undefined' && typeof navigator.mediaDevices?.getUserMedia === 'function';

const prefix = 'nebu.chat.voice.';
const rate = 16_000;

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

export function transcribes(m: ModelEntry): boolean {
	return m.ready && m.capabilities.includes('transcription');
}

// The media types of files a browser may hand over with none, by the end of their names
const typesByEnding: Record<string, string> = {
	wav: 'audio/wav', mp3: 'audio/mpeg', m4a: 'audio/mp4', aac: 'audio/aac', ogg: 'audio/ogg', oga: 'audio/ogg', opus: 'audio/ogg', flac: 'audio/flac', weba: 'audio/webm',
	mp4: 'video/mp4', m4v: 'video/mp4', mov: 'video/quicktime', webm: 'video/webm', mkv: 'video/x-matroska', avi: 'video/x-msvideo',
	png: 'image/png', jpg: 'image/jpeg', jpeg: 'image/jpeg', webp: 'image/webp', gif: 'image/gif', bmp: 'image/bmp'
};

// The media type of a file, the browser's own or the one the end of its name stands for
export function typeOf(f: File): string {
	return f.type || typesByEnding[/\.([^.]+)$/.exec(f.name)?.[1]?.toLowerCase() ?? ''] || '';
}

export type FileKind = 'image' | 'audio' | 'video';

export function kindOf(f: File): FileKind | undefined {
	const kind = typeOf(f).split('/')[0];
	return kind === 'image' || kind === 'audio' || kind === 'video' ? kind : undefined;
}

export function clock(seconds: number): string {
	return `${Math.floor(seconds / 60)}:${String(seconds % 60).padStart(2, '0')}`;
}

// A recording as a WAV file the gateway's routes read, 16 kHz for one to be heard and 24 kHz for one a voice is made of
export async function toWav(clip: Blob, at = rate): Promise<Blob> {
	return wavOf(await decode(clip, at), at);
}

export async function sendable(f: File): Promise<File> {
	if (audioFormat(f.type)) return f;
	return new File([await toWav(f)], `${f.name.replace(/\.[^.]*$/, '') || 'audio'}.wav`, { type: 'audio/wav' });
}

export function speakable(md: string): string {
	return md
		.replace(/<think>[\s\S]*?(<\/think>|$(?![\s\S]))/gi, ' ')
		.replace(/<(tool_call|tool_response|function_call)>[\s\S]*?(<\/\1>|$(?![\s\S]))/gi, ' ')
		.replace(/<\|[^|>]*\|>/g, ' ')
		.replace(/^[ \t]*(```|~~~)[\s\S]*?(^[ \t]*\1[^\n]*|$(?![\s\S]))/gm, ' ')
		.replace(/\$\$[\s\S]*?\$\$/g, ' ')
		.replace(/!\[([^\]]*)\]\([^)]*\)/g, '$1')
		.replace(/\[([^\]]+)\]\([^)]*\)/g, '$1')
		.replace(/<\/?[a-z][^>]*>/gi, ' ')
		.replace(/`([^`\n]*)`/g, '$1')
		.replace(/^[ \t]*\|?[ \t:|-]*-[ \t:|-]*\|[ \t:|-]*$/gm, '')
		.replace(/^[ \t]*([-*_][ \t]*){3,}$/gm, '')
		.replace(/^[ \t]*(#{1,6}|>+|[-*+])[ \t]+/gm, '')
		.replace(/^[ \t]*\|[ \t]*|[ \t]*\|[ \t]*$/gm, '')
		.replace(/[ \t]*\|[ \t]*/g, ', ')
		.replace(/(\*\*|__|~~|\*)(?=\S)([^\n]*?\S)\1/g, '$2')
		.replace(/[ \t]+/g, ' ')
		.replace(/\n\s*\n+/g, '\n')
		.trim();
}

function sentences(words: string): string[] {
	const out: string[] = [];
	let cur = '';
	for (const s of words.match(/[^.!?\n]+[.!?]*\s*|\n+/g) ?? [words]) {
		if (cur && cur.length + s.length > 200) {
			out.push(cur);
			cur = '';
		}
		cur += s;
	}
	out.push(cur);
	return out.map((s) => s.trim()).filter(Boolean);
}

// Words that end in a period without ending a sentence, as the text just before one reads
const abbreviation = /(?:^|[\s("'])(?:mr|mrs|ms|dr|prof|sr|jr|st|mt|vs|etc|no|fig|e\.g|i\.e|[a-z])\.$/i;

// How much of a text still being written is settled: up to the end of its last sentence that something follows.
// Only the browser voice is fed this way, since the gateway cuts text for a speech route
function settled(words: string): number {
	let end = 0;
	for (const m of words.matchAll(/[.!?]+["')\]”’]*(?=\s)|[。！？]+|\n/g)) {
		if (m[0] === '.' && abbreviation.test(words.slice(Math.max(0, m.index - 6), m.index + 1))) continue;
		end = m.index + m[0].length;
	}
	return end;
}

export class Recorder {
	on = $state(false);
	seconds = $state(0);
	#rec: MediaRecorder | undefined;
	#keep = false;

	async record(limit = 480): Promise<Blob | undefined> {
		this.#keep = true;
		this.seconds = 0;
		this.on = true;
		let timer: ReturnType<typeof setInterval> | undefined;
		let stream: MediaStream | undefined;
		try {
			stream = await navigator.mediaDevices.getUserMedia({ audio: true });
			if (!this.#keep) return undefined;
			const rec = new MediaRecorder(stream);
			const chunks: Blob[] = [];
			this.#rec = rec;
			timer = setInterval(() => {
				if (++this.seconds >= limit) this.stop();
			}, 1000);
			return await new Promise<Blob | undefined>((resolve, reject) => {
				rec.ondataavailable = (e) => {
					if (e.data.size) chunks.push(e.data);
				};
				rec.onstop = () => resolve(this.#keep && chunks.length ? new Blob(chunks, { type: rec.mimeType || chunks[0]?.type }) : undefined);
				rec.onerror = () => reject(new Error('the microphone stopped recording'));
				rec.start();
			});
		} finally {
			clearInterval(timer);
			stream?.getTracks().forEach((t) => t.stop());
			this.#rec = undefined;
			this.on = false;
		}
	}

	stop(): void {
		if (this.#rec?.state === 'recording') this.#rec.stop();
	}

	cancel(): void {
		this.#keep = false;
		this.stop();
	}
}

// What is playing while the answer being read has no turn yet
export const writing = 'writing';

class Voice {
	// While true, voice settings do not write to localStorage and revert when turned off
	ghost = $state(false);
	#reverting = false;

	source = $state(read('source', ''));
	// The voice picked for each speech route, by route name
	picks = $state<Record<string, string>>(read('voices', {}));
	browser = $state(read('browser', ''));
	auto = $state(read('auto', false));
	// How loud speech is played, from nothing to one
	volume = $state(volume());
	// The route that transcribes dictation and calls, the gateway default when empty
	listen = $state(read('listen', ''));
	// The routes that speak, the ones that transcribe, the voices kept, and what a request naming none is served by
	speech = $state.raw<SpeechRoute[]>([]);
	transcribers = $state.raw<TranscriptionRoute[]>([]);
	kept = $state.raw<KeptVoice[]>([]);
	defaults = $state.raw({ speech: '', transcription: '' });
	// Whether the routes and voices were ever listed
	loaded = $state(false);
	voices = $state.raw<SpeechSynthesisVoice[]>([]);
	playing = $state('');
	#run = 0;
	#loading: Promise<void> | undefined;
	#activated = false;
	#retryAt = 0;
	#retryDelay = 1000;
	// The stream and player of the reading under way
	#stream: SpeechStream | undefined;
	#player: PcmPlayer | undefined;
	// An answer being read as it is written: whether one is, how much was sent, and whether it was stopped
	#following = false;
	#sent = 0;
	#dropped = false;
	// Answers sent whole whose audio has not all arrived, and whether one was read as it was written
	#owed = 0;
	#draining = false;
	// The last thing the browser's own voice was asked to say
	#tail: SpeechSynthesisUtterance | undefined;

	constructor() {
		$effect.root(() => {
			$effect(() => {
				const v = this.source;
				if (!untrack(() => this.ghost || this.#reverting)) write('source', v);
			});
			$effect(() => {
				const v = this.picks;
				if (!untrack(() => this.ghost || this.#reverting)) write('voices', v);
			});
			$effect(() => {
				const v = this.browser;
				if (!untrack(() => this.ghost || this.#reverting)) write('browser', v);
			});
			$effect(() => {
				const v = this.auto;
				if (!untrack(() => this.ghost || this.#reverting)) write('auto', v);
			});
			$effect(() => {
				const v = this.volume;
				if (!untrack(() => this.#reverting)) setVolume(v);
			});
			$effect(() => {
				const v = this.listen;
				if (!untrack(() => this.ghost || this.#reverting)) write('listen', v);
			});
			$effect(() => {
				if (live.snapshotVersion > 0 && this.#activated) void this.load(true);
			});
			$effect(() => {
				if (live.voicesVersion > 0 && this.#activated) void this.load(true);
			});
		});
		let reloadTimer: ReturnType<typeof setTimeout> | undefined;
		const scheduleReload = () => {
			if (!this.#activated) return;
			clearTimeout(reloadTimer);
			reloadTimer = setTimeout(() => void this.load(true), 300);
		};
		live.on(EventKind.ROUTE, scheduleReload);
		live.on(EventKind.SETTINGS, scheduleReload);
		if (typeof speechSynthesis !== 'undefined') {
			const load = () => (this.voices = speechSynthesis.getVoices());
			load();
			speechSynthesis.addEventListener('voiceschanged', load);
		}
	}

	// Enters or leaves ghost-mode cache isolation. Leaving reverts voice settings and volume back to localStorage.
	setGhost(on: boolean): void {
		if (this.ghost === on) return;
		this.stop();
		if (on) {
			setVolumeGhost(true);
			this.ghost = true;
			return;
		}
		this.#reverting = true;
		try {
			this.source = read('source', '');
			this.picks = read('voices', {});
			this.browser = read('browser', '');
			this.auto = read('auto', false);
			this.listen = read('listen', '');
			this.volume = setVolumeGhost(false);
			this.ghost = false;
			flushSync();
		} finally {
			this.#reverting = false;
		}
	}

	// The names of the routes that speak
	get routes(): string[] {
		return this.speech.map((r) => r.name);
	}

	// Ready default server speech route when no explicit source is pinned
	get speechDefault(): string {
		if (this.defaults.speech && this.routes.includes(this.defaults.speech)) return this.defaults.speech;
		return this.routes[0] ?? '';
	}

	// Effective ready server speech route for live calls and server-side read aloud (ignores browserVoice and stopped picks)
	get effectiveSpeech(): string {
		if (this.source && this.source !== browserVoice && this.routes.includes(this.source)) return this.source;
		return this.speechDefault;
	}

	// Effective target for read aloud: pinned running route or browser voice, falling back gracefully if a pinned route stopped
	get effectiveRead(): string {
		if (this.source === browserVoice) return browserVoice;
		if (this.source && this.routes.includes(this.source)) return this.source;
		return this.speechDefault || browserVoice;
	}

	get sourceStopped(): boolean {
		return Boolean(this.source && this.source !== browserVoice && !this.routes.includes(this.source));
	}

	// Ready default transcription route when no explicit listen route is pinned
	get listenDefault(): string {
		if (this.defaults.transcription && this.transcribers.some((t) => t.name === this.defaults.transcription)) return this.defaults.transcription;
		return this.transcribers[0]?.name ?? '';
	}

	// Effective ready transcription route for dictation and calls (falls back if a pinned route stopped)
	get effectiveListen(): string {
		if (this.listen && this.transcribers.some((t) => t.name === this.listen)) return this.listen;
		return this.listenDefault;
	}

	get listenStopped(): boolean {
		return Boolean(this.listen && !this.transcribers.some((t) => t.name === this.listen));
	}

	get chosen(): string {
		return this.source || this.speechDefault || browserVoice;
	}

	get can(): boolean {
		return typeof speechSynthesis !== 'undefined' || this.effectiveSpeech !== '';
	}

	// The route chosen as the gateway lists it, nothing for the browser's voice or a route that is gone
	get route(): SpeechRoute | undefined {
		const target = this.source === browserVoice ? '' : this.source || this.speechDefault;
		return target ? this.speech.find((r) => r.name === target) : undefined;
	}

	// The voice picked for the chosen route
	get voice(): string {
		return this.picks[this.chosen] ?? '';
	}

	set voice(name: string) {
		if (name === this.voice) return;
		const next = { ...this.picks };
		if (name) next[this.chosen] = name;
		else delete next[this.chosen];
		this.picks = next;
	}

	// The voice a request to a given speech route names: the one picked while the route can speak it, else none
	spokenFor(routeName: string): string {
		const route = this.speech.find((r) => r.name === routeName);
		const picked = (this.picks[routeName] ?? '').trim();
		if (!picked || !route) return '';
		if (route.voices.some((v) => v.name === picked)) return picked;
		const held = this.kept.find((v) => v.name === picked);
		return held && !held.error && speaksIn(route, held) ? picked : '';
	}

	// The voice a request to the effective server speech route names
	get spoken(): string {
		return this.spokenFor(this.effectiveSpeech);
	}

	// Lists what speaks, what transcribes and the voices kept, quietly: the page works without them
	load(force = false): Promise<void> {
		this.#activated = true;
		if (!force && Date.now() < this.#retryAt) return Promise.resolve();
		this.#loading ??= (async () => {
			try {
				const [routes, voices] = await Promise.all([rpc.voices.listSpeechRoutes({}), rpc.voices.listVoices({})]);
				this.speech = routes.speech;
				this.transcribers = routes.transcribers;
				this.defaults = { speech: routes.defaultSpeech, transcription: routes.defaultTranscription };
				this.kept = voices.voices;
				this.loaded = true;
				this.#retryAt = 0;
				this.#retryDelay = 1000;
			} catch {
				this.#retryAt = Date.now() + this.#retryDelay;
				this.#retryDelay = Math.min(this.#retryDelay * 2, 30_000);
				return;
			} finally {
				this.#loading = undefined;
			}
		})();
		return this.#loading;
	}

	toggle(turn: ChatTurn): void {
		if (this.playing === turn.id) this.stop();
		else void this.read(turn);
	}

	// Reads a finished answer aloud from its start
	async read(turn: ChatTurn): Promise<void> {
		this.stop();
		const run = this.#run;
		if (!this.loaded) await this.load();
		if (run !== this.#run || !speakable(turn.text)) return;
		this.playing = turn.id;
		if (this.effectiveRead === browserVoice) return this.#say(sentences(speakable(turn.text)), run, true);
		this.#speaker().write(turn.text);
		this.#flush();
	}

	stop(): void {
		this.#run++;
		this.#stream?.close();
		this.#stream = undefined;
		this.#player?.stop();
		this.#player = undefined;
		// Stopped part way through an answer still being written, the rest of that answer stays unread
		if (this.#following) this.#dropped = true;
		this.#following = false;
		this.#draining = false;
		this.#sent = 0;
		this.#owed = 0;
		this.#tail = undefined;
		if (typeof speechSynthesis !== 'undefined') speechSynthesis.cancel();
		this.playing = '';
	}

	// A new answer is starting, so an earlier stop no longer holds
	begin(): void {
		this.#dropped = false;
		this.end();
	}

	// The answer being followed will grow no further: what was sent is spoken to its end
	end(): void {
		if (!this.#following) return;
		this.#following = false;
		this.#sent = 0;
		if (this.effectiveRead === browserVoice) return this.#say([], this.#run, true);
		this.#draining = true;
		this.#flush();
	}

	// Reads an answer aloud while it is written. Called with the answer so far each time it grows, and with its turn
	// once it is whole
	follow(text: string, turn?: ChatTurn): void {
		if (this.#dropped) {
			if (turn) this.#dropped = false;
			return;
		}
		if (!this.loaded) {
			if (Date.now() < this.#retryAt) return;
			// Asked before the routes were listed, the answer is taken up from its start the next time it grows
			void this.load().then(() => {
				if (turn && this.loaded) this.follow(text, turn);
			});
			return;
		}
		const browser = this.effectiveRead === browserVoice;
		if (!this.#following) {
			if (!speakable(text)) return;
			// The answer before this one, when its last words are still sounding, is let finish
			if (!this.#draining || browser) this.stop();
			this.#following = true;
			this.#sent = 0;
			this.playing = writing;
		}
		if (turn) this.playing = turn.id;
		if (browser) {
			const words = speakable(text);
			const from = Math.min(this.#sent, words.length);
			const to = turn ? words.length : from + settled(words.slice(from));
			this.#sent = to;
			if (turn) this.#following = false;
			this.#say(sentences(words.slice(from, to)), this.#run, !!turn);
			return;
		}
		// An answer that starts over is spoken from its new start
		const from = Math.min(this.#sent, text.length);
		this.#sent = text.length;
		this.#speaker().write(text.slice(from));
		if (turn) this.end();
	}

	// The stream the reading under way is spoken by, opened at its first words
	#speaker(): SpeechStream {
		if (this.#stream) return this.#stream;
		const run = this.#run;
		const player = (this.#player ??= new PcmPlayer());
		const model = this.effectiveSpeech;
		this.#stream = new SpeechStream(
			{ model, voice: this.spokenFor(model), markdown: true, ghost: this.ghost || undefined },
			{
				audio: (samples, rate) => {
					if (run === this.#run) player.push(samples, rate);
				},
				done: () => {
					if (run !== this.#run) return;
					this.#owed--;
					void this.#settle(run);
				},
				failed: (why) => {
					if (run !== this.#run) return;
					this.stop();
					toast.error('Reading aloud failed', why);
				}
			}
		);
		return this.#stream;
	}

	#flush(): void {
		this.#owed++;
		this.#speaker().flush();
	}

	// The reading is over once everything sent has arrived and played
	async #settle(run: number): Promise<void> {
		if (this.#owed > 0 || this.#following) return;
		await this.#player?.idle();
		if (run === this.#run && this.#owed === 0 && !this.#following) this.stop();
	}

	// Has the browser voice say the sentences after the ones it was given before
	#say(parts: string[], run: number, last: boolean): void {
		if (typeof speechSynthesis === 'undefined') {
			this.stop();
			toast.error('Reading aloud failed', 'no browser voices or running speech routes are available');
			return;
		}
		const voice = this.voices.find((v) => v.voiceURI === this.browser);
		for (const part of parts) {
			const u = new SpeechSynthesisUtterance(part);
			u.volume = this.volume;
			if (voice) {
				u.voice = voice;
				u.lang = voice.lang;
			}
			u.onerror = (e) => {
				if (run !== this.#run || e.error === 'interrupted' || e.error === 'canceled') return;
				this.stop();
				toast.error('Reading aloud failed', `browser speech error ${e.error}`);
			};
			this.#tail = u;
			speechSynthesis.speak(u);
		}
		if (!last) return;
		const over = () => {
			if (run === this.#run) this.stop();
		};
		if (this.#tail && (speechSynthesis.speaking || speechSynthesis.pending)) this.#tail.onend = over;
		else over();
	}
}

export const voice = new Voice();
