import { InstanceState, type Instance } from '#lib/proto/nebu/v1/instance_pb.js';
import type { Slot } from '#lib/proto/nebu/v1/slot_pb.js';
import type { Placement } from '#lib/proto/nebu/v1/estimate_pb.js';
import type { Policy } from '#lib/proto/nebu/v1/gateway_pb.js';
import type { Task } from '#lib/proto/nebu/v1/task_pb.js';
import { date, elapsed, ms, num } from '#lib/format.js';
import type { Live } from '#lib/live/events.svelte.js';
import type { KeyRow } from '#lib/ui/KeyRows.svelte';
import { ParamType, type Install, type Param } from '#lib/proto/nebu/v1/runtime_pb.js';
import type { ParamState } from '#lib/proto/nebu/v1/estimate_pb.js';
import { curveOf, type Span } from '#lib/ui/fields/scale.js';

// The prefix of a param that sets an environment variable of the server, env.NAME setting NAME, which any runtime takes
const envPrefix = 'env.';

// Whether a param sets an environment variable of the server rather than one the runtime declares
export function isEnvParam(name: string): boolean {
	return name.startsWith(envPrefix);
}

// The environment variables params set, by name without the prefix
export function paramsEnv(params: Record<string, string>): Record<string, string> {
	return Object.fromEntries(Object.entries(params).flatMap(([k, v]) => (isEnvParam(k) ? [[k.slice(envPrefix.length), v]] : [])));
}

// The params with their environment variables replaced by these, every other param kept as it is
export function withEnv(params: Record<string, string>, env: Record<string, string>): Record<string, string> {
	const rest = Object.entries(params).filter(([k]) => !isEnvParam(k));
	return Object.fromEntries([...rest, ...Object.entries(env).map(([k, v]) => [envPrefix + k, v])]);
}

// The burst an empty box resolves to, the gateway's own or the rate in effect rounded up
export function burstFallback(policy: Policy | undefined, gateway: Policy | undefined): number | undefined {
	return gateway?.burst || Math.ceil(policy?.requestsPerSecond || gateway?.requestsPerSecond || 0) || undefined;
}

// A numeric param's slider span, the plan's where it has room, else the runtime's own, none when unbounded
export function sliderSpan(p: Param, state?: ParamState): Span | undefined {
	if (p.type !== ParamType.INT && p.type !== ParamType.FLOAT) return undefined;
	// A state that only says why its param is locked carries no span, so the runtime's own stands
	const plan = state && (state.min !== 0 || state.max !== 0 || state.step !== 0) ? state : undefined;
	const min = plan?.min ?? p.min;
	const max = plan && plan.max > min ? plan.max : p.max;
	if (max <= 0 || max <= min) return undefined;
	const step = plan?.step || p.step || (p.type === ParamType.FLOAT ? 0.01 : 1);
	return { min, max, step, curve: curveOf(min, max, step) };
}

// Where a way into launching leads, the launch form once a model is stored and Discover while none is, with a short and a full label
export function launchEntry(live: Live, query = ''): { label: string; long: string; href: string } {
	if (live.ready && live.models.size === 0) return { label: 'Find a model', long: 'Find a model', href: '/discover' };
	return { label: 'Launch', long: 'Launch a model', href: `/serve/launch${query}` };
}

// An install by its version, the name of its binary when it reports none
export function installLabel(i: Install): string {
	return i.version || (i.path.split('/').pop() ?? i.id);
}

// The model phrase a run request names, repository and group
export function modelPhrase(r: { repo: string; group: string } | undefined): string {
	if (!r) return '';
	return r.group ? `${r.repo} ${r.group}` : r.repo;
}

// The reference a path param names a stored group by, which a launch resolves to the file the param loads
export function storeRef(m: { sourceId: string; repo: string; group: string }): string {
	return `store://${m.sourceId}/${m.repo}#${m.group}`;
}

// A path param's value as a form shows it, a stored group by its repository and group and a file by its path
export function partLabel(value: string): string {
	const ref = /^store:\/\/[^/]+\/(.+)#(.*)$/.exec(value);
	return ref ? modelPhrase({ repo: ref[1]!, group: ref[2]! }) : value;
}

// The Serve panel holding a slot's settings, new for the create form
export function slotHref(id: string): string {
	return `/serve?slot=${encodeURIComponent(id)}`;
}

export function terminal(s: InstanceState): boolean {
	return s === InstanceState.STOPPED || s === InstanceState.FAILED;
}

// Whether an instance starts again in place by itself, a stopped or failed one outside any slot or formation
export function startable(i: Instance): boolean {
	return terminal(i.state) && i.slotId === '' && !i.seat && !!i.request;
}

// Percent of the slot's traffic the incoming occupant takes, the last target of a split route
export function canaryShare(live: Live, slot: Slot): number | undefined {
	const targets = live.routes.get(slot.name)?.spec?.rules[0]?.targets ?? [];
	if (targets.length < 2) return undefined;
	const total = targets.reduce((n, t) => n + t.weight, 0);
	return total > 0 ? Math.round((targets[targets.length - 1]!.weight / total) * 100) : undefined;
}

// One row per policy field a slot sets
export function policyRows(p: Policy | undefined): KeyRow[] {
	if (!p) return [];
	return [
		{ label: 'concurrent requests', value: p.maxInFlight ? num(p.maxInFlight) : '' },
		{
			label: 'requests per second',
			value: p.requestsPerSecond ? String(p.requestsPerSecond) : ''
		},
		{ label: 'burst', value: p.burst ? num(p.burst) : '' },
		{
			label: 'request timeout',
			value: p.requestTimeoutMs ? ms(p.requestTimeoutMs) : ''
		},
		{
			label: 'upstream timeout',
			value: p.upstreamTimeoutMs ? ms(p.upstreamTimeoutMs) : ''
		}
	].filter((r) => r.value !== '');
}

// Every way a model key splits into source, repository and group, a repository of two words first since most are
export function keySplits(key: string): { sourceId: string; repo: string; group: string }[] {
	const [sourceId = '', ...rest] = key.split('/');
	const cuts = [2, ...rest.map((_, i) => i + 1).filter((n) => n !== 2)].filter((n) => n <= rest.length);
	return cuts.map((n) => ({ sourceId, repo: rest.slice(0, n).join('/'), group: rest.slice(n).join('/') }));
}

// The whole update a slot takes, since an update replaces every field it carries
export function slotUpdate(s: Slot, patch: { position?: number; placement?: Placement }) {
	return {
		id: s.id,
		name: '',
		description: s.description,
		deviceIds: s.deviceIds,
		memoryBytes: s.memoryBytes,
		poolBytes: s.poolBytes,
		runtimeId: s.runtimeId,
		installId: s.installId,
		params: s.params,
		policy: s.policy,
		profile: s.profile,
		placement: s.placement,
		affinity: s.affinity,
		aliases: s.aliases,
		args: s.args,
		position: s.position,
		...patch
	};
}

// How long the swap task's current canary step has left, from the deadline the daemon reports
export function canaryTimeLeft(task: Task | undefined, now: number): string {
	const until = date(task?.progress?.until);
	return until ? elapsed(until.getTime() - now) : '';
}
