<script lang="ts">
	import { NeoButton } from '#lib/neo/buttons/index.js';
	import { reason, rpc } from '#lib/api/transport.js';
	import { toast } from '#lib/shell/notify.svelte.js';
	import LogView from '#lib/ui/LogView.svelte';
	import Stack from '#lib/ui/layout/Stack.svelte';

	let {
		instanceId,
		name,
		logsSource
	}: {
		instanceId: string;
		name: string;
		logsSource: (tail: number, follow: boolean, signal: AbortSignal) => AsyncIterable<string[]>;
	} = $props();

	let input = $state('');
	let sending = $state(false);
	let history = $state<string[]>([]);
	let histIdx = $state(-1);

	async function send() {
		const text = input;
		if (!text.trim() || sending) return;
		sending = true;
		try {
			await rpc.instances.sendStdin({
				id: instanceId,
				input: text.endsWith('\n') ? text : text + '\n',
				waitMs: 0
			});
			history = [text, ...history.slice(0, 49)];
			histIdx = -1;
			input = '';
		} catch (err) {
			toast.error('Send stdin failed', reason(err));
		} finally {
			sending = false;
		}
	}

	function onkeydown(e: KeyboardEvent) {
		if (e.key === 'Enter' && !e.shiftKey) {
			e.preventDefault();
			void send();
		} else if (e.key === 'ArrowUp' && history.length > 0) {
			e.preventDefault();
			histIdx = Math.min(histIdx + 1, history.length - 1);
			input = history[histIdx] ?? '';
		} else if (e.key === 'ArrowDown') {
			e.preventDefault();
			if (histIdx <= 0) {
				histIdx = -1;
				input = '';
			} else {
				histIdx--;
				input = history[histIdx] ?? '';
			}
		}
	}
</script>

<Stack gap={12}>
	<LogView source={logsSource} {name} />
	<form class="stdin-bar" onsubmit={(e) => { e.preventDefault(); void send(); }}>
		<input
			class="stdin-input"
			type="text"
			bind:value={input}
			{onkeydown}
			placeholder="Type a command for {name} (Enter to send, ↑/↓ history)..."
			disabled={sending}
			autocomplete="off"
			spellcheck="false"
		/>
		<NeoButton type="submit" color="primary" loading={sending} disabled={!input.trim()}>Send</NeoButton>
	</form>
</Stack>

<style>
	.stdin-bar {
		display: flex;
		gap: var(--nebu-space-2);
		align-items: center;
	}
	.stdin-input {
		flex: 1 1 auto;
		min-width: 0;
		font-family: var(--nebu-font-mono);
		font-size: var(--nebu-text-sm);
		padding: 0.55rem 0.75rem;
		border-radius: var(--nebu-radius-sm);
		border: 1px solid var(--nebu-border);
		background: var(--nebu-surface-2);
		color: var(--nebu-fg);
	}
	.stdin-input:focus {
		outline: none;
		border-color: var(--nebu-primary);
	}
</style>
