// Sound the page plays and records as samples: the one audio context, a player that takes samples as they arrive,
// and the microphone as a stream of them

let shared: AudioContext | undefined;

// The page's audio context, made at its first use, which a browser allows once the person has pressed something
export function audioContext(): AudioContext {
	if (!shared || shared.state === 'closed') shared = new AudioContext({ latencyHint: 'interactive' });
	if (shared.state === 'suspended') void shared.resume();
	return shared;
}

// Signed 16 bit samples, low byte first, as the numbers the browser plays
export function floats(pcm: Uint8Array): Float32Array {
	const view = new DataView(pcm.buffer, pcm.byteOffset, pcm.byteLength - (pcm.byteLength % 2));
	const out = new Float32Array(view.byteLength / 2);
	for (let i = 0; i < out.length; i++) out[i] = view.getInt16(i * 2, true) / 0x8000;
	return out;
}

export function base64Of(bytes: Uint8Array): string {
	let bin = '';
	for (let i = 0; i < bytes.length; i += 0x8000) bin += String.fromCharCode(...bytes.subarray(i, i + 0x8000));
	return btoa(bin);
}

export function bytesOf(base64: string): Uint8Array {
	const bin = atob(base64);
	const out = new Uint8Array(bin.length);
	for (let i = 0; i < bin.length; i++) out[i] = bin.charCodeAt(i);
	return out;
}

// A mono 16 bit WAV file of samples
export function wavOf(samples: Float32Array | Int16Array, rate: number): Blob {
	const n = samples.length;
	const out = new DataView(new ArrayBuffer(44 + n * 2));
	const tag = (at: number, s: string) => {
		for (let i = 0; i < s.length; i++) out.setUint8(at + i, s.charCodeAt(i));
	};
	tag(0, 'RIFF');
	out.setUint32(4, 36 + n * 2, true);
	tag(8, 'WAVE');
	tag(12, 'fmt ');
	out.setUint32(16, 16, true);
	out.setUint16(20, 1, true);
	out.setUint16(22, 1, true);
	out.setUint32(24, rate, true);
	out.setUint32(28, rate * 2, true);
	out.setUint16(32, 2, true);
	out.setUint16(34, 16, true);
	tag(36, 'data');
	out.setUint32(40, n * 2, true);
	if (samples instanceof Int16Array) {
		for (let i = 0; i < n; i++) out.setInt16(44 + i * 2, samples[i]!, true);
	} else {
		for (let i = 0; i < n; i++) {
			const s = Math.max(-1, Math.min(1, samples[i]!));
			out.setInt16(44 + i * 2, s < 0 ? s * 0x8000 : s * 0x7fff, true);
		}
	}
	return new Blob([out], { type: 'audio/wav' });
}

// Any recording the browser can decode, as one channel of samples at a rate
export async function decode(clip: Blob, rate: number): Promise<Float32Array> {
	const decoded = await new OfflineAudioContext(1, 1, rate).decodeAudioData(await clip.arrayBuffer());
	const mono = new Float32Array(decoded.length);
	for (let c = 0; c < decoded.numberOfChannels; c++) {
		const ch = decoded.getChannelData(c);
		for (let i = 0; i < mono.length; i++) mono[i]! += ch[i]! / decoded.numberOfChannels;
	}
	return mono;
}

// Plays samples as they arrive, each run starting where the one before it ends
// How loud everything the page speaks is played, from nothing to one. One setting kept by the browser, since every
// player on the page is heard by the one listener
const volumeKey = 'nebu.chat.voice.volume';
const outputs = new Set<GainNode>();

function keptVolume(): number {
	try {
		const kept: unknown = JSON.parse(localStorage.getItem(volumeKey) ?? '1');
		return typeof kept === 'number' && kept >= 0 && kept <= 1 ? kept : 1;
	} catch {
		return 1;
	}
}

let loud = keptVolume();
let ghostVolume = false;

export function volume(): number {
	return loud;
}

// Changes how loud speech is played, what is sounding now with it
export function setVolume(to: number): void {
	loud = Math.min(1, Math.max(0, to));
	for (const out of outputs) out.gain.value = loud;
	if (ghostVolume) return;
	try {
		localStorage.setItem(volumeKey, JSON.stringify(loud));
	} catch {
		return;
	}
}

// Freezes volume writes to localStorage while ghost mode is active, reverting to the cached volume when leaving it
export function setVolumeGhost(on: boolean): number {
	ghostVolume = on;
	if (!on) {
		loud = keptVolume();
		for (const out of outputs) out.gain.value = loud;
	}
	return loud;
}

export class PcmPlayer {
	// Settles once everything pushed has sounded, or the player was stopped
	readonly done: Promise<void>;
	#ctx: AudioContext;
	#out: GainNode;
	// What turns the sound down on its way out, after the meter has read it
	#volume: GainNode;
	#meter: AnalyserNode;
	#levels: Float32Array<ArrayBuffer>;
	#live = new Set<AudioBufferSourceNode>();
	#next = 0;
	#began = 0;
	#queued = 0;
	#ended = false;
	#settle: () => void = () => {};

	constructor(ctx: AudioContext = audioContext()) {
		this.#ctx = ctx;
		this.#out = ctx.createGain();
		this.#meter = ctx.createAnalyser();
		this.#meter.fftSize = 512;
		this.#levels = new Float32Array(this.#meter.fftSize);
		this.#volume = ctx.createGain();
		this.#volume.gain.value = loud;
		outputs.add(this.#volume);
		this.#out.connect(this.#meter);
		this.#out.connect(this.#volume);
		this.#volume.connect(ctx.destination);
		this.done = new Promise((settle) => (this.#settle = settle));
	}

	push(samples: Float32Array, rate: number): void {
		if (this.#ended || samples.length === 0) return;
		const buffer = this.#ctx.createBuffer(1, samples.length, rate);
		buffer.getChannelData(0).set(samples);
		const source = this.#ctx.createBufferSource();
		source.buffer = buffer;
		source.connect(this.#out);
		const now = this.#ctx.currentTime;
		// A run that arrives after the last one ended starts a moment from now, so its first samples are not lost
		if (this.#next < now + 0.03) {
			this.#next = now + 0.03;
			if (this.#live.size === 0) {
				this.#began = this.#next;
				this.#queued = 0;
			}
		}
		source.start(this.#next);
		this.#next += buffer.duration;
		this.#queued += buffer.duration;
		this.#live.add(source);
		source.onended = () => {
			this.#live.delete(source);
			if (this.#live.size > 0) return;
			this.#quiet.splice(0).forEach((go) => go());
			if (this.#closing) this.#finish();
		};
	}

	#quiet: (() => void)[] = [];

	// Settles once nothing pushed is left to sound, the player staying ready for more
	idle(): Promise<void> {
		if (this.#live.size === 0) return Promise.resolve();
		return new Promise((go) => this.#quiet.push(go));
	}

	#closing = false;

	// No more is coming: what was pushed plays out
	end(): void {
		this.#closing = true;
		if (this.#live.size === 0) this.#finish();
	}

	// Seconds of the run now playing that have sounded
	get played(): number {
		return Math.max(0, Math.min(this.#queued, this.#ctx.currentTime - this.#began));
	}

	// Seconds pushed that have yet to sound
	get pending(): number {
		return this.#live.size === 0 ? 0 : Math.max(0, this.#next - this.#ctx.currentTime);
	}

	// Whether anything pushed has yet to sound
	get sounding(): boolean {
		return this.#live.size > 0;
	}

	// How loud what is playing is right now, from nothing to one
	get level(): number {
		if (this.#live.size === 0) return 0;
		this.#meter.getFloatTimeDomainData(this.#levels);
		let sum = 0;
		for (const v of this.#levels) sum += v * v;
		return Math.min(1, Math.sqrt(sum / this.#levels.length) * 4);
	}

	// Drops what has not sounded and falls quiet at once, ready for more
	flush(): void {
		for (const source of this.#live) {
			source.onended = null;
			try {
				source.stop();
			} catch {
				continue;
			}
		}
		this.#live.clear();
		this.#next = 0;
		this.#queued = 0;
		this.#quiet.splice(0).forEach((go) => go());
	}

	stop(): void {
		this.flush();
		this.#finish();
	}

	#finish(): void {
		if (this.#ended) return;
		this.#ended = true;
		this.#out.disconnect();
		this.#volume.disconnect();
		outputs.delete(this.#volume);
		this.#settle();
	}
}

const tap = `
class NebuTap extends AudioWorkletProcessor {
	constructor(options) {
		super();
		this.step = sampleRate / options.processorOptions.rate;
		this.out = new Int16Array(options.processorOptions.frame);
		this.fill = 0;
		this.at = 0;
		this.sum = 0;
		this.count = 0;
	}
	process(inputs) {
		const channel = inputs[0] && inputs[0][0];
		if (!channel) return true;
		for (let i = 0; i < channel.length; i++) {
			this.sum += channel[i];
			this.count++;
			this.at++;
			if (this.at < this.step) continue;
			this.at -= this.step;
			const s = Math.max(-1, Math.min(1, this.sum / this.count));
			this.sum = 0;
			this.count = 0;
			this.out[this.fill++] = s < 0 ? s * 0x8000 : s * 0x7fff;
			if (this.fill === this.out.length) {
				this.port.postMessage(this.out.slice());
				this.fill = 0;
			}
		}
		return true;
	}
}
registerProcessor('nebu-tap', NebuTap);
`;

export const canListen = typeof navigator !== 'undefined' && typeof navigator.mediaDevices?.getUserMedia === 'function' && typeof AudioWorkletNode !== 'undefined';

// The microphone as frames of 16 bit samples at a rate, with the browser's echo cancelling on so that what the page
// plays is not heard back
export class Microphone {
	#stream: MediaStream | undefined;
	#source: MediaStreamAudioSourceNode | undefined;
	#node: AudioWorkletNode | undefined;
	#url = '';

	// Opens the microphone, calling back with each frame until it is closed
	async open(ctx: AudioContext, rate: number, frameMs: number, onframe: (frame: Int16Array) => void): Promise<void> {
		this.#stream = await navigator.mediaDevices.getUserMedia({ audio: { echoCancellation: true, noiseSuppression: true, autoGainControl: true, channelCount: 1 } });
		try {
			this.#url = URL.createObjectURL(new Blob([tap], { type: 'text/javascript' }));
			await ctx.audioWorklet.addModule(this.#url);
			this.#source = ctx.createMediaStreamSource(this.#stream);
			this.#node = new AudioWorkletNode(ctx, 'nebu-tap', { numberOfInputs: 1, numberOfOutputs: 0, channelCount: 1, processorOptions: { rate, frame: Math.round((rate * frameMs) / 1000) } });
			this.#node.port.onmessage = (e: MessageEvent<Int16Array>) => onframe(e.data);
			this.#source.connect(this.#node);
		} catch (err) {
			this.close();
			throw err;
		}
	}

	close(): void {
		if (this.#node) this.#node.port.onmessage = null;
		this.#source?.disconnect();
		this.#stream?.getTracks().forEach((t) => t.stop());
		if (this.#url) URL.revokeObjectURL(this.#url);
		this.#stream = this.#source = this.#node = undefined;
		this.#url = '';
	}
}

// How loud a frame of samples is, from nothing to one
export function loudness(frame: Int16Array): number {
	let sum = 0;
	for (const v of frame) sum += v * v;
	return Math.min(1, (Math.sqrt(sum / Math.max(1, frame.length)) / 0x8000) * 4);
}
