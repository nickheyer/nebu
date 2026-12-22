import { capitalize } from '#lib/format.js';
import { ParamType, type ModelVoice, type Param } from '#lib/proto/nebu/v1/runtime_pb.js';
import { VoiceKind, type SpeechRoute, type TranscriptionRoute, type Voice } from '#lib/proto/nebu/v1/voice_pb.js';
import type { Option } from '#lib/ui/fields/types.js';

// The setting a route lists when its model takes a speaking rate among its own settings
export const speedSetting = 'speed';

// What a model says of one of its own voices, in a few words
export function voiceNote(v: ModelVoice): string {
	return [v.language, v.gender, v.description].filter(Boolean).join(' · ');
}

// The runtime that serves a route
export function routeNote(r: SpeechRoute): string {
	return r.runtime || 'Remote endpoint';
}

// The speech routes as choices, one that is held and no longer running kept among them
export function routeOptions(routes: SpeechRoute[], held = ''): Option<string>[] {
	const options = routes.map((r): Option<string> => ({ value: r.name, label: r.name, description: routeNote(r) }));
	if (held && !routes.some((r) => r.name === held)) options.push({ value: held, label: held, description: 'not running' });
	return options;
}

// Whether a kept voice is offered on a route, matching the gateway's compatibility check
export function speaksIn(route: SpeechRoute, v: Voice): boolean {
	if (v.model && v.model !== route.name) return false;
	if (v.kind === VoiceKind.PRESET) {
		return route.voices.some((o) => o.name === v.preset) || (route.anyVoice && route.voices.length === 0);
	}
	return route.reference;
}

// A model's own voices as choices, under their languages where the model says what each speaks
export function ownOptions(route: SpeechRoute | undefined, group?: string): Option<string>[] {
	const voices = route?.voices ?? [];
	const byLanguage = group === undefined && voices.some((v) => v.language);
	return voices.map((v): Option<string> => ({ value: v.name, label: v.label || v.name, description: byLanguage ? [v.gender, v.description].filter(Boolean).join(' · ') : voiceNote(v), group: byLanguage ? v.language || 'Any language' : group }));
}

// The voices offered on a route as choices: the caller voices, the shared ones, then the model voices. A picked
// voice that is none of them stays a choice
export function voiceOptions(route: SpeechRoute | undefined, kept: Voice[], picked = ''): Option<string>[] {
	if (!route) return [];
	const options = kept
		.filter((v) => speaksIn(route, v))
		.sort((a, b) => Number(b.mine) - Number(a.mine) || a.name.localeCompare(b.name))
		.map((v): Option<string> => ({ value: v.name, label: v.name, description: v.error || v.description || keptNote(v), disabled: !!v.error, group: v.mine ? 'Your voices' : 'Shared' }));
	for (const o of ownOptions(route, 'Built-in voices')) if (!options.some((k) => k.value === o.value)) options.push(o);
	if (picked && !options.some((o) => o.value === picked)) options.push({ value: picked, label: picked });
	return options;
}

// What a kept voice is, for one that says nothing more of itself
function keptNote(v: Voice): string {
	if (v.kind === VoiceKind.PRESET) return `Preset: ${v.preset}`;
	return [v.kind === VoiceKind.DESIGNED ? 'designed' : 'cloned', v.language].filter(Boolean).join(' · ');
}

// What an unset voice comes to on a route, in the words a field writes under itself
export function unsetVoice(route: SpeechRoute | undefined): string {
	if (route?.defaultVoice) return `Default: ${route.defaultVoice}`;
	if (route?.reference) return "Model default, consistent for your account";
	return "Model default";
}

// The routes that transcribe as choices
export function transcriberOptions(list: TranscriptionRoute[], held = ''): Option<string>[] {
	const options = list.map((t): Option<string> => ({ value: t.name, label: t.name, description: transcriberNote(t), group: t.native ? 'Transcription models' : 'Audio chat models' }));
	if (held && !list.some((t) => t.name === held)) options.push({ value: held, label: held, description: 'not running' });
	return options;
}

export function transcriberNote(t: TranscriptionRoute): string {
	const does = [t.translates ? 'translates' : '', t.timestamps ? 'word timestamps' : '', t.streams ? 'streams' : ''].filter(Boolean).join(', ');
	return [t.runtime || 'Remote endpoint', does].filter(Boolean).join(' · ');
}

// One setting value as text: a named number by its name, a switch as on or off, a number with its unit
function settingWords(p: Param, value: string): string {
	if (p.type === ParamType.BOOL) return value === 'true' ? 'on' : 'off';
	const named = p.names.find((n) => Number(n.value) === Number(value));
	if (named) return named.label.toLowerCase();
	return [value, p.unit].filter(Boolean).join(' ');
}

// A voice settings in a few words, each under the label its route gives it
export function settingsSummary(v: Voice, route: SpeechRoute | undefined): string {
	const params = route?.params ?? [];
	const parts: string[] = [];
	const strays: string[] = [];
	for (const name of Object.keys(v.params).sort()) {
		const value = v.params[name] ?? '';
		const p = params.find((x) => x.name === name);
		if (p && value === p.default) continue;
		if (p) parts.push(`${p.label || capitalize(name)} ${settingWords(p, value)}`);
		else if (route) strays.push(`${name} ${value} (not listed by ${route.name})`);
		else parts.push(`${name} ${value}`);
	}
	if (v.speed && v.speed !== 1) parts.push(`Speed ${v.speed}×`);
	return [...parts, ...strays].join(', ');
}

// The values of a voice's settings a route also lists
export function keepSettings(values: Record<string, string>, params: Param[]): Record<string, string> {
	return Object.fromEntries(Object.entries(values).filter(([name]) => params.some((p) => p.name === name)));
}

// Languages as choices: the ones a route lists, as it lists them, the one held kept among them
export function languageOptions(listed: string[], held = ''): Option<string>[] {
	const all = held && !listed.includes(held) ? [...listed, held] : listed;
	return all.map((name) => ({ value: name, label: name }));
}
