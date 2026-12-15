<script lang="ts">
	import type { ModelEntry } from '#lib/api/gateway.js';
	import { chooseEffort, effortDefault, effortLevels, effortOf, effortOptions, isThinkingToggle } from '#lib/pages/chat/effort.svelte.js';
	import Select from '#lib/ui/fields/Select.svelte';

	// How hard the chosen model reasons, or whether it thinks, beside the model it belongs to. Nothing for a model that takes neither
	let { model }: { model: ModelEntry | undefined } = $props();

	const binary = $derived(isThinkingToggle(model));
</script>

{#if model && effortLevels(model).length > 0}
	<Select bind:value={() => effortOf(model) || undefined, (v) => chooseEffort(model, v)} options={effortOptions(model)} label={binary ? 'Thinking' : 'Reasoning'} placeholder="Default" clearable={effortDefault(model) === ''} compact fit />
{/if}
