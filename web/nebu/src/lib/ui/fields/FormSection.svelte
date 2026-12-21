<script lang="ts">
	import type { Snippet } from 'svelte';
	import Collapse from '#lib/ui/Collapse.svelte';
	import Tip from '#lib/ui/Tip.svelte';

	let { title, info, children, advanced }: { title?: string; info?: string; children: Snippet; advanced?: Snippet } = $props();
	let open = $state(false);
	// Each disclosure names its own section, so several in one form read apart
	const more = $derived(title ? `Advanced ${title.toLowerCase()}` : 'Advanced');
</script>

<section class="form-section">
	{#if title}
		<div class="head">
			{#if info}
				<Tip text={info} tag="span" class="sectip"><h2 class="has-info">{title}</h2></Tip>
			{:else}
				<h2>{title}</h2>
			{/if}
		</div>
	{/if}
	<div class="fields">
		{@render children()}
	</div>
	{#if advanced}
		<Collapse bind:open label={more} quiet indent={false}>
			<div class="fields advanced">
				{@render advanced()}
			</div>
		</Collapse>
	{/if}
</section>

<style>
	.form-section {
		display: flex;
		flex-direction: column;
		gap: var(--nebu-space-3);
		min-width: 0;
	}
	:global(.form-section + .form-section) {
		padding-top: var(--nebu-space-4);
		border-top: 1px solid var(--nebu-border);
	}
	.head {
		display: flex;
		gap: 8px;
		align-items: center;
	}
	.head h2 {
		font-size: var(--nebu-text-caption);
		font-weight: 500;
		letter-spacing: 0.04em;
		text-transform: uppercase;
		color: var(--nebu-text-muted);
	}
	.head h2.has-info {
		cursor: help;
		text-decoration: underline dotted transparent;
		text-decoration-thickness: 1px;
		text-underline-offset: 3px;
		transition: text-decoration-color var(--nebu-fast) var(--nebu-ease);
	}
	.head h2.has-info:hover {
		text-decoration-color: var(--nebu-border-strong);
	}
	.fields {
		display: flex;
		flex-direction: column;
		gap: var(--nebu-space-3);
		min-width: 0;
	}
	.fields > :global(* + *:not(.notice, .error-text, .warning-text, .caption, .secondary)) {
		padding-top: var(--nebu-space-3);
		border-top: 1px solid color-mix(in srgb, var(--nebu-border) 42%, transparent);
	}
	.advanced {
		padding-top: var(--nebu-space-2);
	}
</style>
