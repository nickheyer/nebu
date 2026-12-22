// The gateway's HTTP surface the chat page talks to, chat completions in three dialects, images, videos and models
import { rpc } from '#lib/api/transport.js';
import { floats } from '#lib/audio/pcm.js';

export type Dialect = 'openai' | 'anthropic' | 'ollama';

export type ToolDef = { name: string; description: string; schema: string };

export type ChatMessage = {
	role: 'system' | 'user' | 'assistant' | 'tool';
	text: string;
	// Data URLs of images attached to a user turn
	images?: string[];
	audio?: string[];
	toolCalls?: { id: string; name: string; arguments: string }[];
	toolCallId?: string;
};

export type ChatParams = {
	model: string;
	dialect: Dialect;
	system: string;
	stream: boolean;
	temperature?: number;
	topP?: number;
	topK?: number;
	maxTokens?: number;
	stop: string[];
	seed?: number;
	tools: ToolDef[];
	// Tool servers the gateway runs itself, by name
	toolServers: string[];
	mutatingTools: boolean;
	// How hard the model is asked to reason before it answers, the route's own default when empty
	effort?: string;
	// Explicit thinking toggle when enabled/disabled separately from reasoning_effort
	thinking?: boolean;
	// When true, instructs the gateway to keep no trace, log, or prompt pin
	ghost?: boolean;
};

export type StreamEvent =
	| { type: 'text'; text: string }
	| { type: 'reasoning'; text: string }
	| { type: 'tool_call'; index: number; id: string; name: string; arguments: string }
	| { type: 'usage'; prompt: number; completion: number }
	| { type: 'stop'; reason: string }
	| { type: 'trace'; id: string };

export type ModelEntry = {
	id: string;
	ready: boolean;
	capabilities: string[];
	inventory: { context_length: number; quantization: string; accelerator: string; modalities: string[]; throughput_class: string };
	// The reasoning effort levels the model takes, highest first, the level its provider lists as its default, its provider's word on a level, and whether thinking toggles on and off. Absent for a model that takes neither
	reasoning?: { supported_efforts?: string[]; default_effort?: string; descriptions?: Record<string, string>; toggle?: boolean };
	// What a model that makes images or videos takes to work from beside a prompt, image, video and audio, for each of the two it makes. Absent for any other model
	references?: { images?: string[]; videos?: string[] };
	// What a model that makes images or videos makes of a request that leaves a setting out, for each of the two it makes, as its runtime listed them. A setting the runtime listed no number for is absent, as is the whole for any other model
	defaults?: { images?: ImageDefaults; videos?: VideoDefaults };
};

// The size, steps and count of the images a model makes when a request names none
export type ImageDefaults = { width?: number; height?: number; steps?: number; n?: number };

// The size, steps, frames and frame rate of the video a model makes when a request names none, and the seconds those frames come to at that rate
export type VideoDefaults = { width?: number; height?: number; steps?: number; frames?: number; fps?: number; seconds?: number };

export class GatewayError extends Error {
	constructor(
		public status: number,
		message: string,
		// The trace of the request, when it was found by another way than the answer's own header
		public trace = ''
	) {
		super(message);
	}
}

// The names of the statuses a proxy answers with, which an HTTP/2 answer carries no reason phrase for
const statusNames: Record<number, string> = {
	413: 'Content Too Large',
	500: 'Internal Server Error',
	502: 'Bad Gateway',
	503: 'Service Unavailable',
	504: 'Gateway Timeout',
	520: 'Unknown Error',
	521: 'Web Server Is Down',
	522: 'Connection Timed Out',
	523: 'Origin Is Unreachable',
	524: 'A Timeout Occurred'
};

// What the gateway recorded of the request it gave an id, asked a few times while its trace is still being finished
async function recorded(requestId: string): Promise<{ id: string; error: string } | undefined> {
	for (let attempt = 0; attempt < 4; attempt++) {
		if (attempt > 0) await new Promise((done) => setTimeout(done, 200));
		try {
			const res = await rpc.gateway.listTraces({ query: requestId, limit: 1 });
			const trace = res.traces.find((t) => t.requestId === requestId);
			if (trace?.finishedAt) return { id: trace.id, error: trace.error };
		} catch {
			return undefined;
		}
	}
	return undefined;
}

// Why an answer failed, in the gateway's own words. A proxy in front of nebu answers some failures with a page of its
// own, as Cloudflare does every 502 and 504, the gateway's words and its trace header lost with them. That page is never
// shown: the request's id finds what nebu recorded of it, and failing that the status says who answered.
export async function failure(res: Response, requestId = '', ghost = false): Promise<GatewayError> {
	const text = await res.text();
	try {
		const body = JSON.parse(text) as { error?: { message?: string } | string };
		const msg = typeof body.error === 'string' ? body.error : body.error?.message;
		return new GatewayError(res.status, msg || text || res.statusText);
	} catch {
		const markup = /^\s*</.test(text) || (res.headers.get('Content-Type') ?? '').includes('html');
		if (!markup) return new GatewayError(res.status, text.trim() || res.statusText || `status ${res.status}`);
		const status = `${res.status} ${res.statusText || statusNames[res.status] || ''}`.trim();
		const own = requestId && !ghost ? await recorded(requestId) : undefined;
		if (own?.error) return new GatewayError(res.status, own.error, own.id);
		return new GatewayError(res.status, `${status}. A proxy returned its own error page instead of the nebu response.`, own?.id ?? '');
	}
}

export async function listModels(signal?: AbortSignal): Promise<ModelEntry[]> {
	const res = await fetch('/v1/models', { signal, credentials: 'same-origin' });
	if (!res.ok) throw await failure(res);
	const body = (await res.json()) as { data: ModelEntry[] };
	return body.data;
}

function parseSchema(s: string): unknown {
	try {
		return s ? JSON.parse(s) : { type: 'object', properties: {} };
	} catch {
		return { type: 'object', properties: {} };
	}
}

function dataUrlParts(url: string): { mediaType: string; data: string } {
	const m = /^data:([^;]+);base64,(.*)$/.exec(url);
	return { mediaType: m?.[1] ?? 'image/png', data: m?.[2] ?? '' };
}

export function audioFormat(mediaType: string): 'wav' | 'mp3' | undefined {
	const t = mediaType.toLowerCase().split(';')[0]?.trim() ?? '';
	if (t === 'audio/mpeg' || t === 'audio/mp3') return 'mp3';
	if (/^audio\/(x-)?wave?$|^audio\/vnd\.wave$/.test(t)) return 'wav';
	return undefined;
}

function inputAudio(url: string): { type: 'input_audio'; input_audio: { data: string; format: 'wav' | 'mp3' } } {
	const { mediaType, data } = dataUrlParts(url);
	return { type: 'input_audio', input_audio: { data, format: audioFormat(mediaType) ?? 'wav' } };
}

// The request body one dialect takes for the conversation so far
function body(p: ChatParams, messages: ChatMessage[]): { path: string; body: Record<string, unknown> } {
	if (p.dialect !== 'openai' && messages.some((m) => m.audio?.length)) throw new GatewayError(400, `The ${p.dialect === 'anthropic' ? 'Anthropic' : 'Ollama'} API does not support audio. Use the OpenAI API.`);
	switch (p.dialect) {
		case 'anthropic': {
			const msgs = messages
				.filter((m) => m.role !== 'system')
				.map((m) => {
					if (m.role === 'tool') return { role: 'user', content: [{ type: 'tool_result', tool_use_id: m.toolCallId, content: m.text }] };
					if (m.role === 'assistant' && m.toolCalls?.length) {
						const content: unknown[] = m.text ? [{ type: 'text', text: m.text }] : [];
						for (const c of m.toolCalls) content.push({ type: 'tool_use', id: c.id, name: c.name, input: parseSchema(c.arguments) });
						return { role: 'assistant', content };
					}
					if (m.images?.length) {
						return { role: m.role, content: [...m.images.map((u) => ({ type: 'image', source: { type: 'base64', ...dataUrlParts(u) } })), ...(m.text ? [{ type: 'text', text: m.text }] : [])] };
					}
					return { role: m.role, content: m.text };
				});
			return {
				path: '/v1/messages',
				body: {
					model: p.model,
					system: p.system || undefined,
					messages: msgs,
					max_tokens: p.maxTokens,
					thinking: p.thinking === false || p.effort === 'none' ? { type: 'disabled' } : p.thinking === true ? { type: 'enabled' } : undefined,
					output_config: p.thinking !== false && p.effort && p.effort !== 'none' ? { effort: p.effort } : undefined,
					stream: p.stream,
					temperature: p.temperature,
					top_p: p.topP,
					top_k: p.topK,
					stop_sequences: p.stop.length ? p.stop : undefined,
					tools: p.tools.length ? p.tools.map((t) => ({ name: t.name, description: t.description, input_schema: parseSchema(t.schema) })) : undefined
				}
			};
		}
		case 'ollama': {
			const msgs = [...(p.system ? [{ role: 'system', content: p.system }] : []), ...messages.map((m) => ({ role: m.role, content: m.text, images: m.images?.map((u) => dataUrlParts(u).data), tool_calls: m.toolCalls?.map((c) => ({ function: { name: c.name, arguments: parseSchema(c.arguments) } })) }))];
			return {
				path: '/api/chat',
				body: {
					model: p.model,
					messages: msgs,
					stream: p.stream,
					think: p.thinking === false || p.effort === 'none' ? false : p.thinking === true ? true : p.effort || undefined,
					options: { temperature: p.temperature, top_p: p.topP, top_k: p.topK, num_predict: p.maxTokens, stop: p.stop.length ? p.stop : undefined, seed: p.seed },
					tools: p.tools.length ? p.tools.map((t) => ({ type: 'function', function: { name: t.name, description: t.description, parameters: parseSchema(t.schema) } })) : undefined
				}
			};
		}
		default: {
			const msgs = [...(p.system ? [{ role: 'system', content: p.system }] : []), ...messages.map((m) => {
				if (m.role === 'tool') return { role: 'tool', tool_call_id: m.toolCallId, content: m.text };
				if (m.role === 'assistant' && m.toolCalls?.length) return { role: 'assistant', content: m.text || null, tool_calls: m.toolCalls.map((c) => ({ id: c.id, type: 'function', function: { name: c.name, arguments: c.arguments } })) };
				if (m.images?.length || m.audio?.length) return { role: m.role, content: [...(m.text ? [{ type: 'text', text: m.text }] : []), ...(m.images ?? []).map((u) => ({ type: 'image_url', image_url: { url: u } })), ...(m.audio ?? []).map(inputAudio)] };
				return { role: m.role, content: m.text };
			})];
			return {
				path: '/v1/chat/completions',
				body: {
					model: p.model,
					messages: msgs,
					stream: p.stream,
					stream_options: p.stream ? { include_usage: true } : undefined,
					temperature: p.temperature,
					top_p: p.topP,
					top_k: p.topK,
					max_tokens: p.maxTokens,
					stop: p.stop.length ? p.stop : undefined,
					seed: p.seed,
					reasoning_effort: p.effort || undefined,
					reasoning: p.thinking !== undefined ? { enabled: p.thinking } : undefined,
					tools: p.tools.length ? p.tools.map((t) => ({ type: 'function', function: { name: t.name, description: t.description, parameters: parseSchema(t.schema) } })) : undefined
				}
			};
		}
	}
}

function headers(p: ChatParams, approve: boolean): Record<string, string> {
	const h: Record<string, string> = { 'Content-Type': 'application/json' };
	if (p.toolServers.length) h['X-Nebu-Tools'] = p.toolServers.join(',');
	if (p.mutatingTools) h['X-Nebu-Tools-Mutating'] = 'true';
	if (approve) h['X-Nebu-Approve-Tools'] = 'all';
	if (p.ghost) h['X-Nebu-Ghost'] = '1';
	return h;
}

async function* lines(res: Response, signal: AbortSignal): AsyncGenerator<string> {
	const reader = res.body?.getReader();
	if (!reader) return;
	const decoder = new TextDecoder();
	let buffer = '';
	while (!signal.aborted) {
		const { done, value } = await reader.read();
		if (done) break;
		buffer += decoder.decode(value, { stream: true });
		let i: number;
		while ((i = buffer.indexOf('\n')) >= 0) {
			yield buffer.slice(0, i).replace(/\r$/, '');
			buffer = buffer.slice(i + 1);
		}
	}
	if (buffer) yield buffer;
}

export async function* sse(res: Response, signal: AbortSignal): AsyncGenerator<{ event: string; data: string }> {
	let event = '';
	let data: string[] = [];
	for await (const line of lines(res, signal)) {
		if (line === '') {
			if (data.length) yield { event, data: data.join('\n') };
			event = '';
			data = [];
			continue;
		}
		if (line.startsWith('event:')) event = line.slice(6).trim();
		else if (line.startsWith('data:')) data.push(line.slice(5).trimStart());
	}
	if (data.length) yield { event, data: data.join('\n') };
}

type Json = Record<string, unknown>;

function num(v: unknown): number {
	return typeof v === 'number' ? v : 0;
}

// Runs one chat round against the gateway, yielding text, tool calls, usage and the stop reason as they arrive
export async function* chat(p: ChatParams, messages: ChatMessage[], approve: boolean, signal: AbortSignal): AsyncGenerator<StreamEvent> {
	const { path, body: payload } = body(p, messages);
	// The id the gateway keeps the request under, which finds its trace when the answer comes back without the trace header
	const requestId = crypto.randomUUID().replaceAll('-', '');
	const res = await fetch(path, { method: 'POST', headers: { ...headers(p, approve), 'X-Request-Id': requestId }, body: JSON.stringify(payload), signal, credentials: 'same-origin' });
	const trace = p.ghost ? null : res.headers.get('X-Nebu-Trace');
	if (trace) yield { type: 'trace', id: trace };
	if (!res.ok) {
		const err = await failure(res, requestId, p.ghost);
		if (!p.ghost && !trace && err.trace) yield { type: 'trace', id: err.trace };
		throw err;
	}
	if (!p.stream) {
		const doc = (await res.json()) as Json;
		yield* whole(p.dialect, doc);
		return;
	}
	switch (p.dialect) {
		case 'anthropic': {
			const blocks = new Map<number, { id: string; name: string; json: string }>();
			for await (const ev of sse(res, signal)) {
				const doc = JSON.parse(ev.data) as Json;
				const type = doc['type'] as string;
				if (type === 'message_start') {
					const usage = (doc['message'] as Json)?.['usage'] as Json | undefined;
					if (usage) yield { type: 'usage', prompt: num(usage['input_tokens']), completion: 0 };
				} else if (type === 'content_block_start') {
					const block = doc['content_block'] as Json;
					if (block['type'] === 'tool_use') blocks.set(num(doc['index']), { id: String(block['id']), name: String(block['name']), json: '' });
				} else if (type === 'content_block_delta') {
					const delta = doc['delta'] as Json;
					if (delta['type'] === 'text_delta') yield { type: 'text', text: String(delta['text'] ?? '') };
					else if (delta['type'] === 'thinking_delta') yield { type: 'reasoning', text: String(delta['thinking'] ?? '') };
					else if (delta['type'] === 'input_json_delta') {
						const b = blocks.get(num(doc['index']));
						if (b) b.json += String(delta['partial_json'] ?? '');
					}
				} else if (type === 'content_block_stop') {
					const b = blocks.get(num(doc['index']));
					if (b) yield { type: 'tool_call', index: num(doc['index']), id: b.id, name: b.name, arguments: b.json || '{}' };
				} else if (type === 'message_delta') {
					const usage = doc['usage'] as Json | undefined;
					const delta = doc['delta'] as Json | undefined;
					if (usage) yield { type: 'usage', prompt: 0, completion: num(usage['output_tokens']) };
					if (delta?.['stop_reason']) yield { type: 'stop', reason: String(delta['stop_reason']) };
				} else if (type === 'error') {
					throw new GatewayError(500, String((doc['error'] as Json)?.['message'] ?? 'stream error'));
				}
			}
			return;
		}
		case 'ollama': {
			for await (const line of lines(res, signal)) {
				if (!line.trim()) continue;
				const doc = JSON.parse(line) as Json;
				if (doc['error']) throw new GatewayError(500, String(doc['error']));
				const msg = doc['message'] as Json | undefined;
				if (msg?.['thinking']) yield { type: 'reasoning', text: String(msg['thinking']) };
				if (msg?.['content']) yield { type: 'text', text: String(msg['content']) };
				const calls = (msg?.['tool_calls'] as Json[] | undefined) ?? [];
				for (const [i, c] of calls.entries()) {
					const fn = c['function'] as Json;
					yield { type: 'tool_call', index: i, id: `call_${Date.now()}_${i}`, name: String(fn['name']), arguments: JSON.stringify(fn['arguments'] ?? {}) };
				}
				if (doc['done']) {
					yield { type: 'usage', prompt: num(doc['prompt_eval_count']), completion: num(doc['eval_count']) };
					yield { type: 'stop', reason: String(doc['done_reason'] ?? 'stop') };
				}
			}
			return;
		}
		default: {
			const calls = new Map<number, { id: string; name: string; arguments: string }>();
			for await (const ev of sse(res, signal)) {
				if (ev.data === '[DONE]') break;
				const doc = JSON.parse(ev.data) as Json;
				if (doc['error']) throw new GatewayError(500, String((doc['error'] as Json)['message'] ?? doc['error']));
				const choice = ((doc['choices'] as Json[] | undefined) ?? [])[0];
				const delta = choice?.['delta'] as Json | undefined;
				const thinking = delta?.['reasoning_content'] ?? delta?.['reasoning'];
				if (thinking) yield { type: 'reasoning', text: String(thinking) };
				if (delta?.['content']) yield { type: 'text', text: String(delta['content']) };
				for (const tc of (delta?.['tool_calls'] as Json[] | undefined) ?? []) {
					const index = num(tc['index']);
					const fn = tc['function'] as Json | undefined;
					const cur = calls.get(index) ?? { id: '', name: '', arguments: '' };
					if (tc['id']) cur.id = String(tc['id']);
					if (fn?.['name']) cur.name += String(fn['name']);
					if (fn?.['arguments']) cur.arguments += String(fn['arguments']);
					calls.set(index, cur);
				}
				const finish = choice?.['finish_reason'];
				if (finish) {
					for (const [index, c] of calls) yield { type: 'tool_call', index, id: c.id || `call_${index}`, name: c.name, arguments: c.arguments || '{}' };
					calls.clear();
					yield { type: 'stop', reason: String(finish) };
				}
				const usage = doc['usage'] as Json | undefined;
				if (usage) yield { type: 'usage', prompt: num(usage['prompt_tokens']), completion: num(usage['completion_tokens']) };
			}
			return;
		}
	}
}

// The events of a whole answer the gateway sent at once
function* whole(dialect: Dialect, doc: Json): Generator<StreamEvent> {
	if (doc['error']) throw new GatewayError(500, String((doc['error'] as Json)['message'] ?? doc['error']));
	switch (dialect) {
		case 'anthropic': {
			for (const [i, block] of ((doc['content'] as Json[] | undefined) ?? []).entries()) {
				if (block['type'] === 'thinking') yield { type: 'reasoning', text: String(block['thinking'] ?? '') };
				if (block['type'] === 'text') yield { type: 'text', text: String(block['text'] ?? '') };
				if (block['type'] === 'tool_use') yield { type: 'tool_call', index: i, id: String(block['id']), name: String(block['name']), arguments: JSON.stringify(block['input'] ?? {}) };
			}
			const usage = doc['usage'] as Json | undefined;
			if (usage) yield { type: 'usage', prompt: num(usage['input_tokens']), completion: num(usage['output_tokens']) };
			yield { type: 'stop', reason: String(doc['stop_reason'] ?? 'end_turn') };
			return;
		}
		case 'ollama': {
			const msg = doc['message'] as Json | undefined;
			if (msg?.['thinking']) yield { type: 'reasoning', text: String(msg['thinking']) };
			if (msg?.['content']) yield { type: 'text', text: String(msg['content']) };
			for (const [i, c] of (((msg?.['tool_calls'] as Json[] | undefined) ?? []) as Json[]).entries()) {
				const fn = c['function'] as Json;
				yield { type: 'tool_call', index: i, id: `call_${Date.now()}_${i}`, name: String(fn['name']), arguments: JSON.stringify(fn['arguments'] ?? {}) };
			}
			yield { type: 'usage', prompt: num(doc['prompt_eval_count']), completion: num(doc['eval_count']) };
			yield { type: 'stop', reason: String(doc['done_reason'] ?? 'stop') };
			return;
		}
		default: {
			const choice = ((doc['choices'] as Json[] | undefined) ?? [])[0];
			const msg = choice?.['message'] as Json | undefined;
			const thinking = msg?.['reasoning_content'] ?? msg?.['reasoning'];
			if (thinking) yield { type: 'reasoning', text: String(thinking) };
			if (msg?.['content']) yield { type: 'text', text: String(msg['content']) };
			for (const [i, tc] of ((msg?.['tool_calls'] as Json[] | undefined) ?? []).entries()) {
				const fn = tc['function'] as Json;
				yield { type: 'tool_call', index: i, id: String(tc['id'] ?? `call_${i}`), name: String(fn['name']), arguments: String(fn['arguments'] ?? '{}') };
			}
			const usage = doc['usage'] as Json | undefined;
			if (usage) yield { type: 'usage', prompt: num(usage['prompt_tokens']), completion: num(usage['completion_tokens']) };
			yield { type: 'stop', reason: String(choice?.['finish_reason'] ?? 'stop') };
		}
	}
}

// What images are asked to be. A setting left out is not sent, and the model makes the images at its default for it
// references are files the model works from, each a data URL, which the gateway puts where the model takes them
export type ImageRequest = { model: string; prompt: string; width?: number; height?: number; steps?: number; count?: number; negativePrompt?: string; references?: string[]; ghost?: boolean };

// Makes images, answering their data URLs and the trace id
export async function images(req: ImageRequest, signal: AbortSignal): Promise<{ urls: string[]; trace: string }> {
	const h: Record<string, string> = { 'Content-Type': 'application/json' };
	if (req.ghost) h['X-Nebu-Ghost'] = '1';
	const res = await fetch('/v1/images/generations', {
		method: 'POST',
		headers: h,
		body: JSON.stringify({ model: req.model, prompt: req.prompt, n: req.count, width: req.width, height: req.height, steps: req.steps, negative_prompt: req.negativePrompt || undefined, input_reference: req.references?.length ? req.references : undefined, response_format: 'b64_json' }),
		signal,
		credentials: 'same-origin'
	});
	if (!res.ok) throw await failure(res, '', req.ghost);
	const doc = (await res.json()) as { data: { b64_json: string }[]; output_format?: string };
	const mime = doc.output_format === 'jpeg' ? 'image/jpeg' : doc.output_format === 'webp' ? 'image/webp' : 'image/png';
	return { urls: doc.data.map((d) => `data:${mime};base64,${d.b64_json}`), trace: req.ghost ? '' : (res.headers.get('X-Nebu-Trace') ?? '') };
}

// What a video is asked to be. A setting left out is not sent, and the model makes the video at its default for it.
// A length without a frame rate is counted in frames at the rate the model plays at
// references are the pictures, videos and sound the model works from, each a data URL, which the gateway puts where the model takes them
export type VideoRequest = { model: string; prompt: string; width?: number; height?: number; seconds?: number; fps?: number; steps?: number; negativePrompt?: string; references?: string[]; ghost?: boolean };
export type VideoJob = { id: string; status: string; progress: number | null; error?: { message: string } | null; mime_type?: string; output_format?: string; trace?: string };

// Starts a video and answers the job, which the caller polls
export async function startVideo(req: VideoRequest, signal: AbortSignal): Promise<VideoJob> {
	const h: Record<string, string> = { 'Content-Type': 'application/json' };
	if (req.ghost) h['X-Nebu-Ghost'] = '1';
	const res = await fetch('/v1/videos', {
		method: 'POST',
		headers: h,
		body: JSON.stringify({ model: req.model, prompt: req.prompt, width: req.width, height: req.height, seconds: req.seconds, fps: req.fps, steps: req.steps, negative_prompt: req.negativePrompt || undefined, input_reference: req.references?.length ? req.references : undefined }),
		signal,
		credentials: 'same-origin'
	});
	if (!res.ok) throw await failure(res, '', req.ghost);
	const job = (await res.json()) as VideoJob;
	job.trace = req.ghost ? '' : (res.headers.get('X-Nebu-Trace') ?? job.trace);
	return job;
}

export async function pollVideo(id: string, signal: AbortSignal, ghost = false): Promise<VideoJob> {
	const res = await fetch(`/v1/videos/${encodeURIComponent(id)}`, { signal, credentials: 'same-origin', headers: ghost ? { 'X-Nebu-Ghost': '1' } : undefined });
	if (!res.ok) throw await failure(res, '', ghost);
	return (await res.json()) as VideoJob;
}

export async function videoContent(id: string, signal: AbortSignal, ghost = false): Promise<Blob> {
	const res = await fetch(`/v1/videos/${encodeURIComponent(id)}/content`, { signal, credentials: 'same-origin', headers: ghost ? { 'X-Nebu-Ghost': '1' } : undefined });
	if (!res.ok) throw await failure(res, '', ghost);
	return res.blob();
}

// Drops a video from the gateway, stopping it when it is still being made
export async function deleteVideo(id: string, ghost = false): Promise<void> {
	const res = await fetch(`/v1/videos/${encodeURIComponent(id)}`, { method: 'DELETE', credentials: 'same-origin', headers: ghost ? { 'X-Nebu-Ghost': '1' } : undefined });
	if (!res.ok) throw await failure(res, '', ghost);
}

// What to say and how. A model left empty is the voice's own or the default route, a voice left empty the default
// voice or the one the gateway holds for the caller. params are the settings the route lists, by name
export type SpeechRequest = { model?: string; input: string; voice?: string; instructions?: string; language?: string; speed?: number; params?: Record<string, string>; ghost?: boolean };

// Speaks a text, answering its samples as the gateway makes them: a long text a few sentences at a time, so the first
// of it plays while the rest is still being spoken
export async function* speak(req: SpeechRequest, signal?: AbortSignal): AsyncGenerator<{ samples: Float32Array; rate: number }> {
	const h: Record<string, string> = { 'Content-Type': 'application/json' };
	if (req.ghost) h['X-Nebu-Ghost'] = '1';
	const res = await fetch('/v1/audio/speech', {
		method: 'POST',
		headers: h,
		body: JSON.stringify({
			model: req.model || undefined,
			input: req.input,
			voice: req.voice || undefined,
			instructions: req.instructions || undefined,
			language: req.language || undefined,
			speed: req.speed || undefined,
			extra_params: req.params && Object.keys(req.params).length ? req.params : undefined,
			response_format: 'pcm'
		}),
		signal,
		credentials: 'same-origin'
	});
	if (!res.ok) throw await failure(res, '', req.ghost);
	const rate = Number(res.headers.get('X-Audio-Sample-Rate')) || 24000;
	const reader = res.body?.getReader();
	if (!reader) return;
	// A sample is two bytes, and a read may end between them
	let held: number | undefined;
	for (;;) {
		const { done, value } = await reader.read();
		if (done) return;
		let bytes = value;
		if (held !== undefined) {
			bytes = new Uint8Array(value.length + 1);
			bytes[0] = held;
			bytes.set(value, 1);
			held = undefined;
		}
		if (bytes.length % 2) {
			held = bytes[bytes.length - 1];
			bytes = bytes.subarray(0, bytes.length - 1);
		}
		if (bytes.length) yield { samples: floats(bytes), rate };
	}
}

export async function transcribeAudio(model: string, audio: Blob, name: string, signal?: AbortSignal, language = '', ghost = false): Promise<{ text: string; trace: string }> {
	const form = new FormData();
	form.append('file', audio, name);
	form.append('model', model);
	if (language) form.append('language', language);
	const res = await fetch('/v1/audio/transcriptions', {
		method: 'POST',
		headers: ghost ? { 'X-Nebu-Ghost': '1' } : undefined,
		body: form,
		signal,
		credentials: 'same-origin'
	});
	if (!res.ok) throw await failure(res, '', ghost);
	const text = ((await res.json()) as { text?: string }).text?.trim() ?? '';
	return { text, trace: ghost ? '' : (res.headers.get('X-Nebu-Trace') ?? '') };
}

export async function transcribe(model: string, audio: Blob, name: string, signal?: AbortSignal, language = '', ghost = false): Promise<string> {
	return (await transcribeAudio(model, audio, name, signal, language, ghost)).text;
}
