<script lang="ts">
	import type { Snippet } from 'svelte';
	import NeoLabel from '#lib/neo/inputs/common/NeoLabel.svelte';
	import Tip from '#lib/ui/Tip.svelte';

	// The line over a control, optional tooltip on the label itself, and whatever trails to the right
	let { label, info, forId, required = false, end }: { label?: string; info?: string; forId?: string; required?: boolean; end?: Snippet } = $props();
</script>

{#if label}
	<span class="fieldlabel">
		{#if info}
			<Tip text={info} tag="span" class="labeltip">
				<NeoLabel {label} for={forId} {required} containerProps={{ tag: 'span' }} />
			</Tip>
		{:else}
			<NeoLabel {label} for={forId} {required} containerProps={{ tag: 'span' }} />
		{/if}
		{#if end}<span class="fill"></span>{@render end()}{/if}
	</span>
{/if}

<style>
	.fieldlabel {
		display: flex;
		gap: 6px;
		align-items: center;
		min-width: 0;
		min-height: 24px;
	}
	.fieldlabel :global(.neo-label-container) {
		min-width: 0;
	}
	/* A step under body text, so section headings above the fields read as headings */
	.fieldlabel :global(.neo-label) {
		font-size: var(--nebu-text-secondary);
		overflow: visible;
		white-space: normal;
		text-overflow: clip;
	}
	.fieldlabel :global(.labeltip .neo-label) {
		cursor: help;
		text-decoration: underline dotted transparent;
		text-decoration-thickness: 1px;
		text-underline-offset: 3px;
		transition: text-decoration-color var(--nebu-fast) var(--nebu-ease), color var(--nebu-fast) var(--nebu-ease);
	}
	.fieldlabel :global(.labeltip:hover .neo-label) {
		text-decoration-color: var(--nebu-border-strong);
	}
</style>
