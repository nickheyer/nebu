<script lang="ts">
	import { NeoButton } from '#lib/neo/buttons/index.js';
	import { NeoInput, NeoPassword } from '#lib/neo/inputs/index.js';
	import FieldLabel from '#lib/ui/fields/FieldLabel.svelte';
	import LockSimpleIcon from 'phosphor-svelte/lib/LockSimpleIcon';
	import PlusIcon from 'phosphor-svelte/lib/PlusIcon';
	import XIcon from 'phosphor-svelte/lib/XIcon';

	let {
		value = $bindable({}),
		// Stored secret key names whose values are write-only on the server
		setKeys = $bindable<string[]>([]),
		label,
		info,
		keyLabel = 'Key',
		valueLabel = 'Value',
		keyPlaceholder = '',
		valuePlaceholder = '',
		// The word on the button that adds a row
		addLabel = 'Entry',
		secret = false,
		mono = false,
		fixedKeys = false,
		disabled = false
	}: {
		value?: Record<string, string>;
		setKeys?: string[];
		label?: string;
		info?: string;
		keyLabel?: string;
		valueLabel?: string;
		keyPlaceholder?: string;
		valuePlaceholder?: string;
		addLabel?: string;
		secret?: boolean;
		mono?: boolean;
		fixedKeys?: boolean;
		disabled?: boolean;
	} = $props();

	let nextId = 1;

	function initialRows(): { id: number; k: string; v: string; stored: boolean }[] {
		const out: { id: number; k: string; v: string; stored: boolean }[] = [];
		const seen = new Set<string>();
		for (const k of setKeys) {
			if (!k || seen.has(k)) continue;
			seen.add(k);
			out.push({ id: nextId++, k, v: value[k] ?? '', stored: true });
		}
		for (const [k, v] of Object.entries(value)) {
			if (seen.has(k)) continue;
			seen.add(k);
			out.push({ id: nextId++, k, v, stored: false });
		}
		return out;
	}

	let rows = $state<{ id: number; k: string; v: string; stored: boolean }[]>(initialRows());

	$effect(() => {
		const next: Record<string, string> = {};
		const kept: string[] = [];
		for (const r of rows) {
			const key = r.k.trim();
			if (!key) continue;
			if (r.stored && !r.v) {
				kept.push(key);
				continue;
			}
			next[key] = r.v;
		}
		value = next;
		if (setKeys.length !== kept.length || setKeys.some((k, i) => k !== kept[i])) {
			setKeys = kept;
		}
	});

	function add() {
		rows = [...rows, { id: nextId++, k: '', v: '', stored: false }];
	}

	function remove(id: number) {
		rows = rows.filter((r) => r.id !== id);
	}
</script>

<div class="field" class:mono-fields={mono}>
	<FieldLabel {label} {info} />
	{#if rows.length}
		<div class="heads" aria-hidden="true">
			<span class="head">{keyLabel}</span>
			<span class="head">{valueLabel}</span>
			{#if !fixedKeys}<span class="headgap"></span>{/if}
		</div>
	{/if}
	{#each rows as row (row.id)}
		<div class="pair">
			{#if fixedKeys}
				<span class="key">{row.k}</span>
			{:else if row.stored}
				<div class="stored-key" title="Saved key on server">
					<LockSimpleIcon size={13} />
					<span class="stored-name ellipsis">{row.k}</span>
				</div>
			{:else}
				<NeoInput bind:value={row.k} placeholder={keyPlaceholder} {disabled} elevation={-1} floating={false} width="100%" aria-label={keyLabel} />
			{/if}
			{#if secret}
				<NeoPassword
					bind:value={row.v}
					placeholder={row.stored && !row.v ? 'Saved — type to replace' : valuePlaceholder}
					{disabled}
					elevation={-1}
					buttonProps={{ text: true }}
					placement="inside"
					floating={false}
					width="100%"
					autocomplete="off"
					aria-label={valueLabel}
				/>
			{:else}
				<NeoInput bind:value={row.v} placeholder={row.stored && !row.v ? 'Saved — type to replace' : valuePlaceholder} {disabled} elevation={-1} floating={false} width="100%" aria-label={valueLabel} />
			{/if}
			{#if !fixedKeys}
				<NeoButton text aria-label="Remove" title="Remove" onclick={() => remove(row.id)} {disabled}>
					{#snippet icon()}<XIcon size={16} />{/snippet}
				</NeoButton>
			{/if}
		</div>
	{/each}
	{#if !fixedKeys}
		<span class="add">
			<NeoButton text onclick={add} {disabled}>
				{#snippet icon()}<PlusIcon size={16} />{/snippet}
				{addLabel}
			</NeoButton>
		</span>
	{/if}
</div>

<style>
	.field {
		display: flex;
		flex-direction: column;
		gap: 6px;
		min-width: 0;
	}
	.heads {
		display: flex;
		gap: 8px;
		font-size: var(--nebu-text-caption);
		color: var(--nebu-text-muted);
	}
	.head {
		flex: 1 1 0;
		min-width: 0;
	}
	.headgap {
		flex: 0 0 36px;
	}
	.pair {
		display: flex;
		gap: 8px;
		align-items: center;
		min-width: 0;
	}
	.pair :global(.neo-input-group) {
		flex: 1 1 0;
		min-width: 0;
	}
	.mono-fields :global(.neo-input),
	.mono-fields .stored-name {
		font-family: var(--nebu-font-mono);
		font-size: var(--nebu-text-secondary);
	}
	.stored-key {
		flex: 1 1 0;
		min-width: 0;
		min-height: var(--nebu-input-height);
		display: inline-flex;
		align-items: center;
		gap: 8px;
		padding: 0 12px;
		color: var(--neo-text-color);
		background: var(--nebu-surface-sunken);
		border: 1px solid var(--nebu-border);
		border-radius: var(--neo-border-radius);
		box-sizing: border-box;
	}
	.stored-key :global(svg) {
		flex: 0 0 auto;
		color: var(--nebu-text-muted);
	}
	.stored-name {
		min-width: 0;
		font-size: var(--nebu-text-secondary);
	}
	/* The button that adds a row sits where the row will appear */
	.add {
		display: inline-flex;
		align-self: flex-start;
	}
	/* A fixed key is a label, read but never typed in */
	.key {
		flex: 1 1 0;
		min-width: 0;
		padding-left: var(--nebu-space-1);
		font-size: var(--nebu-text-secondary);
		color: var(--nebu-text-muted);
		overflow-wrap: anywhere;
	}
</style>
