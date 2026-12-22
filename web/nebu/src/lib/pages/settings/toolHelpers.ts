import { create } from '@bufbuild/protobuf';
import { ToolServerKind, ToolServerSchema, type ToolServer } from '#lib/proto/nebu/v1/settings_pb.js';
import { ToolServerState, type ToolInfo, type ToolServerStatus } from '#lib/proto/nebu/v1/tools_pb.js';
import type { DotShape, Lamp } from '#lib/ui/status.js';

export type ParsedMcpServer = {
	server: ToolServer;
	warnings: string[];
};

export type SchemaParam = {
	name: string;
	type: string;
	required: boolean;
	description: string;
	enumValues?: unknown[];
	defaultValue?: unknown;
};

export type ParsedToolSchema = {
	params: SchemaParam[];
	error: string;
};

type RawSchemaProp = {
	type?: string | string[];
	description?: string;
	default?: unknown;
	enum?: unknown[];
	items?: RawSchemaProp;
	anyOf?: RawSchemaProp[];
	oneOf?: RawSchemaProp[];
	properties?: Record<string, RawSchemaProp>;
	required?: string[];
};

const placeholderRe = /<[^>]+>|\$\{[^}]+\}|YOUR_[A-Z0-9_]+|REPLACE_ME|INSERT_[A-Z0-9_]+/i;

// Cleans an arbitrary MCP server key into a valid nebu tool server name ([A-Za-z0-9][A-Za-z0-9_-]{0,31}, no "__").
export function sanitizeServerName(raw: string): string {
	let s = raw
		.trim()
		.replace(/[^A-Za-z0-9_-]+/g, '-')
		.replace(/_{2,}/g, '_')
		.replace(/^[^A-Za-z0-9]+/, '');
	if (s.length > 32) s = s.slice(0, 32);
	return s || 'mcp';
}

export function isValidServerName(name: string): boolean {
	const t = name.trim();
	return /^[A-Za-z0-9][A-Za-z0-9_-]{0,31}$/.test(t) && !t.includes('__');
}

function asStringMap(v: unknown): Record<string, string> {
	if (!v || typeof v !== 'object' || Array.isArray(v)) return {};
	const out: Record<string, string> = {};
	for (const [k, val] of Object.entries(v as Record<string, unknown>)) {
		const key = k.trim();
		if (!key || val === undefined || val === null) continue;
		out[key] = typeof val === 'string' ? val : String(val);
	}
	return out;
}

function asStringList(v: unknown): string[] {
	if (Array.isArray(v)) {
		return v.map((x) => String(x ?? '').trim()).filter(Boolean);
	}
	if (typeof v === 'string' && v.trim()) {
		return splitCommandLine(v);
	}
	return [];
}

function parseEntry(rawName: string, entry: Record<string, unknown>): ParsedMcpServer {
	const warnings: string[] = [];
	const name = sanitizeServerName(typeof entry['name'] === 'string' && entry['name'].trim() ? entry['name'] : rawName);
	if (rawName && name !== rawName.trim()) {
		warnings.push(`Renamed "${rawName}" to "${name}" to match server name rules`);
	}
	const url = String(entry['url'] ?? entry['serverUrl'] ?? entry['server_url'] ?? entry['endpoint'] ?? '').trim();
	const rawCmd = String(entry['command'] ?? '').trim();
	const rawArgs = asStringList(entry['args']);
	const env = asStringMap(entry['env']);
	const headers = asStringMap(entry['headers']);
	const allowedTools = asStringList(entry['allowedTools'] ?? entry['allowed_tools'] ?? entry['enabledTools']);
	const enabled = entry['disabled'] === true ? false : entry['enabled'] === false ? false : true;

	let kind: ToolServerKind;
	let command = rawCmd;
	let args = rawArgs;
	if (url) {
		kind = ToolServerKind.HTTP;
	} else if (rawCmd) {
		kind = ToolServerKind.STDIO;
		if (rawArgs.length === 0 && /\s/.test(rawCmd)) {
			const parts = splitCommandLine(rawCmd);
			if (parts.length > 1) {
				command = parts[0]!;
				args = parts.slice(1);
			}
		}
	} else {
		throw new Error(`Server "${rawName || 'entry'}" must specify either a "url" (HTTP) or a "command" (stdio)`);
	}

	for (const [k, v] of Object.entries(headers)) {
		if (placeholderRe.test(v)) warnings.push(`Replace placeholder value in header "${k}"`);
	}
	for (const [k, v] of Object.entries(env)) {
		if (placeholderRe.test(v)) warnings.push(`Replace placeholder value in env "${k}"`);
	}
	if (url && placeholderRe.test(url)) {
		warnings.push('Replace placeholder value in URL');
	}

	const server = create(ToolServerSchema, {
		name,
		enabled,
		kind,
		url: kind === ToolServerKind.HTTP ? url : '',
		headers: kind === ToolServerKind.HTTP ? headers : {},
		command: kind === ToolServerKind.STDIO ? command : '',
		args: kind === ToolServerKind.STDIO ? args : [],
		env: kind === ToolServerKind.STDIO ? env : {},
		allowedTools
	});
	return { server, warnings };
}

// Parses standard MCP JSON snippets:
// - { "mcpServers": { "github": { ... } } }  (Claude Desktop / Cursor / Windsurf)
// - { "servers": { "github": { ... } } }     (VS Code .vscode/mcp.json)
// - { "github": { "url": ... } }             (named map)
// - { "url": "...", "headers": { ... } }     (single server object)
export function parseMcpJson(text: string): ParsedMcpServer[] {
	const trimmed = text.trim();
	if (!trimmed) throw new Error('Paste a JSON configuration first');
	let parsed: unknown;
	try {
		parsed = JSON.parse(trimmed);
	} catch (err) {
		throw new Error(`Invalid JSON: ${err instanceof Error ? err.message : String(err)}`);
	}
	if (!parsed || typeof parsed !== 'object' || Array.isArray(parsed)) {
		throw new Error('Expected a JSON object');
	}
	const obj = parsed as Record<string, unknown>;

	// Standard wrapper keys
	for (const wrapper of ['mcpServers', 'servers', 'mcp_servers']) {
		const inner = obj[wrapper];
		if (inner && typeof inner === 'object' && !Array.isArray(inner)) {
			const entries = Object.entries(inner as Record<string, unknown>).filter(([, v]) => v && typeof v === 'object' && !Array.isArray(v));
			if (entries.length === 0) throw new Error(`"${wrapper}" contains no server definitions`);
			return entries.map(([k, v]) => parseEntry(k, v as Record<string, unknown>));
		}
	}

	// Single direct server object
	if ('url' in obj || 'serverUrl' in obj || 'server_url' in obj || 'endpoint' in obj || 'command' in obj) {
		return [parseEntry(typeof obj['name'] === 'string' ? obj['name'] : '', obj)];
	}

	// Named map of server objects: { "github": { "url": "..." } }
	const mapEntries = Object.entries(obj).filter(([, v]) => {
		if (!v || typeof v !== 'object' || Array.isArray(v)) return false;
		const rec = v as Record<string, unknown>;
		return 'url' in rec || 'serverUrl' in rec || 'server_url' in rec || 'endpoint' in rec || 'command' in rec;
	});
	if (mapEntries.length > 0) {
		return mapEntries.map(([k, v]) => parseEntry(k, v as Record<string, unknown>));
	}

	throw new Error('Could not find an MCP server definition. Expected "mcpServers", "servers", or an object with "url" or "command".');
}

// Exports a tool server in standard mcpServers JSON format (masking stored write-only secrets).
export function exportMcpJson(s: ToolServer): string {
	const name = s.name.trim() || 'server';
	const body: Record<string, unknown> = {};
	if (s.kind === ToolServerKind.HTTP) {
		body['type'] = 'http';
		body['url'] = s.url;
		const hdrs: Record<string, string> = {};
		for (const k of s.headerKeysSet) hdrs[k] = '<SAVED_IN_NEBU>';
		for (const [k, v] of Object.entries(s.headers)) hdrs[k] = v;
		if (Object.keys(hdrs).length > 0) body['headers'] = hdrs;
	} else if (s.kind === ToolServerKind.STDIO) {
		body['command'] = s.command;
		if (s.args.length > 0) body['args'] = [...s.args];
		const env: Record<string, string> = {};
		for (const k of s.envKeysSet) env[k] = '<SAVED_IN_NEBU>';
		for (const [k, v] of Object.entries(s.env)) env[k] = v;
		if (Object.keys(env).length > 0) body['env'] = env;
	}
	if (s.allowedTools.length > 0) body['allowedTools'] = [...s.allowedTools];
	return JSON.stringify({ mcpServers: { [name]: body } }, null, 2);
}

// Splits a shell-style command line respecting single quotes, double quotes, and backslash escapes.
export function splitCommandLine(input: string): string[] {
	const out: string[] = [];
	let cur = '';
	let quote: "'" | '"' | null = null;
	let escaped = false;
	let hasToken = false;

	for (let i = 0; i < input.length; i++) {
		const ch = input[i]!;
		if (escaped) {
			cur += ch;
			escaped = false;
			hasToken = true;
			continue;
		}
		if (ch === '\\' && quote !== "'") {
			escaped = true;
			hasToken = true;
			continue;
		}
		if (quote) {
			if (ch === quote) quote = null;
			else cur += ch;
			continue;
		}
		if (ch === "'" || ch === '"') {
			quote = ch;
			hasToken = true;
			continue;
		}
		if (/\s/.test(ch)) {
			if (hasToken) {
				out.push(cur);
				cur = '';
				hasToken = false;
			}
			continue;
		}
		cur += ch;
		hasToken = true;
	}
	if (hasToken) out.push(cur);
	return out;
}

export function formatCommandPreview(command: string, args: string[]): string {
	const parts = [command.trim(), ...args].filter(Boolean);
	return parts
		.map((p) => (/[\s"'\\$`]/.test(p) ? `"${p.replace(/(["\\$`])/g, '\\$1')}"` : p))
		.join(' ');
}

function primaryType(prop: RawSchemaProp): string {
	if (Array.isArray(prop.type)) {
		const nonNull = prop.type.filter((t) => t !== 'null');
		return nonNull[0] ?? 'string';
	}
	if (typeof prop.type === 'string') return prop.type;
	const union = prop.anyOf ?? prop.oneOf;
	if (union?.length) {
		const first = union.find((u) => u.type !== 'null');
		if (first) return primaryType(first);
	}
	if (prop.properties) return 'object';
	if (prop.items) return 'array';
	return 'string';
}

function displayType(prop: RawSchemaProp): string {
	if (Array.isArray(prop.type)) {
		const nonNull = prop.type.filter((t) => t !== 'null');
		const base = nonNull.join(' | ') || 'any';
		return prop.type.includes('null') ? `${base}?` : base;
	}
	if (prop.type === 'array' && prop.items) {
		return `${displayType(prop.items)}[]`;
	}
	if (typeof prop.type === 'string') return prop.type;
	const union = prop.anyOf ?? prop.oneOf;
	if (union?.length) {
		return union.map(displayType).filter(Boolean).join(' | ');
	}
	if (prop.enum?.length) return 'enum';
	return 'any';
}

// Extracts structured parameter metadata from a tool's JSON Schema string.
export function inspectToolSchema(schemaStr: string): ParsedToolSchema {
	if (!schemaStr.trim()) return { params: [], error: '' };
	let doc: RawSchemaProp;
	try {
		doc = JSON.parse(schemaStr) as RawSchemaProp;
	} catch (err) {
		return { params: [], error: err instanceof Error ? err.message : String(err) };
	}
	const reqSet = new Set(Array.isArray(doc.required) ? doc.required : []);
	const props = doc.properties ?? {};
	const params: SchemaParam[] = Object.entries(props).map(([name, prop]) => ({
		name,
		type: displayType(prop ?? {}),
		required: reqSet.has(name),
		description: typeof prop?.description === 'string' ? prop.description : '',
		enumValues: Array.isArray(prop?.enum) ? prop.enum : undefined,
		defaultValue: prop?.default
	}));
	// Required parameters first, preserving declaration order within each group.
	params.sort((a, b) => (a.required === b.required ? 0 : a.required ? -1 : 1));
	return { params, error: '' };
}

function defaultForProp(prop: RawSchemaProp): unknown {
	if (prop.default !== undefined) return prop.default;
	if (Array.isArray(prop.enum) && prop.enum.length > 0) return prop.enum[0];
	switch (primaryType(prop)) {
		case 'integer':
		case 'number':
			return 0;
		case 'boolean':
			return false;
		case 'array':
			return [];
		case 'object':
			return {};
		default:
			return '';
	}
}

// Seeds a JSON object from a tool's input schema. By default seeds only required properties
// so optional enum/range/date parameters are not populated with invalid empty values.
export function seedToolArgs(schemaStr: string, includeOptional = false): { text: string; error: string; hasOptional: boolean } {
	if (!schemaStr.trim()) return { text: '{}', error: '', hasOptional: false };
	let doc: RawSchemaProp;
	try {
		doc = JSON.parse(schemaStr) as RawSchemaProp;
	} catch (err) {
		return { text: '{}', error: `Schema unreadable: ${err instanceof Error ? err.message : String(err)}`, hasOptional: false };
	}
	const props = doc.properties ?? {};
	const reqSet = new Set(Array.isArray(doc.required) ? doc.required : []);
	const out: Record<string, unknown> = {};
	let hasOptional = false;
	for (const [k, v] of Object.entries(props)) {
		const isReq = reqSet.has(k);
		if (!isReq) hasOptional = true;
		if (!includeOptional && !isReq) continue;
		out[k] = defaultForProp(v ?? {});
	}
	return { text: JSON.stringify(out, null, 2), error: '', hasOptional };
}

// Status & display helpers shared between Tools.svelte and ToolEditor.svelte.
export function isServerFailing(st: ToolServerStatus | undefined): boolean {
	if (!st) return false;
	return st.state === ToolServerState.FAILED || (st.state === ToolServerState.CONNECTING && !!st.error);
}

export function serverLamp(st: ToolServerStatus | undefined): Lamp {
	if (!st) return 'muted';
	if (st.state === ToolServerState.READY) return 'success';
	if (isServerFailing(st)) return 'error';
	if (st.state === ToolServerState.CONNECTING) return 'warning';
	return 'muted';
}

export function serverDotShape(st: ToolServerStatus | undefined): DotShape {
	if (!st || st.state === ToolServerState.DISABLED) return 'hollow';
	return 'filled';
}

export function serverStateLabel(st: ToolServerStatus | undefined): string {
	if (!st) return 'new';
	switch (st.state) {
		case ToolServerState.READY:
			return 'ready';
		case ToolServerState.DISABLED:
			return 'off';
		case ToolServerState.FAILED:
			return 'failed';
		case ToolServerState.CONNECTING:
			return st.error ? 'retrying' : 'connecting';
		default:
			return 'off';
	}
}

export function toolInnerName(tool: ToolInfo, serverName = ''): string {
	if (tool.innerName) return tool.innerName;
	if (serverName && tool.name.startsWith(`${serverName}__`)) {
		return tool.name.slice(serverName.length + 2);
	}
	const idx = tool.name.indexOf('__');
	return idx >= 0 ? tool.name.slice(idx + 2) : tool.name;
}

export function serverTarget(t: ToolServer): string {
	switch (t.kind) {
		case ToolServerKind.SEARCH:
			return t.provider === 'brave' ? 'Brave Search' : t.searxngUrl.replace(/^[a-z][a-z0-9+.-]*:\/\//i, '').replace(/\/$/, '') || 'SearXNG';
		case ToolServerKind.STDIO:
			return formatCommandPreview(t.command, t.args);
		case ToolServerKind.HTTP:
			return t.url.replace(/^[a-z][a-z0-9+.-]*:\/\//i, '').replace(/\/$/, '') || t.url;
		case ToolServerKind.FETCH:
			return t.local ? 'Web + local network' : 'Public web';
		default:
			return '';
	}
}

export function serverToolSummary(st: ToolServerStatus): { offered: number; total: number; readOnly: number; mutating: number; filtered: boolean } {
	const offered = st.tools.length;
	const total = st.catalog.length || offered;
	const readOnly = st.tools.filter((t) => t.readOnly).length;
	const mutating = offered - readOnly;
	const filtered = (st.server?.allowedTools.length ?? 0) > 0 && total > offered;
	return { offered, total, readOnly, mutating, filtered };
}
