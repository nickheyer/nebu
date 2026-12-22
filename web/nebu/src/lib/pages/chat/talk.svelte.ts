import { failure } from '#lib/api/gateway.js';
import { base64Of, bytesOf, floats, loudness, Microphone, PcmPlayer } from '#lib/audio/pcm.js';

// The rate a call's audio crosses at, both ways, and how much of the microphone one event carries
const rate = 24_000;
const frameMs = 100;

// Names the events that cut an answer back, so a refusal of one is known for what it is
const cutEvent = 'cut';

export type CallPhase = 'connecting' | 'listening' | 'hearing' | 'thinking' | 'speaking';

export const phaseLabel: Record<CallPhase, string> = {
	connecting: 'Connecting',
	listening: 'Listening',
	hearing: 'Listening',
	thinking: 'Thinking',
	speaking: 'Speaking'
};

export type CallSetup = {
	model: string;
	// Each empty for the gateway's own pick: the voice answers are spoken in, the route that speaks them, the route
	// that writes out what is said, and what the model is told before the conversation
	voice: string;
	speak: string;
	listen: string;
	instructions: string;
	// What was said before the call, so the model carries on from it
	history: { role: 'user' | 'assistant'; text: string }[];
	// When true, instructs the gateway to keep no trace or log for this call
	ghost?: boolean;
};

// What a call tells the page it is part of
export type CallHooks = {
	// What the person was heard to say
	heard: (text: string) => void;
	// The words of the answer being spoken so far, by the item they belong to
	words: (item: string, text: string) => void;
	// An answer as it stands once it ended, said again when it is cut back to what was heard of it
	settled: (item: string, text: string) => void;
	failed: (message: string) => void;
	ended: () => void;
};

type Event = {
	type: string;
	delta?: string;
	transcript?: string;
	item_id?: string;
	item?: { id: string; content?: { transcript?: string; text?: string }[] };
	error?: { message?: string; code?: string; event_id?: string };
	response?: { status?: string; status_details?: { reason?: string; error?: { message?: string } } };
};

// A spoken conversation with a model over the gateway's realtime path: the microphone out, its answers in, and
// talking over an answer stopping it where it was
export class Call {
	on = $state(false);
	phase = $state<CallPhase>('connecting');
	muted = $state(false);
	// How loud whoever is making sound is, from nothing to one
	level = $state(0);
	seconds = $state(0);
	#ws: WebSocket | undefined;
	#ctx: AudioContext | undefined;
	#mic = new Microphone();
	#player: PcmPlayer | undefined;
	#hooks: CallHooks | undefined;
	// The answer being spoken: its item, its words so far, whether the model is still making it
	#item = '';
	#words = '';
	#answering = false;
	// The item whose words are being fetched again after it was cut short, and how many seconds of the answer's audio
	// have arrived
	#cut = '';
	#cutWords = '';
	#arrived = 0;
	#voice = 0;
	#timer: ReturnType<typeof setInterval> | undefined;
	#frame = 0;

	async start(setup: CallSetup, hooks: CallHooks): Promise<void> {
		if (this.on) return;
		this.on = true;
		this.phase = 'connecting';
		this.muted = false;
		this.seconds = 0;
		this.#hooks = hooks;
		try {
			// The context is made inside the press that started the call, which is when a browser lets one sound
			try {
				this.#ctx = new AudioContext({ sampleRate: rate, latencyHint: 'interactive' });
			} catch {
				this.#ctx = new AudioContext({ latencyHint: 'interactive' });
			}
			const params = new URLSearchParams({ model: setup.model });
			if (setup.ghost) params.set('ghost', '1');
			const path = `/v1/realtime?${params.toString()}`;
			// A socket that fails to open says nothing of why, so the path is asked plainly first: it answers that it
			// wants a socket when all is well, and with the reason when it is not
			const probe = await fetch(path, { credentials: 'same-origin', headers: setup.ghost ? { 'X-Nebu-Ghost': '1' } : undefined });
			if (probe.status !== 426) throw await failure(probe, '', setup.ghost);
			await this.#mic.open(this.#ctx, rate, frameMs, (frame) => this.#send(frame));
			this.#player = new PcmPlayer(this.#ctx);
			await this.#open(path, setup);
		} catch (err) {
			this.#close();
			throw err;
		}
		this.phase = 'listening';
		this.#timer = setInterval(() => this.seconds++, 1000);
		const meter = () => {
			this.level = Math.max(this.#player?.level ?? 0, this.#voice);
			this.#voice *= 0.85;
			this.#frame = requestAnimationFrame(meter);
		};
		this.#frame = requestAnimationFrame(meter);
	}

	#open(path: string, setup: CallSetup): Promise<void> {
		return new Promise((opened, refused) => {
			const ws = new WebSocket(`${location.protocol === 'https:' ? 'wss' : 'ws'}://${location.host}${path}`, ['realtime']);
			this.#ws = ws;
			let live = false;
			ws.onopen = () => {
				live = true;
				const input = setup.listen ? { transcription: { model: setup.listen } } : {};
				const output: Record<string, string> = {};
				if (setup.voice) output['voice'] = setup.voice;
				if (setup.speak) output['model'] = setup.speak;
				this.#event({ type: 'session.update', session: { instructions: setup.instructions || undefined, audio: { input, output } } });
				for (const turn of setup.history) {
					this.#event({ type: 'conversation.item.create', item: { type: 'message', role: turn.role, content: [{ type: turn.role === 'user' ? 'input_text' : 'output_text', text: turn.text }] } });
				}
				opened();
			};
			ws.onmessage = (e) => {
				if (typeof e.data === 'string') this.#take(JSON.parse(e.data) as Event);
			};
			ws.onerror = () => {
				if (!live) refused(new Error('could not start the call. The gateway may have reached its concurrent call limit.'));
			};
			ws.onclose = (e) => {
				if (!live || !this.on) return;
				if (e.code !== 1000) this.#hooks?.failed(e.code === 1012 ? 'The gateway restarted and the call ended' : e.reason ? `The call ended: ${e.reason}` : 'The call was cut off');
				this.end();
			};
		});
	}

	#event(event: Record<string, unknown>): void {
		if (this.#ws?.readyState === WebSocket.OPEN) this.#ws.send(JSON.stringify(event));
	}

	#send(frame: Int16Array): void {
		if (this.muted || this.phase === 'connecting') return;
		this.#voice = Math.max(this.#voice, loudness(frame));
		this.#event({ type: 'input_audio_buffer.append', audio: base64Of(new Uint8Array(frame.buffer, frame.byteOffset, frame.byteLength)) });
	}

	#take(ev: Event): void {
		const hooks = this.#hooks;
		if (!hooks) return;
		switch (ev.type) {
			case 'input_audio_buffer.speech_started':
				// Speaking while it speaks stops it there, the conversation keeping what was heard of the answer
				this.#silence();
				this.phase = 'hearing';
				break;
			case 'input_audio_buffer.speech_stopped':
				this.phase = 'thinking';
				break;
			case 'conversation.item.input_audio_transcription.completed':
				if (ev.transcript?.trim()) hooks.heard(ev.transcript.trim());
				break;
			case 'conversation.item.input_audio_transcription.failed':
				hooks.failed(`Transcription failed: ${ev.error?.message ?? 'no reason given'}`);
				this.#rest();
				break;
			case 'conversation.item.deleted':
				// A turn in which nothing was said is no turn
				if (this.phase === 'thinking' && !this.#answering) this.#rest();
				break;
			case 'response.created':
				this.#answering = true;
				this.#item = '';
				this.#words = '';
				this.#arrived = 0;
				this.phase = 'thinking';
				break;
			case 'response.output_item.added':
				if (ev.item?.id && !this.#item && ev.item.id !== this.#cut) this.#item = ev.item.id;
				break;
			case 'response.output_audio_transcript.delta':
			case 'response.output_text.delta':
				this.#item = ev.item_id ?? this.#item;
				this.#words += ev.delta ?? '';
				hooks.words(this.#item, this.#words);
				break;
			case 'response.output_audio.delta':
				if (!this.#item && this.#answering && ev.item_id && ev.item_id !== this.#cut) {
					this.#item = ev.item_id;
				}
				if (ev.delta && (!ev.item_id || ev.item_id === this.#item)) {
					const samples = floats(bytesOf(ev.delta));
					this.#arrived += samples.length / rate;
					this.#player?.push(samples, rate);
					this.phase = 'speaking';
				}
				break;
			case 'response.done': {
				this.#answering = false;
				if (this.#words && this.#item !== this.#cut) hooks.settled(this.#item, this.#words);
				if (ev.response?.status === 'failed') hooks.failed(ev.response.status_details?.error?.message ?? 'The answer failed');
				this.#rest();
				break;
			}
			case 'conversation.item.retrieved':
				if (ev.item?.id === this.#cut) {
					hooks.settled(this.#cut, ev.item.content?.[0]?.transcript ?? ev.item.content?.[0]?.text ?? '');
					this.#cut = '';
				}
				break;
			case 'error':
				// Cutting an answer back is tried whenever it is talked over, and an answer of which nothing was kept has
				// nothing to cut
				if (ev.error?.event_id === cutEvent) {
					if (this.#cut) hooks.settled(this.#cut, this.#cutWords);
					this.#cut = '';
				} else if (ev.error?.code !== 'response_cancel_not_active') {
					hooks.failed(ev.error?.message ?? 'Call error');
				}
				break;
		}
	}

	// Goes back to listening once what is left of the answer has sounded
	#rest(): void {
		const player = this.#player;
		if (!player?.sounding) {
			if (this.phase !== 'hearing') this.phase = 'listening';
			return;
		}
		void player.idle().then(() => {
			if (this.on && this.phase === 'speaking' && !this.#answering) this.phase = 'listening';
		});
	}

	// Stops the answer where it is and cuts it back, in the conversation, to what had sounded of it
	#silence(): void {
		const player = this.#player;
		if (!player || (!player.sounding && !this.#answering)) return;
		// What sounded of the answer is what arrived of it less what was still waiting to
		const played = Math.max(0, this.#arrived - player.pending);
		player.flush();
		if (this.#answering) this.#event({ type: 'response.cancel' });
		if (!this.#item) return;
		this.#cut = this.#item;
		this.#cutWords = this.#words;
		this.#event({ type: 'conversation.item.truncate', event_id: cutEvent, item_id: this.#item, content_index: 0, audio_end_ms: Math.floor(played * 1000) });
		this.#event({ type: 'conversation.item.retrieve', event_id: cutEvent, item_id: this.#item });
	}

	// Stops the answer being spoken, as talking over it does
	interrupt(): void {
		this.#silence();
		if (this.phase === 'speaking' || this.phase === 'thinking') this.phase = 'listening';
	}

	// Says something typed, answered aloud as something spoken is
	say(text: string): void {
		this.#silence();
		this.#event({ type: 'conversation.item.create', item: { type: 'message', role: 'user', content: [{ type: 'input_text', text }] } });
		this.#event({ type: 'response.create' });
		this.phase = 'thinking';
	}

	end(): void {
		if (!this.on) return;
		const hooks = this.#hooks;
		this.#close();
		hooks?.ended();
	}

	#close(): void {
		this.on = false;
		clearInterval(this.#timer);
		cancelAnimationFrame(this.#frame);
		this.#mic.close();
		this.#player?.stop();
		this.#player = undefined;
		const ws = this.#ws;
		this.#ws = undefined;
		if (ws) {
			ws.onclose = ws.onerror = ws.onmessage = null;
			if (ws.readyState === WebSocket.OPEN || ws.readyState === WebSocket.CONNECTING) ws.close(1000);
		}
		void this.#ctx?.close();
		this.#ctx = undefined;
		this.#hooks = undefined;
		this.#item = this.#words = this.#cut = this.#cutWords = '';
		this.#answering = false;
		this.level = 0;
	}
}
