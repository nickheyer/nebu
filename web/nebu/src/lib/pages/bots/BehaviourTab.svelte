<script lang="ts">
	import { onMount, untrack } from 'svelte';
	import { listModels, type ModelEntry } from '#lib/api/gateway.js';
	import { live } from '#lib/live/events.svelte.js';
	import type { BotGuild, BotSpec } from '#lib/proto/nebu/v1/bot_pb.js';
	import { EventKind } from '#lib/proto/nebu/v1/event_pb.js';
	import BytesField from '#lib/ui/fields/Bytes.svelte';
	import Checklist from '#lib/ui/fields/Checklist.svelte';
	import Chips from '#lib/ui/fields/Chips.svelte';
	import Duration from '#lib/ui/fields/Duration.svelte';
	import FieldRow from '#lib/ui/fields/FieldRow.svelte';
	import FormSection from '#lib/ui/fields/FormSection.svelte';
	import KeyValues from '#lib/ui/fields/KeyValues.svelte';
	import MultiSelect from '#lib/ui/fields/MultiSelect.svelte';
	import NumberField from '#lib/ui/fields/Number.svelte';
	import Segmented from '#lib/ui/fields/Segmented.svelte';
	import Select from '#lib/ui/fields/Select.svelte';
	import Switch from '#lib/ui/fields/Switch.svelte';
	import Text from '#lib/ui/fields/Text.svelte';
	import ChannelTree from '#lib/pages/bots/ChannelTree.svelte';
	import { activityTypes, commandRoles, guildOptions, mediaModels, presenceStatuses, restsOn, sizeError } from '#lib/pages/bots/bots.js';

	let { spec = $bindable(), guilds, recommendedShards }: { spec: BotSpec; guilds: BotGuild[]; recommendedShards: number } = $props();

	const engagement = $derived(spec.engagement!);
	const commands = $derived(spec.commands!);
	const memory = $derived(spec.memory!);
	const media = $derived(spec.media!);
	const presence = $derived(spec.presence!);
	const guildChoices = $derived(guildOptions(guilds));

	// The running models, listed for what the ones the bot makes images and videos with make of a setting left empty.
	// A list that fails leaves the settings without that line and nothing else undone
	let models = $state<ModelEntry[]>([]);
	onMount(() => {
		let timer: ReturnType<typeof setTimeout> | undefined;
		const load = () => void listModels().then((listed) => (models = listed), () => undefined);
		load();
		const stop = live.on(EventKind.ROUTE, () => {
			clearTimeout(timer);
			timer = setTimeout(load, 300);
		});
		return () => {
			clearTimeout(timer);
			stop();
		};
	});
	const imageModels = $derived(mediaModels(spec.personas, models, 'images'));
	const videoModels = $derived(mediaModels(spec.personas, models, 'videos'));
	const size = (d: { width?: number; height?: number } | undefined) => (d?.width && d.height ? `${d.width}x${d.height}` : undefined);
	const count = (n: number | undefined, unit = '') => (n ? `${n}${unit}` : undefined);
	// A video left without a length runs the model's own count of frames, at the frame rate asked for or else its own
	const length = (d: NonNullable<ModelEntry['defaults']>['videos']) => {
		const rate = media.videoFps || d?.fps;
		return d?.frames && rate ? `${Math.round((d.frames / rate) * 100) / 100} s` : count(d?.seconds, ' s');
	};

	// Every role keeps a row, a blank name falling back to the role
	let names = $state<Record<string, string>>(untrack(() => Object.fromEntries(commandRoles.map((r) => [r, spec.commands?.names[r] || r]))));
	$effect(() => {
		const next = Object.fromEntries(commandRoles.map((r) => [r, names[r]?.trim() || r]));
		const stored = untrack(() => commands.names);
		if (commandRoles.some((r) => next[r] !== (stored[r] || r))) commands.names = next;
	});
</script>

<!-- Sections sit in pairs on one grid, so each pair starts on the same line across the gutter -->
<div class="wrap">
	<div class="pairs">
		<FormSection title="Answering">
			<FieldRow>
				<Switch bind:checked={engagement.directMessages} label="Direct messages" />
				<Switch bind:checked={engagement.requireMention} label="Only when mentioned" info="In servers, respond only to mentions, replies or wake words" />
			</FieldRow>
			<FieldRow>
				<Switch bind:checked={engagement.answerBots} label="Answer other bots" />
				<Switch bind:checked={engagement.memberEvents} label="Member join and leave events" info="Requires the Discord members intent" />
			</FieldRow>
			{#if guilds.length}
				<Checklist bind:value={engagement.guildIds} options={guildChoices} label="Servers" info="All servers if none are selected" />
				<FieldRow>
					<ChannelTree bind:value={engagement.channelIds} {guilds} label="Channels" info="All channels if none are selected" />
					<ChannelTree bind:value={engagement.deniedChannelIds} {guilds} label="Blocked channels" />
				</FieldRow>
			{/if}
			<FieldRow>
				<Chips bind:value={engagement.userIds} label="Users" info="Discord user IDs. Leave empty to allow everyone." numeric />
				<Chips bind:value={engagement.deniedUserIds} label="Blocked users" numeric />
			</FieldRow>
			<FieldRow>
				<NumberField bind:value={engagement.maxBotChain} min={0} label="Max consecutive bot messages" info="Stop replying after this many consecutive bot messages" fallback={3} emptyZero />
				<NumberField bind:value={engagement.maxConcurrent} min={0} label="Concurrent replies" fallback={4} emptyZero />
			</FieldRow>
			<FieldRow wide>
				<Duration bind:value={engagement.cooldownMs} base="ms" smallest="s" max={3_600_000} label="Channel cooldown" emptyZero />
				<Duration bind:value={engagement.userCooldownMs} base="ms" smallest="s" max={3_600_000} label="User cooldown" emptyZero />
			</FieldRow>
		</FormSection>
		<FormSection title="Commands">
			<FieldRow>
				<Switch bind:checked={commands.enabled} label="Slash commands" />
				<Text bind:value={engagement.prefix} label="Text prefix" info="Starts a text command, such as !" max={1} />
			</FieldRow>
			{#if guilds.length}
				<Checklist bind:value={commands.guildIds} options={guildChoices} label="Command servers" info="Register commands immediately in selected servers. If none are selected, register globally, which can take up to an hour." />
			{/if}
			<MultiSelect bind:value={commands.disabled} options={commandRoles.map((r) => ({ value: r, label: r }))} label="Disabled commands" />
			<KeyValues bind:value={names} label="Names" fixedKeys keyLabel="Command" valueLabel="Name" />
		</FormSection>
		<FormSection title="Memory">
			<FieldRow>
				<NumberField bind:value={memory.messages} min={0} label="Messages" fallback={20} emptyZero />
				<NumberField bind:value={memory.maxChars} min={0} label="Characters" fallback={8000} emptyZero />
			</FieldRow>
			<FieldRow wide>
				<Duration bind:value={() => memory.windowMinutes * 60, (s) => (memory.windowMinutes = Math.round(s / 60))} base="s" max={604_800} label="Max message age" emptyZero />
				<Switch bind:checked={memory.includeNames} label="Author names" />
			</FieldRow>
		</FormSection>
		<!-- A generation setting left empty is not sent, so the model makes it at its default, written under the box when its runtime lists it -->
		<FormSection title="Media">
			<FieldRow>
				<NumberField bind:value={media.videoFrames} min={0} label="Video frames" info="Number of video frames to send to the model" emptyZero unset="No frames, filename only" />
				<BytesField bind:value={() => Number(media.maxUploadBytes), (n) => (media.maxUploadBytes = BigInt(Math.round(n)))} label="Max attachment size" info="Maximum upload size. Set this to the server upload limit." emptyZero unset="no limit" />
			</FieldRow>
			<FieldRow>
				<Text bind:value={media.imageSize} label="Image size" info="Width and height in pixels, as WIDTHxHEIGHT" unset={restsOn(imageModels, (m) => size(m.defaults?.images))} error={sizeError(media.imageSize)} />
				<NumberField bind:value={media.imageSteps} min={0} label="Image steps" emptyZero unset={restsOn(imageModels, (m) => count(m.defaults?.images?.steps))} />
			</FieldRow>
			<FieldRow>
				<NumberField bind:value={media.imageCount} min={0} label="Images" info="Number of images per request" emptyZero unset={restsOn(imageModels, (m) => count(m.defaults?.images?.n))} />
				<Text bind:value={media.videoSize} label="Video size" info="Width and height in pixels, as WIDTHxHEIGHT" unset={restsOn(videoModels, (m) => size(m.defaults?.videos))} error={sizeError(media.videoSize)} />
			</FieldRow>
			<FieldRow>
				<NumberField bind:value={media.videoSeconds} min={0} label="Video length" unit="s" fraction emptyZero unset={restsOn(videoModels, (m) => length(m.defaults?.videos))} />
				<NumberField bind:value={media.videoFps} min={0} label="Video FPS" emptyZero unset={restsOn(videoModels, (m) => count(m.defaults?.videos?.fps))} />
			</FieldRow>
		</FormSection>
		<FormSection title="Presence">
			<FieldRow>
				<Segmented bind:value={presence.status} options={presenceStatuses} label="Status" />
				<Select bind:value={() => presence.activityType || undefined, (v) => (presence.activityType = v ?? '')} options={activityTypes} label="Activity" unset="Playing" clearable />
			</FieldRow>
			<FieldRow wide>
				<Chips bind:value={presence.activities} label="Activity lines" />
				<Duration bind:value={presence.rotateSeconds} base="s" max={86_400} label="Change every" emptyZero fallback={300} />
			</FieldRow>
		</FormSection>
		<FormSection title="Shards">
			<FieldRow>
				<NumberField bind:value={spec.shardCount} min={0} label="Count" fallback={recommendedShards || undefined} emptyZero />
				<Chips bind:value={() => spec.shardIds.map(String), (ids) => (spec.shardIds = ids.map(Number))} label="Shard IDs" info="Shards to run on this host. Leave empty to run all shards." numeric />
			</FieldRow>
		</FormSection>
	</div>
</div>

<style>
	.wrap {
		min-width: 0;
		container-type: inline-size;
	}
	.pairs {
		display: grid;
		grid-template-columns: minmax(0, 1fr);
		gap: var(--nebu-space-6) var(--nebu-space-6);
		align-items: start;
	}
	@container (min-width: 1000px) {
		.pairs {
			grid-template-columns: minmax(0, 1fr) minmax(0, 1fr);
		}
	}
</style>
