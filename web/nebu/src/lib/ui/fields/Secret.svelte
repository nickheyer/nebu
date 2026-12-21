<script lang="ts">
	import type { HTMLInputAttributes } from 'svelte/elements';
	import { NeoButton } from '#lib/neo/buttons/index.js';
	import { NeoPassword } from '#lib/neo/inputs/index.js';
	import FieldLabel from '#lib/ui/fields/FieldLabel.svelte';
	import { fieldId } from '#lib/ui/fields/types.js';

	let {
		value = $bindable(''),
		label,
		info,
		// Whether a secret is stored already, which the empty box then shows as dots
		set = false,
		onclear,
		disabled = false,
		required = false,
		autocomplete = 'off',
		message,
		error
	}: { value?: string; label?: string; info?: string; set?: boolean; onclear?: () => void; disabled?: boolean; required?: boolean; autocomplete?: HTMLInputAttributes['autocomplete']; message?: string; error?: string } = $props();

	const id = fieldId();
</script>

<div class="field">
	<div class="head">
		<FieldLabel {label} {info} forId={id} {required} />
		{#if set && !value && onclear && !disabled}
			<NeoButton text onclick={onclear}>Clear</NeoButton>
		{/if}
	</div>
	<NeoPassword bind:value {id} placeholder={set && !value ? '••••••••' : ''} {disabled} {required} elevation={-1} buttonProps={{ text: true }} placement="inside" floating={false} width="100%" message={error ?? message} {error} {autocomplete} aria-label={label} />
</div>

<style>
	.field {
		display: flex;
		flex-direction: column;
		gap: 4px;
		min-width: 0;
	}
	.head {
		display: flex;
		align-items: center;
		justify-content: space-between;
		gap: 8px;
		min-width: 0;
	}
	.field :global(.neo-input-group) {
		min-width: 0;
	}
</style>
