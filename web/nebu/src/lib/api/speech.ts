import { failure } from '#lib/api/gateway.js';
import { floats } from '#lib/audio/pcm.js';

// Speech from text as it is written, over the gateway socket. The gateway cuts the text into sentences.

const path = '/v1/audio/speech/stream';

// How a stream speaks. An empty model is the voice or default route, an empty voice the default voice.
export type SpeechSetup = {
	model?: string;
	voice?: string;
	language?: string;
	instructions?: string;
	speed?: number;
	// The text is a model's answer: its reasoning, code, tables and markup are left unsaid
	markdown?: boolean;
	// When true, instructs the gateway to keep no trace or log for this stream
	ghost?: boolean;
};

export type SpeechHooks = {
	// Samples of the sentence being said, in the order they are to be heard
	audio: (samples: Float32Array, rate: number) => void;
	// A sentence starts: the words its audio says
	saying?: (text: string, utterance: number) => void;
	// Everything of an utterance has arrived
	done: (utterance: number) => void;
	// The stream cannot go on, with the gateway's reason
	failed: (reason: string) => void;
};

type Event = { type: string; message?: string; utterance_index?: number; sentence_text?: string; sample_rate?: number };

export class SpeechStream {
	#ws: WebSocket | undefined;
	#hooks: SpeechHooks;
	// What was written before the socket opened, sent in order once it has
	#queued: string[] = [];
	#live = false;
	#closed = false;
	#rate = 24000;
	// A sample is two bytes, and a frame may end between them
	#held: number | undefined;
	// How many utterances were flushed, the next one's number
	#utterances = 0;
	#ghost = false;

	constructor(setup: SpeechSetup, hooks: SpeechHooks) {
		this.#hooks = hooks;
		this.#ghost = setup.ghost ?? false;
		this.#send({
			type: 'session.config',
			model: setup.model || undefined,
			voice: setup.voice || undefined,
			language: setup.language || undefined,
			instructions: setup.instructions || undefined,
			speed: setup.speed || undefined,
			response_format: 'pcm',
			stream_audio: true,
			split_granularity: 'sentence',
			input_format: setup.markdown ? 'markdown' : 'text',
			// Sent only a little ahead of where playing it has got to, so stopping costs a sentence or two
			paced: true
		});
		void this.#open();
	}

	// More of the text
	write(text: string): void {
		if (text) this.#send({ type: 'input.text', text });
	}

	// Ends the utterance: the rest of it is spoken, and done is called with the number returned once it has all
	// arrived. The stream stays open for the next.
	flush(): number {
		this.#send({ type: 'input.done' });
		return this.#utterances++;
	}

	// Ends the stream at once, whatever was still to be said
	close(): void {
		this.#closed = true;
		this.#queued = [];
		const ws = this.#ws;
		this.#ws = undefined;
		if (ws && ws.readyState <= WebSocket.OPEN) ws.close(1000);
	}

	#send(event: Record<string, unknown>): void {
		if (this.#closed) return;
		const raw = JSON.stringify(event);
		if (this.#live && this.#ws?.readyState === WebSocket.OPEN) this.#ws.send(raw);
		else this.#queued.push(raw);
	}

	#fail(reason: string): void {
		if (this.#closed) return;
		this.close();
		this.#hooks.failed(reason);
	}

	async #open(): Promise<void> {
		const target = this.#ghost ? `${path}?ghost=1` : path;
		try {
			// A socket that fails to open gives no reason, so the path is fetched plainly first for one
			const probe = await fetch(target, { credentials: 'same-origin', headers: this.#ghost ? { 'X-Nebu-Ghost': '1' } : undefined });
			if (probe.status !== 426) throw await failure(probe, '', this.#ghost);
		} catch (err) {
			return this.#fail(err instanceof Error ? err.message : String(err));
		}
		if (this.#closed) return;
		const ws = new WebSocket(`${location.protocol === 'https:' ? 'wss' : 'ws'}://${location.host}${target}`);
		ws.binaryType = 'arraybuffer';
		this.#ws = ws;
		ws.onopen = () => {
			this.#live = true;
			for (const raw of this.#queued.splice(0)) ws.send(raw);
		};
		ws.onmessage = (e) => {
			if (this.#closed) return;
			if (typeof e.data === 'string') this.#take(JSON.parse(e.data) as Event);
			else this.#samples(new Uint8Array(e.data as ArrayBuffer));
		};
		ws.onerror = () => {
			if (!this.#live) this.#fail('the speech socket could not be opened');
		};
		ws.onclose = (e) => {
			if (this.#closed) return;
			this.#fail(e.code === 1012 ? 'the gateway restarted' : e.reason ? `the speech socket closed: ${e.reason}` : 'the speech socket was cut off');
		};
	}

	#take(ev: Event): void {
		switch (ev.type) {
			case 'audio.start':
				this.#rate = ev.sample_rate || this.#rate;
				this.#held = undefined;
				this.#hooks.saying?.(ev.sentence_text ?? '', ev.utterance_index ?? 0);
				break;
			case 'session.done':
				this.#hooks.done(ev.utterance_index ?? 0);
				break;
			case 'error':
				this.#fail(ev.message || 'the gateway gave no reason');
				break;
		}
	}

	#samples(bytes: Uint8Array): void {
		if (this.#held !== undefined) {
			const joined = new Uint8Array(bytes.length + 1);
			joined[0] = this.#held;
			joined.set(bytes, 1);
			bytes = joined;
			this.#held = undefined;
		}
		if (bytes.length % 2) {
			this.#held = bytes[bytes.length - 1];
			bytes = bytes.subarray(0, bytes.length - 1);
		}
		if (bytes.length) this.#hooks.audio(floats(bytes), this.#rate);
	}
}
