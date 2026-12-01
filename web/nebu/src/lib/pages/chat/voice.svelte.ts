import { audioFormat, listModels, speak, type ModelEntry } from '#lib/api/gateway.js';
import { isCancel, reason, rpc } from '#lib/api/transport.js';
import { decode, PcmPlayer, setVolume, volume, wavOf } from '#lib/audio/pcm.js';
import type { ChatTurn } from '#lib/proto/nebu/v1/chat_pb.js';
import type { SpeechRoute, Voice as KeptVoice } from '#lib/proto/nebu/v1/voice_pb.js';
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

export function speaks(m: ModelEntry): boolean {
	return m.ready && m.capabilities.includes('speech');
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

// The sentences of a text still being written that are whole, each ending where the next one has begun. A sentence
// too short to say alone waits for the one after it
function whole(words: string): string[] {
	const out: string[] = [];
	let cur = '';
	for (const m of words.matchAll(/[^.!?。！？\n]+(?:[.!?。！？]+["')\]”’]*(?=\s)|[。！？]+|\n)/g)) {
		cur += (cur ? ' ' : '') + m[0].trim();
		if (cur.length < 12) continue;
		out.push(cur);
		cur = '';
	}
	return out;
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

// The names a route with no voices of its own to list is asked for, OpenAI's, the first when none is typed
export const defaultVoice = 'alloy';

// How many sentences of an answer being written are spoken ahead of the one playing
const ahead = 2;

class Voice {
	source = $state(read('source', ''));
	voice = $state(read('voice', ''));
	browser = $state(read('browser', ''));
	auto = $state(read('auto', false));
	// How loud speech is played, from nothing to one
	volume = $state(volume());
	// The route that writes out what is said in a call, the gateway's own pick when empty
	listen = $state(read('listen', ''));
	routes = $state<string[]>();
	// The routes that speak with what each takes, the ones that transcribe, the voices kept, and what a request naming
	// none is served by
	speech = $state.raw<SpeechRoute[]>([]);
	transcription = $state.raw<string[]>([]);
	kept = $state.raw<KeptVoice[]>([]);
	defaults = $state.raw({ speech: '', transcription: '', voice: '' });
	voices = $state.raw<SpeechSynthesisVoice[]>([]);
	playing = $state('');
	#run = 0;
	#abort: AbortController | undefined;
	#player: PcmPlayer | undefined;
	// An answer being read as it is written: whether one is, how many of its sentences were taken, whether the person
	// stopped its reading, whether the last one's final words are still sounding, and the clips asked for in order
	#following = false;
	#taken = 0;
	#dropped = false;
	#draining = false;
	#line: Promise<void> = Promise.resolve();
	#slots = 0;
	#waiting: (() => void)[] = [];

	constructor() {
		$effect.root(() => {
			$effect(() => write('source', this.source));
			$effect(() => write('voice', this.voice));
			$effect(() => write('browser', this.browser));
			$effect(() => write('auto', this.auto));
			$effect(() => setVolume(this.volume));
			$effect(() => write('listen', this.listen));
		});
		if (typeof speechSynthesis !== 'undefined') {
			const load = () => (this.voices = speechSynthesis.getVoices());
			load();
			speechSynthesis.addEventListener('voiceschanged', load);
		}
	}

	get chosen(): string {
		return this.source || this.defaults.speech || this.routes?.[0] || browserVoice;
	}

	get can(): boolean {
		return typeof speechSynthesis !== 'undefined' || this.chosen !== browserVoice;
	}

	// The route chosen as the gateway lists it, nothing for the browser's voice or a route that is gone
	get route(): SpeechRoute | undefined {
		return this.speech.find((r) => r.name === this.chosen);
	}

	// Whether the route speaks in whatever name it is given, as a provider's does, having no voices to list
	get named(): boolean {
		const r = this.route;
		return this.chosen !== browserVoice && !r?.family?.id && !r?.presets.length;
	}

	// The voice a request to the chosen route names: the one picked while the route can speak it, else none, which
	// the gateway answers in its default voice or the one it holds for this account
	get spoken(): string {
		const picked = this.voice.trim();
		if (this.named) return picked || defaultVoice;
		if (!picked) return '';
		const route = this.route;
		if (route?.presets.includes(picked)) return picked;
		const held = this.kept.find((v) => v.name === picked);
		return held && !held.error && (!held.model || held.model === this.chosen) ? picked : '';
	}

	// Lists what speaks, what transcribes and the voices kept, quietly: the page works without them
	async load(): Promise<void> {
		try {
			const [routes, voices] = await Promise.all([rpc.voices.listSpeechRoutes({}), rpc.voices.listVoices({})]);
			this.speech = routes.speech;
			this.transcription = routes.transcription;
			this.defaults = { speech: routes.defaultSpeech, transcription: routes.defaultTranscription, voice: routes.defaultVoice };
			this.kept = voices.voices;
		} catch {
			return;
		}
	}

	toggle(turn: ChatTurn): void {
		if (this.playing === turn.id) this.stop();
		else void this.read(turn);
	}

	async read(turn: ChatTurn): Promise<void> {
		this.stop();
		const run = this.#run;
		try {
			await this.#read(turn, run);
		} catch (err) {
			if (run !== this.#run || isCancel(err)) return;
			this.stop();
			toast.error('Reading aloud failed', reason(err));
		}
	}

	stop(): void {
		this.#run++;
		this.#abort?.abort();
		this.#abort = undefined;
		this.#player?.stop();
		this.#player = undefined;
		// Stopped part way through an answer still being written, the rest of that answer stays unread
		if (this.#following) this.#dropped = true;
		this.#following = false;
		this.#draining = false;
		this.#taken = 0;
		this.#line = Promise.resolve();
		this.#slots = 0;
		this.#waiting.splice(0).forEach((go) => go());
		if (typeof speechSynthesis !== 'undefined') speechSynthesis.cancel();
		this.playing = '';
	}

	async #read(turn: ChatTurn, run: number): Promise<void> {
		const words = speakable(turn.text);
		if (!words) return;
		this.playing = turn.id;
		if (!this.source && this.routes === undefined) this.routes = (await listModels()).filter(speaks).map((m) => m.id);
		if (run !== this.#run) return;
		const route = this.chosen;
		if (route === browserVoice) return this.#say(sentences(words), run, true);
		// One request for the whole answer: the gateway speaks it a few sentences at a time and each plays as it lands
		const abort = new AbortController();
		this.#abort = abort;
		const player = new PcmPlayer();
		this.#player = player;
		for await (const { samples, rate } of speak({ model: route, input: words, voice: this.spoken }, abort.signal)) {
			if (run !== this.#run) return;
			player.push(samples, rate);
		}
		player.end();
		await player.done;
		if (run === this.#run) this.stop();
	}

	// A new answer is starting: whatever was said of the last one's reading being stopped no longer holds
	begin(): void {
		this.#dropped = false;
		if (!this.#following) this.#taken = 0;
	}

	// Reads an answer aloud while it is being written. Called with the answer so far each time it grows, and with
	// the turn it became once it is whole. Each sentence is spoken as soon as the next one has begun
	follow(text: string, turn?: ChatTurn): void {
		if (this.#dropped) {
			if (turn) this.#dropped = false;
			return;
		}
		// An answer that came whole is read as any turn is, in one request
		if (turn && !this.#following) {
			if (this.#draining) this.#line = this.#line.then(() => this.read(turn));
			else void this.read(turn);
			return;
		}
		const words = speakable(text);
		const sofar = whole(words);
		if (!this.#following) {
			if (sofar.length === 0) return;
			// The answer before this one, when its last words are still sounding, is let finish
			if (!this.#draining) this.stop();
			this.#following = true;
			this.playing = writing;
		}
		// An answer that starts over, as after a tool ran, is read from its new start
		if (sofar.length < this.#taken) this.#taken = 0;
		const fresh = turn ? sentences(words.slice(sofar.slice(0, this.#taken).join(' ').length).replace(/^[\s.!?]+/, '')) : sofar.slice(this.#taken);
		this.#taken = sofar.length;
		if (turn) this.playing = turn.id;
		const run = this.#run;
		if (this.chosen === browserVoice) {
			try {
				this.#say(fresh, run, !!turn);
			} catch (err) {
				this.stop();
				toast.error('Reading aloud failed', reason(err));
				return;
			}
		} else {
			for (const sentence of fresh) this.#queue(sentence, run);
		}
		if (!turn) return;
		this.#following = false;
		this.#taken = 0;
		if (this.chosen === browserVoice) return;
		// The end of the answer is the end of the reading once the last of it has sounded, unless another answer took
		// up where this one ended
		this.#draining = true;
		this.#line = this.#line.then(async () => {
			if (run !== this.#run) return;
			await this.#player?.idle();
			if (run !== this.#run) return;
			this.#draining = false;
			if (!this.#following) this.stop();
		});
	}

	// Asks for one sentence's audio now, a few at a time, and plays it after the ones asked for before it
	#queue(sentence: string, run: number): void {
		const route = this.chosen;
		const voice = this.spoken;
		this.#abort ??= new AbortController();
		const signal = this.#abort.signal;
		const clip = (async () => {
			if (this.#slots >= ahead) await new Promise<void>((go) => this.#waiting.push(go));
			this.#slots++;
			const chunks: { samples: Float32Array; rate: number }[] = [];
			try {
				if (run !== this.#run) return chunks;
				for await (const chunk of speak({ model: route, input: sentence, voice }, signal)) chunks.push(chunk);
				return chunks;
			} finally {
				this.#slots--;
				this.#waiting.shift()?.();
			}
		})();
		clip.catch(() => undefined);
		this.#line = this.#line.then(async () => {
			if (run !== this.#run) return;
			try {
				const chunks = await clip;
				if (run !== this.#run) return;
				this.#player ??= new PcmPlayer();
				for (const c of chunks) this.#player.push(c.samples, c.rate);
			} catch (err) {
				if (run !== this.#run || isCancel(err)) return;
				this.stop();
				toast.error('Reading aloud failed', reason(err));
			}
		});
	}

	#say(parts: string[], run: number, last: boolean): void {
		if (typeof speechSynthesis === 'undefined') throw new Error('this browser has no voices of its own and no speech route is running');
		const voice = this.voices.find((v) => v.voiceURI === this.browser);
		for (const [i, part] of parts.entries()) {
			const u = new SpeechSynthesisUtterance(part);
			u.volume = this.volume;
			if (voice) {
				u.voice = voice;
				u.lang = voice.lang;
			}
			if (last && i === parts.length - 1) {
				u.onend = () => {
					if (run === this.#run) this.stop();
				};
			}
			u.onerror = (e) => {
				if (run !== this.#run || e.error === 'interrupted' || e.error === 'canceled') return;
				this.stop();
				toast.error('Reading aloud failed', `the browser's voice answered ${e.error}`);
			};
			speechSynthesis.speak(u);
		}
		if (last && parts.length === 0 && !speechSynthesis.speaking && !speechSynthesis.pending) this.stop();
	}
}

// What is playing while the answer being read has no turn yet
export const writing = 'writing';

export const voice = new Voice();
