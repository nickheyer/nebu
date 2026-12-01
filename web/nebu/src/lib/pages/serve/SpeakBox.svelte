<script lang="ts">
	import { onDestroy } from 'svelte';
	import { NeoButton } from '#lib/neo/buttons/index.js';
	import { speak } from '#lib/api/gateway.js';
	import { isCancel, reason } from '#lib/api/transport.js';
	import { PcmPlayer } from '#lib/audio/pcm.js';
	import { toast } from '#lib/shell/notify.svelte.js';
	import Text from '#lib/ui/fields/Text.svelte';
	import Row from '#lib/ui/layout/Row.svelte';
	import PlayIcon from 'phosphor-svelte/lib/PlayIcon';
	import StopIcon from 'phosphor-svelte/lib/StopIcon';

	// A sentence said through a speech route, with how long it waited for the first of it and how much was said
	let { model }: { model: string } = $props();

	let line = $state('Hello. This is how I sound when I read to you.');
	let busy = $state(false);
	let measured = $state('');
	let abort: AbortController | undefined;
	let player: PcmPlayer | undefined;

	function stop() {
		abort?.abort();
		player?.stop();
		abort = player = undefined;
		busy = false;
	}

	async function say() {
		if (busy) return stop();
		busy = true;
		measured = '';
		const mine = new AbortController();
		abort = mine;
		const out = new PcmPlayer();
		player = out;
		const started = performance.now();
		let first = 0;
		let seconds = 0;
		try {
			for await (const { samples, rate } of speak({ model, input: line.trim() }, mine.signal)) {
				if (!first) first = performance.now() - started;
				seconds += samples.length / rate;
				out.push(samples, rate);
			}
			measured = `First audio after ${(first / 1000).toFixed(2)}s, ${seconds.toFixed(1)}s spoken in ${((performance.now() - started) / 1000).toFixed(1)}s`;
			out.end();
			await out.done;
		} catch (err) {
			if (!isCancel(err)) toast.error(`${model} did not speak`, reason(err));
		} finally {
			if (abort === mine) stop();
		}
	}

	onDestroy(stop);
</script>

<Row gap={8} align="flex-end" wrap={false}>
	<span class="grow"><Text bind:value={line} label="Say" max={2000} message={measured || undefined} /></span>
	<span class="trail">
		<NeoButton elevation={2} disabled={!line.trim()} onclick={say}>
			{#snippet icon()}{#if busy}<StopIcon size={16} weight="fill" />{:else}<PlayIcon size={16} weight="fill" />{/if}{/snippet}{busy ? 'Stop' : 'Hear it'}
		</NeoButton>
	</span>
</Row>

<style>
	.grow {
		flex: 1 1 auto;
		min-width: 0;
	}
	.trail {
		display: inline-flex;
		flex: 0 0 auto;
		align-items: center;
		min-height: var(--nebu-input-height);
	}
</style>
